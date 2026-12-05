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
# Note: persona-* Dockerfiles are pure static copies from busybox with no network
# calls and must NOT receive .service-portal-ca.crt in their build context.
SERVICE_PORTAL_CA="/etc/service-portal/ca/tls.crt"
if [ -f "${SERVICE_PORTAL_CA}" ]; then
  cp "${SERVICE_PORTAL_CA}" .service-portal-ca.crt
  cp "${SERVICE_PORTAL_CA}" k8s-operator/.service-portal-ca.crt
  cp "${SERVICE_PORTAL_CA}" a2a/.service-portal-ca.crt
  python3 - <<'PY'
import pathlib, re

ca_block_shell = (
    "\nCOPY .service-portal-ca.crt /etc/ssl/certs/service-portal-ca.crt\n"
    "COPY .service-portal-ca.crt /usr/local/share/ca-certificates/service-portal-ca.crt\n"
    "RUN cat /etc/ssl/certs/service-portal-ca.crt >> /etc/ssl/certs/ca-certificates.crt 2>/dev/null || true\n"
    "ENV SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt "
    "REQUESTS_CA_BUNDLE=/etc/ssl/certs/ca-certificates.crt "
    "NODE_EXTRA_CA_CERTS=/etc/ssl/certs/service-portal-ca.crt\n"
)
ca_block_scratch = (
    "\nENV SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt "
    "REQUESTS_CA_BUNDLE=/etc/ssl/certs/ca-certificates.crt "
    "NODE_EXTRA_CA_CERTS=/etc/ssl/certs/service-portal-ca.crt\n"
)

for df_path in [
    "deploy/docker/Dockerfile",
    "deploy/sandbox/Dockerfile",
    "deploy/kube-proxy/Dockerfile",
    "k8s-operator/Dockerfile",
    "a2a/Dockerfile.hermes-bridge",
    "a2a/Dockerfile.gateway",
    "a2a/Dockerfile.authcallout",
    "a2a/Dockerfile.worker",
    "a2a/Dockerfile.verifier",
    "a2a/Dockerfile.console",
    "a2a/Dockerfile.dispatcher",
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
            if "distroless" in lower:
                pass
            elif "scratch" in lower:
                out_lines.append(ca_block_scratch)
            else:
                out_lines.append(ca_block_shell)
    p.write_text("".join(out_lines))
PY
fi

COMMIT="$(git -c safe.directory='*' rev-parse HEAD)"
PLATFORM="linux/$(docker version --format '{{.Server.Arch}}')"
HERMES_AGENT_TAG="$(sed -n 's/^HERMES_AGENT_TAG=//p' tags.env)"
TAG="kind-local"

build_image() {
  local name="$1"
  shift
  local cache_args=()
  if [ -n "${EVAL_BUILDKIT_CACHE_REPO:-}" ]; then
    local cache_ref="${EVAL_BUILDKIT_CACHE_REPO}:${name}"
    cache_args+=(--cache-from "type=registry,ref=${cache_ref}")
    if [ "${EVAL_BUILDKIT_CACHE_MODE:-read-only}" = "read-write" ]; then
      cache_args+=(--cache-to "type=registry,ref=${cache_ref},mode=max")
    fi
    docker buildx build --load --platform "${PLATFORM}" \
      "${cache_args[@]}" \
      -t "kind.local/${name}:${TAG}" "$@"
  else
    docker build --platform "${PLATFORM}" \
      --build-arg BUILDKIT_INLINE_CACHE=1 \
      --cache-from "${EVAL_IMAGE_REGISTRY}/kube-agents/${name}:latest" \
      -t "kind.local/${name}:${TAG}" "$@"
  fi
}

echo "==> Building kube-agents images for ${PLATFORM} (commit ${COMMIT}, buildkit_cache=${EVAL_BUILDKIT_CACHE_REPO:-none} mode=${EVAL_BUILDKIT_CACHE_MODE:-none})"

build_image platform-agent \
  --build-arg KUBE_AGENTS_VERSION="${TAG}" --build-arg HERMES_AGENT_TAG="${HERMES_AGENT_TAG}" \
  --target platform -f deploy/docker/Dockerfile .

build_image credential-proxy \
  --build-arg KUBE_AGENTS_VERSION="${TAG}" --build-arg HERMES_AGENT_TAG="${HERMES_AGENT_TAG}" \
  --target credential-proxy -f deploy/docker/Dockerfile .

build_image agent-sandbox \
  -f deploy/sandbox/Dockerfile .

build_image k8s-operator \
  --build-arg VERSION="${TAG}" k8s-operator

build_image hermes-bridge \
  --build-arg PLATFORM_AGENT_IMAGE="kind.local/platform-agent:${TAG}" \
  -f a2a/Dockerfile.hermes-bridge a2a

build_image kube-proxy \
  --build-arg KUBE_AGENTS_VERSION="${TAG}" \
  -f deploy/kube-proxy/Dockerfile .

build_image a2a-gateway -f a2a/Dockerfile.gateway a2a
build_image a2a-authcallout -f a2a/Dockerfile.authcallout a2a
build_image a2a-worker -f a2a/Dockerfile.worker .
build_image a2a-verifier -f a2a/Dockerfile.verifier a2a
build_image a2a-console -f a2a/Dockerfile.console a2a
build_image a2a-dispatcher -f a2a/Dockerfile.dispatcher a2a
build_image persona-cluster -f a2a/Dockerfile.persona-cluster agents/cluster/persona
build_image persona-tse -f a2a/Dockerfile.persona-tse agents/tse/persona
build_image persona-fleet-audit -f a2a/Dockerfile.persona-fleet-audit agents/fleet-audit/persona

echo "==> Pushing prebuilt images to ${EVAL_IMAGE_REGISTRY}"
ALL_IMAGES=(
  platform-agent
  credential-proxy
  agent-sandbox
  k8s-operator
  hermes-bridge
  kube-proxy
  a2a-gateway
  a2a-authcallout
  a2a-worker
  a2a-verifier
  a2a-console
  a2a-dispatcher
  persona-cluster
  persona-tse
  persona-fleet-audit
)
for name in "${ALL_IMAGES[@]}"; do
  dest="${EVAL_IMAGE_REGISTRY}/kube-agents/${name}:${COMMIT}"
  docker tag "kind.local/${name}:${TAG}" "${dest}"
  docker push "${dest}"
  docker tag "kind.local/${name}:${TAG}" "${EVAL_IMAGE_REGISTRY}/kube-agents/${name}:latest"
  docker push "${EVAL_IMAGE_REGISTRY}/kube-agents/${name}:latest" || true
done
echo "==> Prebuild complete for commit ${COMMIT}"
