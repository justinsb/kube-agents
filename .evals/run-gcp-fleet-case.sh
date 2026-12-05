#!/usr/bin/env bash
set -euo pipefail

CASE_ID="${1:?usage: run-gcp-fleet-case.sh <case-id>}"
OUT_DIR="/workspace/out"
mkdir -p "${OUT_DIR}"

export DEBIAN_FRONTEND=noninteractive
export PATH="/usr/local/bin:$HOME/.local/bin:$PATH"
export GEMINI_API_KEY="${GEMINI_API_KEY:-service-portal-placeholder}"

write_result() {
  local passed="$1"
  local score="$2"
  local msg="$3"
  local latency_s="${4:-}"
  if command -v uv >/dev/null 2>&1 && [ -d bench ]; then
    uv run --project bench python3 .evals/format_results.py \
      "$CASE_ID" "$passed" "$score" "$msg" "${OUT_DIR}/results.json" "${OUT_DIR}" "${latency_s}"
  else
    python3 .evals/format_results.py \
      "$CASE_ID" "$passed" "$score" "$msg" "${OUT_DIR}/results.json" "${OUT_DIR}" "${latency_s}"
  fi
}

collect_pod_logs() {
  local ctx="${AGENT_CLUSTER_CONTEXT:-}"
  [ -n "${ctx}" ] || return 0
  mkdir -p "${OUT_DIR}/logs"
  {
    kubectl --context "${ctx}" -n kubeagents-system get pods -o wide 2>&1 || true
    kubectl --context "${ctx}" -n kubeagents-system-profiles get pods -o wide 2>&1 || true
  } >"${OUT_DIR}/pods.txt" 2>&1 || true
  {
    for pod in $(kubectl --context "${ctx}" -n kubeagents-system get pods -o name 2>/dev/null | grep -E 'platform-agent-gateway|platform-agent-a2a-gateway' || true); do
      for ctr in $(kubectl --context "${ctx}" -n kubeagents-system get "${pod}" -o jsonpath='{range .spec.containers[*]}{.name}{"\n"}{end}' 2>/dev/null || true); do
        echo "--- logs: ${pod} container=${ctr} ---"
        kubectl --context "${ctx}" -n kubeagents-system logs "${pod}" -c "${ctr}" --tail=200 2>&1 || true
      done
    done
  } >"${OUT_DIR}/gateway-logs.txt" 2>&1 || true
  cp -f "${OUT_DIR}/pods.txt" "${OUT_DIR}/gateway-logs.txt" "${OUT_DIR}/bench.log" /tmp/gcp-setup.log "${OUT_DIR}/logs/" 2>/dev/null || true
}

if [ ! -f /tmp/eval-gcp-env.sh ]; then
  if ! bash .evals/setup-gcp-fleet.sh; then
    cp -f /tmp/gcp-setup.log "${OUT_DIR}/gcp-setup.log" 2>/dev/null || true
    write_result false 0.0 "setup-gcp-fleet.sh failed: $(tail -n 30 /tmp/gcp-setup.log 2>/dev/null || true)"
    exit 0
  fi
fi
# shellcheck source=/dev/null
source /tmp/eval-gcp-env.sh
cp -f /tmp/gcp-setup.log "${OUT_DIR}/gcp-setup.log" 2>/dev/null || true

# Clean any prior devops-bench results from an earlier task in this warm sandbox.
rm -rf bench/results

API_SERVER_KEY="$(kubectl --context "${AGENT_CLUSTER_CONTEXT}" -n kubeagents-system get secret platform-agent-secrets -o go-template='{{index .data "API_SERVER_KEY" | base64decode}}')"
export PLATFORM_AGENT_TOKEN="${API_SERVER_KEY}"
export AGENT_TRANSPORT="${AGENT_TRANSPORT:-inject}"
if [ "${AGENT_TRANSPORT}" = "inject" ]; then
  AGENT_INJECT_TOKEN="$(kubectl --context "${AGENT_CLUSTER_CONTEXT}" -n kubeagents-system get secret platform-agent-a2a-inject -o go-template='{{index .data "token" | base64decode}}')"
  export AGENT_INJECT_TOKEN
fi

# Judge runs inside the eval-runner sandbox via Service Portal GEMINI_API_KEY.
export JUDGE_PROVIDER="gemini"
export JUDGE_MODEL="${JUDGE_MODEL:-gemini-3.8-flash}"
export AGENT_API_KEY="${GEMINI_API_KEY}"
export BENCH_TF_ROOT="./tf"
export TF_VAR_reuse_existing_cluster="true"
export TF_VAR_project_id="${PROJECT_ID}"
export TF_VAR_host_cluster_name="${CLUSTER_NAME}"
export TF_VAR_host_cluster_location="${REGION}"

# Ensure ambient context starts on host cluster before task deployer runs.
kubectl config use-context "${AGENT_CLUSTER_CONTEXT}" >/dev/null 2>&1 || true

BENCH_START_SECS="${SECONDS}"
if (cd bench && uv run devops-bench "./tasks/${CASE_ID}" --agent-type kubeagents) >"${OUT_DIR}/bench.log" 2>&1; then
  collect_pod_logs
  write_result true 1.0 "devops-bench ${CASE_ID} passed" "$((SECONDS - BENCH_START_SECS))"
else
  collect_pod_logs
  write_result false 0.0 "devops-bench ${CASE_ID} failed: $(tail -n 30 "${OUT_DIR}/bench.log")" "$((SECONDS - BENCH_START_SECS))"
fi
