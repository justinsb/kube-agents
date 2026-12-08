FROM golang:1.24-bookworm AS builder
WORKDIR /src
COPY go.mod ./
COPY *.go ./
RUN CGO_ENABLED=0 go build -o /out/mock-github .

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates && rm -rf /var/lib/apt/lists/*
COPY --from=builder /out/mock-github /usr/local/bin/mock-github
COPY seed /seed
ENV MOCK_GITHUB_SEED_DIR=/seed
EXPOSE 8080 8443
ENTRYPOINT ["/usr/local/bin/mock-github"]
