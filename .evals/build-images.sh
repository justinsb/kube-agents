#!/usr/bin/env bash
set -euo pipefail

export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq --no-install-recommends \
  ca-certificates curl git openssl python3 docker.io docker-buildx >/dev/null
export DOCKER_BUILDKIT=1

# Wait for DinD sidecar
for _ in $(seq 1 30); do
  if docker info >/dev/null 2>&1; then
    break
  fi
  sleep 2
done
docker info >/dev/null 2>&1 || { echo "Docker daemon at DOCKER_HOST=${DOCKER_HOST:-unset} not reachable" >&2; exit 1; }

[ -n "${EVAL_IMAGE_REGISTRY:-}" ] || { echo "EVAL_IMAGE_REGISTRY is not set" >&2; exit 1; }

# Propagate the service portal interception CA into Docker builds so nested
# containers trust TLS interception without disabling MITM.
SERVICE_PORTAL_CA="/etc/service-portal/ca/tls.crt"
if [ -f "${SERVICE_PORTAL_CA}" ]; then
  cp "${SERVICE_PORTAL_CA}" .service-portal-ca.crt
  cp "${SERVICE_PORTAL_CA}" k8s-operator/.service-portal-ca.crt
  cp "${SERVICE_PORTAL_CA}" a2a/.service-portal-ca.crt
  python3 - <<'PY'
import pathlib, re

ca_block_shell = (
    "\nCOPY .service-portal-ca.crt /etc/ssl/certs/service-portal-ca.crt\n"
    "RUN cat /etc/ssl/certs/service-portal-ca.crt >> /etc/ssl/certs/ca-certificates.crt 2>/dev/null || true\n"
    "ENV SSL_CERT_FILE=/etc/ssl/certs/service-portal-ca.crt "
    "REQUESTS_CA_BUNDLE=/etc/ssl/certs/service-portal-ca.crt "
    "NODE_EXTRA_CA_CERTS=/etc/ssl/certs/service-portal-ca.crt\n"
)
ca_block_noshell = (
    "\nCOPY .service-portal-ca.crt /etc/ssl/certs/service-portal-ca.crt\n"
    "ENV SSL_CERT_FILE=/etc/ssl/certs/service-portal-ca.crt "
    "REQUESTS_CA_BUNDLE=/etc/ssl/certs/service-portal-ca.crt "
    "NODE_EXTRA_CA_CERTS=/etc/ssl/certs/service-portal-ca.crt\n"
)

for df_path in [
    "deploy/docker/Dockerfile",
    "deploy/sandbox/Dockerfile",
    "deploy/kube-proxy/Dockerfile",
    "k8s-operator/Dockerfile",
    "a2a/Dockerfile.hermes-bridge",
]:
    p = pathlib.Path(df_path)
    if not p.exists():
        continue
    text = p.read_text()
    out_lines = []
    for line in text.splitlines(keepends=True):
        out_lines.append(line)
        if re.match(r"^FROM\s+", line):
            lower = line.lower()
            if "scratch" in lower or "distroless" in lower:
                out_lines.append(ca_block_noshell)
            else:
                out_lines.append(ca_block_shell)
    p.write_text("".join(out_lines))
PY
fi

COMMIT="$(git -c safe.directory='*' rev-parse HEAD)"
PLATFORM="linux/$(docker version --format '{{.Server.Arch}}')"
HERMES_AGENT_TAG="$(sed -n 's/^HERMES_AGENT_TAG=//p' tags.env)"
TAG="kind-local"

echo "==> Building kube-agents images for ${PLATFORM} (commit ${COMMIT})"
docker build --platform "${PLATFORM}" \
  --build-arg BUILDKIT_INLINE_CACHE=1 \
  --cache-from "${EVAL_IMAGE_REGISTRY}/kube-agents/platform-agent:latest" \
  --build-arg KUBE_AGENTS_VERSION="${TAG}" --build-arg HERMES_AGENT_TAG="${HERMES_AGENT_TAG}" \
  --target platform -t "kind.local/platform-agent:${TAG}" -f deploy/docker/Dockerfile .
docker build --platform "${PLATFORM}" \
  --build-arg BUILDKIT_INLINE_CACHE=1 \
  --cache-from "${EVAL_IMAGE_REGISTRY}/kube-agents/credential-proxy:latest" \
  --build-arg KUBE_AGENTS_VERSION="${TAG}" --build-arg HERMES_AGENT_TAG="${HERMES_AGENT_TAG}" \
  --target credential-proxy -t "kind.local/credential-proxy:${TAG}" -f deploy/docker/Dockerfile .
docker build --platform "${PLATFORM}" \
  --build-arg BUILDKIT_INLINE_CACHE=1 \
  --cache-from "${EVAL_IMAGE_REGISTRY}/kube-agents/agent-sandbox:latest" \
  -t "kind.local/agent-sandbox:${TAG}" -f deploy/sandbox/Dockerfile .
docker build --platform "${PLATFORM}" \
  --build-arg BUILDKIT_INLINE_CACHE=1 \
  --cache-from "${EVAL_IMAGE_REGISTRY}/kube-agents/k8s-operator:latest" \
  --build-arg VERSION="${TAG}" -t "kind.local/k8s-operator:${TAG}" k8s-operator
docker build --platform "${PLATFORM}" \
  --build-arg BUILDKIT_INLINE_CACHE=1 \
  --cache-from "${EVAL_IMAGE_REGISTRY}/kube-agents/hermes-bridge:latest" \
  --build-arg PLATFORM_AGENT_IMAGE="kind.local/platform-agent:${TAG}" \
  -t "kind.local/hermes-bridge:${TAG}" -f a2a/Dockerfile.hermes-bridge a2a
docker build --platform "${PLATFORM}" \
  --build-arg BUILDKIT_INLINE_CACHE=1 \
  --cache-from "${EVAL_IMAGE_REGISTRY}/kube-agents/kube-proxy:latest" \
  --build-arg KUBE_AGENTS_VERSION="${TAG}" \
  -t "kind.local/kube-proxy:${TAG}" -f deploy/kube-proxy/Dockerfile .

echo "==> Pushing prebuilt images to ${EVAL_IMAGE_REGISTRY}"
for name in platform-agent credential-proxy agent-sandbox k8s-operator hermes-bridge kube-proxy; do
  dest="${EVAL_IMAGE_REGISTRY}/kube-agents/${name}:${COMMIT}"
  docker tag "kind.local/${name}:${TAG}" "${dest}"
  docker push "${dest}"
  docker tag "kind.local/${name}:${TAG}" "${EVAL_IMAGE_REGISTRY}/kube-agents/${name}:latest"
  docker push "${EVAL_IMAGE_REGISTRY}/kube-agents/${name}:latest" || true
done
echo "==> Prebuild complete for commit ${COMMIT}"
