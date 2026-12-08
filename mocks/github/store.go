package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// User represents a GitHub user or app bot.
type User struct {
	Login string `json:"login"`
	ID    int64  `json:"id"`
	Type  string `json:"type"`
}

// Label represents a repository label.
type Label struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Color       string `json:"color"`
	Description string `json:"description"`
}

// IssueRecord stores an issue or pull request in state.json.
type IssueRecord struct {
	Number         int        `json:"number"`
	Title          string     `json:"title"`
	Body           string     `json:"body"`
	State          string     `json:"state"`
	StateReason    string     `json:"state_reason,omitempty"`
	Draft          bool       `json:"draft,omitempty"`
	Labels         []string   `json:"labels,omitempty"`
	Assignees      []User     `json:"assignees,omitempty"`
	User           User       `json:"user"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	ClosedAt       *time.Time `json:"closed_at,omitempty"`
	MergedAt       *time.Time `json:"merged_at,omitempty"`
	MergeCommitSHA string     `json:"merge_commit_sha,omitempty"`
	IsPullRequest  bool       `json:"is_pull_request,omitempty"`
	HeadRef        string     `json:"head_ref,omitempty"`
	HeadSHA        string     `json:"head_sha,omitempty"`
	BaseRef        string     `json:"base_ref,omitempty"`
	BaseSHA        string     `json:"base_sha,omitempty"`
	ClosedBy       *User      `json:"closed_by,omitempty"`
}

// CommentRecord stores an issue comment or PR inline review comment.
type CommentRecord struct {
	ID        int64     `json:"id"`
	Body      string    `json:"body"`
	User      User      `json:"user"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Path      string    `json:"path,omitempty"`
	Line      *int      `json:"line,omitempty"`
}

// ReviewRecord stores a pull request review.
type ReviewRecord struct {
	ID          int64     `json:"id"`
	State       string    `json:"state"`
	Body        string    `json:"body"`
	User        User      `json:"user"`
	SubmittedAt time.Time `json:"submitted_at"`
}

// EventRecord stores an issue timeline event (such as closed).
type EventRecord struct {
	ID        int64     `json:"id"`
	Event     string    `json:"event"`
	Actor     User      `json:"actor"`
	CreatedAt time.Time `json:"created_at"`
}

// StatusRecord stores a commit status.
type StatusRecord struct {
	ID          int64     `json:"id"`
	State       string    `json:"state"`
	Context     string    `json:"context"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
}

// RepoState is persisted as state.json on the PV for a single owner/repo.
type RepoState struct {
	NextNumber     int                        `json:"next_number"`
	NextID         int64                      `json:"next_id"`
	DefaultBranch  string                     `json:"default_branch"`
	SeedCommitSHA  string                     `json:"seed_commit_sha,omitempty"`
	Labels         map[string]Label           `json:"labels"`
	Issues         map[int]*IssueRecord       `json:"issues"`
	Comments       map[int][]*CommentRecord   `json:"comments"`
	ReviewComments map[int][]*CommentRecord   `json:"review_comments"`
	Reviews        map[int][]*ReviewRecord    `json:"reviews"`
	Events         map[int][]*EventRecord     `json:"events"`
	Statuses       map[string][]*StatusRecord `json:"statuses"`
}

// CommitInfo holds commit metadata extracted from git.
type CommitInfo struct {
	SHA            string
	AuthorName     string
	AuthorEmail    string
	AuthorDate     string
	CommitterName  string
	CommitterEmail string
	CommitterDate  string
	Message        string
}

// PRFileInfo holds per-file diff stats and unified patch hunk for /pulls/{n}/files.
type PRFileInfo struct {
	SHA       string `json:"sha"`
	Filename  string `json:"filename"`
	Status    string `json:"status"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Changes   int    `json:"changes"`
	Patch     string `json:"patch,omitempty"`
}

// Store manages persistent JSON state and bare git repositories under DataDir.
type Store struct {
	mu       sync.Mutex
	dataDir  string
	seedRepo string
	seedDir  string
	repos    map[string]*RepoState
}

func NewStore(dataDir, seedRepo, seedDir string) (*Store, error) {
	if err := os.MkdirAll(filepath.Join(dataDir, "repos"), 0o755); err != nil {
		return nil, fmt.Errorf("create repos dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "state"), 0o755); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}
	store := &Store{
		dataDir:  dataDir,
		seedRepo: strings.Trim(seedRepo, "/"),
		seedDir:  seedDir,
		repos:    make(map[string]*RepoState),
	}
	if store.seedRepo != "" {
		if err := store.EnsureRepoSeeded(store.seedRepo, false); err != nil {
			return nil, fmt.Errorf("seed initial repo %s: %w", store.seedRepo, err)
		}
	}
	return store, nil
}

func (s *Store) ReposRoot() string {
	return filepath.Join(s.dataDir, "repos")
}

func (s *Store) repoKey(owner, repo string) (string, error) {
	if !isSafeSegment(owner) || !isSafeSegment(repo) {
		return "", fmt.Errorf("invalid repository %q/%q", owner, repo)
	}
	return owner + "/" + repo, nil
}

func isSafeSegment(segment string) bool {
	if segment == "" || segment == "." || segment == ".." {
		return false
	}
	for _, r := range segment {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func (s *Store) bareRepoPath(slug string) string {
	return filepath.Join(s.dataDir, "repos", filepath.FromSlash(slug)+".git")
}

func (s *Store) stateFilePath(slug string) string {
	return filepath.Join(s.dataDir, "state", filepath.FromSlash(slug), "state.json")
}

func newEmptyRepoState() *RepoState {
	return &RepoState{
		NextNumber:     1,
		NextID:         1,
		DefaultBranch:  "main",
		Labels:         make(map[string]Label),
		Issues:         make(map[int]*IssueRecord),
		Comments:       make(map[int][]*CommentRecord),
		ReviewComments: make(map[int][]*CommentRecord),
		Reviews:        make(map[int][]*ReviewRecord),
		Events:         make(map[int][]*EventRecord),
		Statuses:       make(map[string][]*StatusRecord),
	}
}

func (s *Store) loadRepoLocked(slug string) (*RepoState, error) {
	if state, ok := s.repos[slug]; ok {
		return state, nil
	}
	path := s.stateFilePath(slug)
	raw, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		state := newEmptyRepoState()
		s.repos[slug] = state
		return state, nil
	}
	state := newEmptyRepoState()
	if err := json.Unmarshal(raw, state); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if state.NextNumber < 1 {
		state.NextNumber = 1
	}
	if state.NextID < 1 {
		state.NextID = 1
	}
	if state.DefaultBranch == "" {
		state.DefaultBranch = "main"
	}
	s.repos[slug] = state
	return state, nil
}

func (s *Store) saveRepoLocked(slug string, state *RepoState) error {
	path := s.stateFilePath(slug)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, encoded, 0o644); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

func (s *Store) EnsureRepoSeeded(slug string, forceReset bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ensureRepoSeededLocked(slug, forceReset, nil)
}

func (s *Store) SeedFiles(slug string, files map[string]string, resetState bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ensureRepoSeededLocked(slug, resetState, files)
}

func (s *Store) ResetAll() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	slugs := make(map[string]struct{})
	if s.seedRepo != "" {
		slugs[s.seedRepo] = struct{}{}
	}
	for slug := range s.repos {
		slugs[slug] = struct{}{}
	}
	stateRoot := filepath.Join(s.dataDir, "state")
	_ = filepath.WalkDir(stateRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || entry.Name() != "state.json" {
			return nil
		}
		rel, relErr := filepath.Rel(stateRoot, filepath.Dir(path))
		if relErr == nil && rel != "." {
			slugs[filepath.ToSlash(rel)] = struct{}{}
		}
		return nil
	})

	for slug := range slugs {
		if err := s.ensureRepoSeededLocked(slug, true, nil); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ensureRepoSeededLocked(slug string, forceReset bool, extraFiles map[string]string) error {
	barePath := s.bareRepoPath(slug)
	_, statErr := os.Stat(barePath)
	needsInit := errors.Is(statErr, os.ErrNotExist) || forceReset || len(extraFiles) > 0
	if needsInit {
		if forceReset {
			if err := os.RemoveAll(barePath); err != nil {
				return fmt.Errorf("remove bare repo: %w", err)
			}
		}
		if errors.Is(statErr, os.ErrNotExist) || forceReset {
			if err := os.MkdirAll(filepath.Dir(barePath), 0o755); err != nil {
				return err
			}
			if _, err := runGit("", "init", "--bare", "--initial-branch=main", barePath); err != nil {
				return fmt.Errorf("git init --bare: %w", err)
			}
			if _, err := runGit("", "--git-dir", barePath, "config", "http.receivepack", "true"); err != nil {
				return fmt.Errorf("enable receivepack: %w", err)
			}
		}

		seedSHA, err := s.commitSeedTree(barePath, extraFiles)
		if err != nil {
			return err
		}
		state := newEmptyRepoState()
		if !forceReset {
			if existing, loadErr := s.loadRepoLocked(slug); loadErr == nil {
				state = existing
			}
		}
		state.SeedCommitSHA = seedSHA
		s.repos[slug] = state
		return s.saveRepoLocked(slug, state)
	}

	_, err := s.loadRepoLocked(slug)
	return err
}

func (s *Store) commitSeedTree(barePath string, extraFiles map[string]string) (string, error) {
	workDir, err := os.MkdirTemp("", "mock-github-seed-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(workDir)

	if _, err := runGit(workDir, "init", "--initial-branch=main"); err != nil {
		return "", err
	}
	if _, err := runGit(workDir, "config", "user.name", "Mock GitHub Seeder"); err != nil {
		return "", err
	}
	if _, err := runGit(workDir, "config", "user.email", "seeder@kube-agents.invalid"); err != nil {
		return "", err
	}

	wroteAny := false
	if s.seedDir != "" {
		if info, statErr := os.Stat(s.seedDir); statErr == nil && info.IsDir() {
			err = filepath.WalkDir(s.seedDir, func(srcPath string, entry fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if entry.IsDir() {
					return nil
				}
				rel, relErr := filepath.Rel(s.seedDir, srcPath)
				if relErr != nil {
					return relErr
				}
				dstPath := filepath.Join(workDir, rel)
				if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
					return err
				}
				data, readErr := os.ReadFile(srcPath)
				if readErr != nil {
					return readErr
				}
				wroteAny = true
				return os.WriteFile(dstPath, data, 0o644)
			})
			if err != nil {
				return "", fmt.Errorf("copy seed dir %s: %w", s.seedDir, err)
			}
		}
	}

	for relPath, content := range extraFiles {
		clean := filepath.Clean(relPath)
		if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
			return "", fmt.Errorf("unsafe seed path %q", relPath)
		}
		dstPath := filepath.Join(workDir, clean)
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(dstPath, []byte(content), 0o644); err != nil {
			return "", err
		}
		wroteAny = true
	}

	if !wroteAny {
		if err := os.WriteFile(filepath.Join(workDir, "README.md"), []byte("# GitOps Infrastructure Repo\n"), 0o644); err != nil {
			return "", err
		}
	}

	if _, err := runGit(workDir, "add", "-A"); err != nil {
		return "", err
	}
	if _, err := runGit(workDir, "commit", "-m", "Initial seeded GitOps repository"); err != nil {
		return "", err
	}
	if _, err := runGit(workDir, "push", "--force", barePath, "HEAD:refs/heads/main"); err != nil {
		return "", err
	}
	sha, err := runGit(workDir, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(sha), nil
}

func runGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

func runBareGit(barePath string, args ...string) (string, error) {
	return runGit("", append([]string{"--git-dir", barePath}, args...)...)
}

func (s *Store) ResolveRef(slug, ref string) (string, error) {
	barePath := s.bareRepoPath(slug)
	if _, err := os.Stat(barePath); err != nil {
		return "", err
	}
	candidates := []string{ref}
	if !strings.HasPrefix(ref, "refs/") {
		candidates = []string{"refs/heads/" + ref, ref}
	}
	for _, candidate := range candidates {
		out, err := runBareGit(barePath, "rev-parse", "--verify", candidate)
		if err == nil {
			return strings.TrimSpace(out), nil
		}
	}
	return "", os.ErrNotExist
}

func (s *Store) ListBranches(slug, prefix string) ([]struct{ Name, SHA string }, error) {
	barePath := s.bareRepoPath(slug)
	if _, err := os.Stat(barePath); err != nil {
		return nil, err
	}
	out, err := runBareGit(barePath, "for-each-ref", "--format=%(refname:short)\t%(objectname)", "refs/heads/")
	if err != nil {
		return nil, err
	}
	var branches []struct{ Name, SHA string }
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 {
			continue
		}
		if prefix != "" && !strings.HasPrefix(parts[0], prefix) {
			continue
		}
		branches = append(branches, struct{ Name, SHA string }{Name: parts[0], SHA: parts[1]})
	}
	sort.Slice(branches, func(i, j int) bool { return branches[i].Name < branches[j].Name })
	return branches, nil
}

func (s *Store) CommitInfo(slug, rev string) (*CommitInfo, error) {
	barePath := s.bareRepoPath(slug)
	format := "%H%x1f%an%x1f%ae%x1f%aI%x1f%cn%x1f%ce%x1f%cI%x1f%B"
	out, err := runBareGit(barePath, "show", "-s", "--format="+format, rev)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(out, "\x1f")
	if len(parts) < 8 {
		return nil, fmt.Errorf("unexpected git show output")
	}
	return &CommitInfo{
		SHA:            strings.TrimSpace(parts[0]),
		AuthorName:     parts[1],
		AuthorEmail:    parts[2],
		AuthorDate:     normalizeISO8601UTC(parts[3]),
		CommitterName:  parts[4],
		CommitterEmail: parts[5],
		CommitterDate:  normalizeISO8601UTC(parts[6]),
		Message:        strings.TrimSpace(parts[7]),
	}, nil
}

func normalizeISO8601UTC(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if parsed, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return parsed.UTC().Format(time.RFC3339)
	}
	return trimmed
}

func (s *Store) ListPRCommits(slug, baseRev, headRev string) ([]CommitInfo, error) {
	barePath := s.bareRepoPath(slug)
	format := "%H%x1f%an%x1f%ae%x1f%aI%x1f%cn%x1f%ce%x1f%cI%x1f%B%x1e"
	rangeSpec := headRev
	if baseRev != "" {
		rangeSpec = baseRev + ".." + headRev
	}
	out, err := runBareGit(barePath, "log", "--reverse", "--format="+format, rangeSpec)
	if err != nil {
		return nil, err
	}
	var commits []CommitInfo
	for _, rec := range strings.Split(out, "\x1e") {
		rec = strings.TrimLeft(rec, "\r\n")
		if rec == "" {
			continue
		}
		parts := strings.Split(rec, "\x1f")
		if len(parts) < 8 {
			continue
		}
		commits = append(commits, CommitInfo{
			SHA:            strings.TrimSpace(parts[0]),
			AuthorName:     parts[1],
			AuthorEmail:    parts[2],
			AuthorDate:     normalizeISO8601UTC(parts[3]),
			CommitterName:  parts[4],
			CommitterEmail: parts[5],
			CommitterDate:  normalizeISO8601UTC(parts[6]),
			Message:        strings.TrimSpace(parts[7]),
		})
	}
	return commits, nil
}

func (s *Store) DiffPR(slug, baseRev, headRev string) (string, error) {
	barePath := s.bareRepoPath(slug)
	diffSpec := baseRev + "..." + headRev
	out, err := runBareGit(barePath, "diff", diffSpec)
	if err != nil {
		// Fall back to two-dot diff when merge-base is unavailable.
		return runBareGit(barePath, "diff", baseRev, headRev)
	}
	return out, nil
}

func (s *Store) ListPRFiles(slug, baseRev, headRev string) ([]PRFileInfo, error) {
	barePath := s.bareRepoPath(slug)
	diffSpec := baseRev + "..." + headRev
	nameStatusOut, err := runBareGit(barePath, "diff", "--name-status", diffSpec)
	if err != nil {
		nameStatusOut, err = runBareGit(barePath, "diff", "--name-status", baseRev, headRev)
		if err != nil {
			return nil, err
		}
		diffSpec = ""
	}

	var files []PRFileInfo
	for _, line := range strings.Split(strings.TrimSpace(nameStatusOut), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 2 {
			continue
		}
		statusCode := parts[0]
		filename := parts[len(parts)-1]
		statusName := mapGitStatus(statusCode)

		var numstatOut, patchOut string
		if diffSpec != "" {
			numstatOut, _ = runBareGit(barePath, "diff", "--numstat", diffSpec, "--", filename)
			patchOut, _ = runBareGit(barePath, "diff", "-U3", diffSpec, "--", filename)
		} else {
			numstatOut, _ = runBareGit(barePath, "diff", "--numstat", baseRev, headRev, "--", filename)
			patchOut, _ = runBareGit(barePath, "diff", "-U3", baseRev, headRev, "--", filename)
		}

		additions, deletions := parseNumstat(numstatOut)
		patch := extractUnifiedHunks(patchOut)
		blobSHA, _ := runBareGit(barePath, "rev-parse", "--verify", headRev+":"+filename)

		files = append(files, PRFileInfo{
			SHA:       strings.TrimSpace(blobSHA),
			Filename:  filename,
			Status:    statusName,
			Additions: additions,
			Deletions: deletions,
			Changes:   additions + deletions,
			Patch:     patch,
		})
	}
	return files, nil
}

func mapGitStatus(code string) string {
	switch {
	case strings.HasPrefix(code, "A"):
		return "added"
	case strings.HasPrefix(code, "D"):
		return "removed"
	case strings.HasPrefix(code, "R"):
		return "renamed"
	case strings.HasPrefix(code, "C"):
		return "copied"
	default:
		return "modified"
	}
}

func parseNumstat(out string) (int, int) {
	line := strings.TrimSpace(out)
	if line == "" {
		return 0, 0
	}
	parts := strings.Split(line, "\t")
	if len(parts) < 2 {
		return 0, 0
	}
	additions, _ := strconv.Atoi(parts[0])
	deletions, _ := strconv.Atoi(parts[1])
	return additions, deletions
}

func extractUnifiedHunks(diffText string) string {
	idx := strings.Index(diffText, "@@ ")
	if idx < 0 {
		return ""
	}
	return strings.TrimRight(diffText[idx:], "\n")
}

// ErrConflict indicates an optimistic-concurrency SHA mismatch on a contents write or delete.
var ErrConflict = errors.New("sha mismatch")

// ContentEntry represents a single entry in a GitHub Contents API directory listing.
type ContentEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
	SHA  string `json:"sha"`
	Type string `json:"type"`
}

func cleanRepoFilePath(raw string) (string, error) {
	trimmed := strings.Trim(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "", fmt.Errorf("empty file path")
	}
	cleaned := filepath.ToSlash(filepath.Clean(trimmed))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("invalid file path %q", raw)
	}
	return cleaned, nil
}

func (s *Store) ReadPath(slug, rev, filePath string) (isDir bool, data []byte, sha string, entries []ContentEntry, err error) {
	barePath := s.bareRepoPath(slug)
	if rev == "" {
		rev = "main"
	}
	trimmed := strings.Trim(strings.TrimSpace(filePath), "/")
	spec := rev
	if trimmed != "" {
		spec = rev + ":" + trimmed
	}
	objType, err := runGit("", "--git-dir", barePath, "cat-file", "-t", spec)
	if err != nil {
		return false, nil, "", nil, os.ErrNotExist
	}
	switch strings.TrimSpace(objType) {
	case "blob":
		shaOut, err := runGit("", "--git-dir", barePath, "rev-parse", "--verify", spec)
		if err != nil {
			return false, nil, "", nil, os.ErrNotExist
		}
		cmd := exec.Command("git", "--git-dir", barePath, "show", spec)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		blob, err := cmd.Output()
		if err != nil {
			return false, nil, "", nil, err
		}
		return false, blob, strings.TrimSpace(shaOut), nil, nil
	case "tree", "commit":
		out, err := runGit("", "--git-dir", barePath, "ls-tree", spec)
		if err != nil {
			return false, nil, "", nil, err
		}
		entries = []ContentEntry{}
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			if line == "" {
				continue
			}
			tabIdx := strings.IndexByte(line, '\t')
			if tabIdx < 0 {
				continue
			}
			meta := strings.Fields(line[:tabIdx])
			name := line[tabIdx+1:]
			if len(meta) < 3 {
				continue
			}
			entryType := "file"
			if meta[1] == "tree" {
				entryType = "dir"
			}
			entryPath := name
			if trimmed != "" {
				entryPath = trimmed + "/" + name
			}
			entries = append(entries, ContentEntry{
				Name: name,
				Path: entryPath,
				SHA:  meta[2],
				Type: entryType,
			})
		}
		return true, nil, "", entries, nil
	default:
		return false, nil, "", nil, os.ErrNotExist
	}
}

func (s *Store) WriteFile(slug, branch, filePath string, content []byte, expectedSHA, message string) (bool, string, string, error) {
	cleanPath, err := cleanRepoFilePath(filePath)
	if err != nil {
		return false, "", "", err
	}
	if branch == "" {
		branch = "main"
	}
	if strings.TrimSpace(message) == "" {
		message = "Update " + cleanPath
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	barePath := s.bareRepoPath(slug)
	spec := branch + ":" + cleanPath
	existingSHA, existsErr := runGit("", "--git-dir", barePath, "rev-parse", "--verify", spec)
	created := existsErr != nil
	if !created {
		currentSHA := strings.TrimSpace(existingSHA)
		if expectedSHA != "" && currentSHA != expectedSHA {
			return false, "", "", ErrConflict
		}
	}

	workDir, err := os.MkdirTemp("", "mock-github-write-*")
	if err != nil {
		return false, "", "", err
	}
	defer os.RemoveAll(workDir)

	if _, err := runGit("", "clone", "--branch", branch, "--single-branch", barePath, workDir); err != nil {
		return false, "", "", err
	}
	if _, err := runGit(workDir, "config", "user.name", "Mock GitHub"); err != nil {
		return false, "", "", err
	}
	if _, err := runGit(workDir, "config", "user.email", "mock-github@kube-agents.invalid"); err != nil {
		return false, "", "", err
	}
	dstPath := filepath.Join(workDir, filepath.FromSlash(cleanPath))
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return false, "", "", err
	}
	if err := os.WriteFile(dstPath, content, 0o644); err != nil {
		return false, "", "", err
	}
	if _, err := runGit(workDir, "add", "--", cleanPath); err != nil {
		return false, "", "", err
	}
	if _, err := runGit(workDir, "commit", "--allow-empty", "-m", message); err != nil {
		return false, "", "", err
	}
	if _, err := runGit(workDir, "push", "origin", "HEAD:refs/heads/"+branch); err != nil {
		return false, "", "", err
	}
	commitSHA, err := runGit(workDir, "rev-parse", "HEAD")
	if err != nil {
		return false, "", "", err
	}
	blobSHA, err := runGit(workDir, "rev-parse", "HEAD:"+cleanPath)
	if err != nil {
		return false, "", "", err
	}
	return created, strings.TrimSpace(blobSHA), strings.TrimSpace(commitSHA), nil
}

func (s *Store) DeleteFile(slug, branch, filePath, expectedSHA, message string) (string, error) {
	cleanPath, err := cleanRepoFilePath(filePath)
	if err != nil {
		return "", err
	}
	if branch == "" {
		branch = "main"
	}
	if strings.TrimSpace(message) == "" {
		message = "Delete " + cleanPath
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	barePath := s.bareRepoPath(slug)
	spec := branch + ":" + cleanPath
	existingSHA, existsErr := runGit("", "--git-dir", barePath, "rev-parse", "--verify", spec)
	if existsErr != nil {
		return "", os.ErrNotExist
	}
	if expectedSHA != "" && strings.TrimSpace(existingSHA) != expectedSHA {
		return "", ErrConflict
	}

	workDir, err := os.MkdirTemp("", "mock-github-delete-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(workDir)

	if _, err := runGit("", "clone", "--branch", branch, "--single-branch", barePath, workDir); err != nil {
		return "", err
	}
	if _, err := runGit(workDir, "config", "user.name", "Mock GitHub"); err != nil {
		return "", err
	}
	if _, err := runGit(workDir, "config", "user.email", "mock-github@kube-agents.invalid"); err != nil {
		return "", err
	}
	if _, err := runGit(workDir, "rm", "--", cleanPath); err != nil {
		return "", err
	}
	if _, err := runGit(workDir, "commit", "-m", message); err != nil {
		return "", err
	}
	if _, err := runGit(workDir, "push", "origin", "HEAD:refs/heads/"+branch); err != nil {
		return "", err
	}
	commitSHA, err := runGit(workDir, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(commitSHA), nil
}

func (s *Store) ReadFile(slug, rev, filePath string) ([]byte, string, error) {
	isDir, data, sha, _, err := s.ReadPath(slug, rev, filePath)
	if err != nil {
		return nil, "", err
	}
	if isDir {
		return nil, "", os.ErrNotExist
	}
	return data, sha, nil
}
