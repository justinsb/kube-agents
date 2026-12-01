#!/usr/bin/env bash
set -euo pipefail

export DEBIAN_FRONTEND=noninteractive
export PATH="/usr/local/bin:$HOME/.local/bin:$PATH"

LOG_FILE="/tmp/kind-up.log"
: >"${LOG_FILE}"

echo "==> [t=${SECONDS}s] installing tools" | tee -a "${LOG_FILE}"
apt-get update -qq
apt-get install -y -qq --no-install-recommends \
  ca-certificates curl git openssh-client openssl python3 docker.io docker-buildx >/dev/null
export DOCKER_BUILDKIT=1

# Wait for DinD sidecar
for _ in $(seq 1 30); do
  if docker info >/dev/null 2>&1; then
    break
  fi
  sleep 2
done
if ! docker info >/dev/null 2>&1; then
  echo "ERROR: Docker daemon at DOCKER_HOST=${DOCKER_HOST:-unset} not reachable" >&2
  exit 1
fi

ARCH="$(dpkg --print-architecture)"
if ! command -v kind >/dev/null 2>&1; then
  curl -fsSL "https://github.com/kubernetes-sigs/kind/releases/download/v0.27.0/kind-linux-${ARCH}" -o /usr/local/bin/kind
  chmod +x /usr/local/bin/kind
fi
if ! command -v kubectl >/dev/null 2>&1; then
  KUBECTL_VER="v1.32.2"
  curl -fsSL "https://dl.k8s.io/release/${KUBECTL_VER}/bin/linux/${ARCH}/kubectl" -o /usr/local/bin/kubectl
  chmod +x /usr/local/bin/kubectl
fi
if ! command -v helm >/dev/null 2>&1; then
  curl -fsSL "https://get.helm.sh/helm-v3.21.4-linux-${ARCH}.tar.gz" | tar -xz -C /tmp
  mv "/tmp/linux-${ARCH}/helm" /usr/local/bin/helm
  chmod +x /usr/local/bin/helm
fi
if ! command -v uv >/dev/null 2>&1; then
  curl -LsSf https://astral.sh/uv/install.sh | sh
fi

export GEMINI_API_KEY="${GEMINI_API_KEY:-service-portal-placeholder}"
export KIND_CLUSTER_NAME="kube-agents-eval"
SERVICE_PORTAL_CA="/etc/service-portal/ca/tls.crt"

# Create the kind cluster with MutatingAdmissionPolicy enabled (via EVAL_KIND_CONFIG)
# and install the service portal CA + MutatingAdmissionPolicy (via EVAL_KIND_TRUST_SCRIPT)
# so every pod in kubeagents-system (including LiteLLM) trusts service portal TLS on first boot.
echo "==> [t=${SECONDS}s] creating kind cluster ${KIND_CLUSTER_NAME}" | tee -a "${LOG_FILE}"
if ! grep -qx "${KIND_CLUSTER_NAME}" <<<"$(kind get clusters 2>/dev/null || true)"; then
  if [ -n "${EVAL_KIND_CONFIG:-}" ] && [ -f "${EVAL_KIND_CONFIG}" ]; then
    kind create cluster --name "${KIND_CLUSTER_NAME}" --config "${EVAL_KIND_CONFIG}" --wait 120s >>"${LOG_FILE}" 2>&1
  else
    kind create cluster --name "${KIND_CLUSTER_NAME}" --wait 120s >>"${LOG_FILE}" 2>&1
  fi
fi

if [ -n "${EVAL_KIND_TRUST_SCRIPT:-}" ] && [ -f "${EVAL_KIND_TRUST_SCRIPT}" ]; then
  echo "==> [t=${SECONDS}s] applying service portal CA trust + MutatingAdmissionPolicy" | tee -a "${LOG_FILE}"
  sh "${EVAL_KIND_TRUST_SCRIPT}" "${KIND_CLUSTER_NAME}" >>"${LOG_FILE}" 2>&1
elif [ -f "${SERVICE_PORTAL_CA}" ]; then
  docker cp -L "${SERVICE_PORTAL_CA}" "${KIND_CLUSTER_NAME}-control-plane:/usr/local/share/ca-certificates/service-portal.crt"
  docker exec "${KIND_CLUSTER_NAME}-control-plane" sh -c "chmod 0644 /usr/local/share/ca-certificates/service-portal.crt && update-ca-certificates && systemctl restart containerd" >>"${LOG_FILE}" 2>&1
fi

# Pull prebuilt images from EVAL_IMAGE_REGISTRY when available so we skip docker build.
echo "==> [t=${SECONDS}s] pulling prebuilt images from ${EVAL_IMAGE_REGISTRY:-unset}" | tee -a "${LOG_FILE}"
SKIP_BUILD=0
if [ -n "${EVAL_IMAGE_REGISTRY:-}" ]; then
  COMMIT="$(git -c safe.directory='*' rev-parse HEAD 2>/dev/null || true)"
  if [ -n "${COMMIT}" ]; then
    ALL_PULLED=1
    for name in platform-agent credential-proxy agent-sandbox k8s-operator hermes-bridge kube-proxy; do
      src="${EVAL_IMAGE_REGISTRY}/kube-agents/${name}:${COMMIT}"
      if docker pull "${src}" >>"${LOG_FILE}" 2>&1; then
        docker tag "${src}" "kind.local/${name}:kind-local"
      else
        ALL_PULLED=0
        break
      fi
    done
    if [ "${ALL_PULLED}" = "1" ]; then
      SKIP_BUILD=1
    fi
  fi
fi

echo "==> [t=${SECONDS}s] running hack/kind-up.sh (SKIP_BUILD=${SKIP_BUILD})" | tee -a "${LOG_FILE}"
DISABLE_LITELLM_NETPOL=0
if [ -f "${SERVICE_PORTAL_CA}" ]; then
  DISABLE_LITELLM_NETPOL=1
fi
SKIP_BUILD="${SKIP_BUILD}" DISABLE_LITELLM_NETPOL="${DISABLE_LITELLM_NETPOL}" LITELLM_MODEL_NAME="gemini-3.8-flash" \
  ./hack/kind-up.sh >>"${LOG_FILE}" 2>&1

# Pre-sync the devops-bench virtualenv once per warm sandbox.
echo "==> [t=${SECONDS}s] syncing bench virtualenv" | tee -a "${LOG_FILE}"
(cd bench && uv sync) >>"${LOG_FILE}" 2>&1

echo "==> [t=${SECONDS}s] warm kind sandbox ready" | tee -a "${LOG_FILE}"
