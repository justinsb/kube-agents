#!/usr/bin/env bash
set -euo pipefail

CASE_ID="${1:?usage: run-kind-case.sh <case-id>}"
OUT_DIR="/workspace/out"
mkdir -p "${OUT_DIR}"

write_result() {
  local passed="$1"
  local score="$2"
  local msg="$3"
  python3 - "$CASE_ID" "$passed" "$score" "$msg" "${OUT_DIR}/results.json" <<'PY'
import json, sys
case_id, passed_s, score_s, msg, out_path = sys.argv[1:]
doc = {
    "schemaVersion": 1,
    "samples": [
        {
            "id": case_id,
            "passed": passed_s == "true",
            "score": float(score_s),
            "message": msg[:4000],
        }
    ],
}
with open(out_path, "w") as f:
    json.dump(doc, f, indent=2)
PY
}

export DEBIAN_FRONTEND=noninteractive
export PATH="/usr/local/bin:$HOME/.local/bin:$PATH"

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
  write_result false 0.0 "Docker daemon at DOCKER_HOST=${DOCKER_HOST:-unset} not reachable"
  exit 0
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

cleanup() {
  kind delete cluster --name "${KIND_CLUSTER_NAME}" >/dev/null 2>&1 || true
}
trap cleanup EXIT

if ! ./hack/kind-up.sh >"${OUT_DIR}/kind-up.log" 2>&1; then
  write_result false 0.0 "hack/kind-up.sh failed: $(tail -n 30 "${OUT_DIR}/kind-up.log")"
  exit 0
fi

API_SERVER_KEY="$(kubectl --context "kind-${KIND_CLUSTER_NAME}" -n kubeagents-system get secret platform-agent-secrets -o go-template='{{index .data "API_SERVER_KEY" | base64decode}}')"
export AGENT_CLUSTER_CONTEXT="kind-${KIND_CLUSTER_NAME}"
export PLATFORM_AGENT_TOKEN="${API_SERVER_KEY}"
export JUDGE_PROVIDER="gemini"
export JUDGE_MODEL="gemini-3.8-flash"
export AGENT_API_KEY="${GEMINI_API_KEY}"
export BENCH_TF_ROOT="./tf"
export PROJECT_ID="${GOOGLE_CLOUD_PROJECT:-kind}"
export CLUSTER_NAME="kind"

if (cd bench && uv sync && uv run devops-bench "./tasks/${CASE_ID}" --agent-type kubeagents) >"${OUT_DIR}/bench.log" 2>&1; then
  write_result true 1.0 "devops-bench ${CASE_ID} passed"
else
  write_result false 0.0 "devops-bench ${CASE_ID} failed: $(tail -n 30 "${OUT_DIR}/bench.log")"
fi
