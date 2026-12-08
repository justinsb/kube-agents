package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func main() {
	var (
		listenAddr = flag.String("listen", envOrDefault("MOCK_GITHUB_LISTEN", ":8443"), "Address for the GitHub HTTP/HTTPS API and git smart HTTP server")
		mintyAddr  = flag.String("minty-listen", envOrDefault("MOCK_GITHUB_MINTY_LISTEN", ":8080"), "Optional plain-HTTP address serving Minty /token (empty disables)")
		dataDir    = flag.String("data-dir", envOrDefault("MOCK_GITHUB_DATA_DIR", "/data"), "Persistent data directory for bare git repos and JSON state files")
		publicHost = flag.String("public-host", envOrDefault("MOCK_GITHUB_PUBLIC_HOST", "github.com"), "Hostname emitted in html_url links")
		botLogin   = flag.String("bot-login", envOrDefault("MOCK_GITHUB_BOT_LOGIN", "kube-agents-evals[bot]"), "Bot login used for authenticated API writes and GraphQL viewer")
		seedRepo   = flag.String("seed-repo", envOrDefault("MOCK_GITHUB_SEED_REPO", ""), "Optional owner/repo to pre-seed on startup and reset")
		seedDir    = flag.String("seed-dir", envOrDefault("MOCK_GITHUB_SEED_DIR", ""), "Optional directory of files committed to main on initial seed and reset")
		certFile   = flag.String("cert-file", envOrDefault("MOCK_GITHUB_CERT_FILE", ""), "Optional TLS certificate PEM path (empty serves plain HTTP)")
		keyFile    = flag.String("key-file", envOrDefault("MOCK_GITHUB_KEY_FILE", ""), "Optional TLS private key PEM path (empty serves plain HTTP)")
		gitBackend = flag.String("git-http-backend", envOrDefault("MOCK_GITHUB_GIT_HTTP_BACKEND", ""), "Path to git-http-backend binary (auto-detected if empty)")
	)
	flag.Parse()

	store, err := NewStore(*dataDir, *seedRepo, *seedDir)
	if err != nil {
		log.Fatalf("initialize store: %v", err)
	}

	server := NewServer(store, ServerConfig{
		PublicHost: *publicHost,
		BotLogin:   *botLogin,
		GitBackend: *gitBackend,
	})

	mainHTTP := &http.Server{
		Addr:              *listenAddr,
		Handler:           server,
		ReadHeaderTimeout: 30 * time.Second,
	}

	errCh := make(chan error, 2)
	go func() {
		if *certFile != "" && *keyFile != "" {
			log.Printf("mock-github listening on https://%s (public-host=%s data-dir=%s)", *listenAddr, *publicHost, *dataDir)
			errCh <- mainHTTP.ListenAndServeTLS(*certFile, *keyFile)
		} else {
			log.Printf("mock-github listening on http://%s (public-host=%s data-dir=%s)", *listenAddr, *publicHost, *dataDir)
			errCh <- mainHTTP.ListenAndServe()
		}
	}()

	var mintyHTTP *http.Server
	if *mintyAddr != "" && *mintyAddr != *listenAddr {
		mintyHTTP = &http.Server{
			Addr:              *mintyAddr,
			Handler:           server.MintyHandler(),
			ReadHeaderTimeout: 30 * time.Second,
		}
		go func() {
			log.Printf("mock-github minty listening on http://%s/token", *mintyAddr)
			errCh <- mintyHTTP.ListenAndServe()
		}()
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		log.Printf("shutting down on signal %s", sig)
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			log.Fatalf("server error: %v", err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = mainHTTP.Shutdown(ctx)
	if mintyHTTP != nil {
		_ = mintyHTTP.Shutdown(ctx)
	}
}
