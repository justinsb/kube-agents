#!/usr/bin/env bash
set -euo pipefail

[ -f /tmp/eval-gcp-env.sh ] || exit 1
# shellcheck source=/dev/null
source /tmp/eval-gcp-env.sh

CTX="${AGENT_CLUSTER_CONTEXT}"
kubectl config use-context "${CTX}" >/dev/null 2>&1 || true

# Verify core platform-agent & A2A workloads on platform-agent-host are healthy.
kubectl --context "${CTX}" -n kubeagents-system rollout status deploy/platform-agent-gateway --timeout=30s >/dev/null
kubectl --context "${CTX}" -n kubeagents-system rollout status deploy/platform-agent-a2a-gateway --timeout=30s >/dev/null
kubectl --context "${CTX}" -n kubeagents-system get pods -l app=litellm -o jsonpath='{.items[0].status.containerStatuses[0].ready}' | grep -qx true
