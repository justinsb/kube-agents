#!/usr/bin/env bash
set -euo pipefail

CASE_ID="${1:?usage: run-kind-case.sh <case-id>}"
OUT_DIR="/workspace/out"
mkdir -p "${OUT_DIR}"

write_result() {
  local passed="$1"
  local score="$2"
  local msg="$3"
  local latency_s="${4:-}"
  python3 - "$CASE_ID" "$passed" "$score" "$msg" "${OUT_DIR}/results.json" "${OUT_DIR}" "${latency_s}" <<'PY'
import glob, json, os, pathlib, re, sys

case_id, passed_s, score_s, msg, out_path, out_dir, latency_s = sys.argv[1:]
passed = passed_s == "true"
score = float(score_s)

# 1. Read prompt from task.yaml if available (stopping before next key or comment line)
task_yaml_path = pathlib.Path(f"bench/tasks/{case_id}/task.yaml")
prompt_text = ""
if task_yaml_path.exists():
    raw = task_yaml_path.read_text(errors="replace")
    m = re.search(r"^prompt:\s*(?:>-\s*\n|\|\s*\n)?(.*?)(?=\n(?:[a-zA-Z_]+:|#)|\Z)", raw, re.MULTILINE | re.DOTALL)
    if m:
        prompt_text = " ".join(line.strip() for line in m.group(1).splitlines() if line.strip() and not line.strip().startswith("#"))

transcript = []
if prompt_text:
    transcript.append({"kind": "user", "content": prompt_text})

# 2. Extract structured agent output, trajectory, tokens, and actual pass/fail verdict
#    from devops-bench results.json (devops-bench exits 0 even when eval metrics fail).
agent_output = ""
input_tokens = 0
output_tokens = 0
found_result_record = False
result_files = sorted(
    glob.glob("bench/results/**/results.json", recursive=True),
    key=lambda p: os.path.getmtime(p),
    reverse=True,
)
for rf in result_files[:5]:
    try:
        data = json.loads(pathlib.Path(rf).read_text(errors="replace"))
    except Exception:
        continue
    records = data if isinstance(data, list) else [data]
    for rec in records:
        if not isinstance(rec, dict):
            continue
        found_result_record = True
        traj = rec.get("trajectory") or (rec.get("agent_result") or {}).get("trajectory") or []
        if isinstance(traj, list):
            for step in traj:
                if not isinstance(step, dict):
                    continue
                name = step.get("name") or step.get("tool") or "tool"
                args = step.get("args") or step.get("input") or ""
                res = step.get("result") or step.get("output") or ""
                status = step.get("status") or ""
                content = f"{name}({json.dumps(args) if not isinstance(args, str) else args})"
                if status:
                    content += f" [{status}]"
                if res:
                    res_str = res if isinstance(res, str) else json.dumps(res, indent=2)
                    content += f"\n{res_str[:8000]}"
                transcript.append({"kind": "tool", "content": content})

        out_val = rec.get("output") or (rec.get("agent_result") or {}).get("output") or ""
        if isinstance(out_val, str) and out_val.strip() and not agent_output:
            agent_output = out_val.strip()

        usage = rec.get("tokens") or rec.get("token_usage") or rec.get("usage") or {}
        if isinstance(usage, dict):
            input_tokens = int(usage.get("input") or usage.get("input_tokens") or usage.get("prompt_tokens") or input_tokens or 0)
            output_tokens = int(usage.get("output") or usage.get("output_tokens") or usage.get("completion_tokens") or output_tokens or 0)

        verifs = rec.get("verification_report") or rec.get("verifications") or rec.get("verification_results") or []
        scores = rec.get("scores") or rec.get("metrics") or {}
        verif_status = str(rec.get("verification_status") or "").lower()
        rec_status = str(rec.get("status") or "").lower()
        rec_error = rec.get("error") or rec.get("errors")

        if isinstance(verifs, list) and verifs:
            transcript.append({"kind": "info", "content": "=== verification_report ===\n" + json.dumps(verifs, indent=2)[:8000]})
        if isinstance(scores, dict) and scores:
            transcript.append({"kind": "info", "content": "=== scores ===\n" + json.dumps(scores, indent=2)[:8000]})

        # Grade strictly from the structured record when the harness exited 0
        if passed:
            failures = []
            if rec_error:
                failures.append(f"error={rec_error}")
            if rec_status in ("failed", "fail", "error", "timeout"):
                failures.append(f"status={rec_status}")
            if verif_status in ("failed", "fail", "error"):
                failures.append(f"verification_status={verif_status}")

            if isinstance(verifs, list) and verifs:
                for entry in verifs:
                    if not isinstance(entry, dict):
                        continue
                    vname = entry.get("name") or "check"
                    vpassed = entry.get("passed")
                    vstatus = str(entry.get("status") or entry.get("outcome") or "").lower()
                    if vpassed is False or vstatus in ("failed", "fail", "error"):
                        vreason = entry.get("reason") or entry.get("message") or vstatus or "failed"
                        failures.append(f"verification {vname}: {vreason}")

            if isinstance(scores, dict) and scores:
                numeric_scores = []
                for mname, mval in scores.items():
                    if isinstance(mval, dict):
                        mpassed = mval.get("passed")
                        mscore = mval.get("score")
                        mthresh = mval.get("threshold")
                        if isinstance(mscore, (int, float)):
                            numeric_scores.append(float(mscore))
                        if mpassed is False or (isinstance(mscore, (int, float)) and isinstance(mthresh, (int, float)) and mscore < mthresh):
                            mreason = mval.get("reason") or f"score={mscore}"
                            failures.append(f"metric {mname}: {mreason}")
                    elif isinstance(mval, (int, float)):
                        numeric_scores.append(float(mval))
                        if not verifs and float(mval) < 0.8:
                            failures.append(f"metric {mname}={mval}")
                if failures:
                    score = round(sum(numeric_scores) / len(numeric_scores), 4) if numeric_scores else 0.0

            if not verifs and not scores and not agent_output:
                failures.append("empty verification_report, scores, and agent output")

            if failures:
                passed = False
                if score >= 1.0:
                    score = 0.0
                msg = "; ".join(failures)[:4000]
        break
    if found_result_record:
        break

if passed and not found_result_record:
    passed = False
    score = 0.0
    msg = f"devops-bench produced no results.json for {case_id}"

if agent_output:
    transcript.append({"kind": "assistant", "content": agent_output})

# 3. Always attach devops-bench log, pods status, gateway logs, litellm logs, and kind-up tail
for title, filename, limit in [
    ("=== devops-bench log ===", "bench.log", 24000),
    ("=== kubeagents-system pods ===", "pods.txt", 8000),
    ("=== platform-agent-gateway logs ===", "gateway-logs.txt", 24000),
    ("=== litellm logs ===", "litellm-logs.txt", 16000),
    ("=== hack/kind-up.sh log (tail) ===", "kind-up.log", 12000),
]:
    log_path = pathlib.Path(out_dir) / filename
    if log_path.exists():
        text = log_path.read_text(errors="replace").strip()
        if text:
            transcript.append({"kind": "info", "content": f"{title}\n{text[-limit:]}"})

sample = {
    "id": case_id,
    "passed": passed,
    "score": score,
    "message": msg[:4000],
}
if prompt_text:
    sample["input"] = prompt_text
if agent_output:
    sample["output"] = agent_output[:16000]
if latency_s:
    try:
        sample["latencySeconds"] = round(float(latency_s), 2)
    except ValueError:
        pass
if input_tokens > 0:
    sample["inputTokens"] = input_tokens
if output_tokens > 0:
    sample["outputTokens"] = output_tokens
if transcript:
    sample["transcript"] = transcript

doc = {"schemaVersion": 1, "samples": [sample]}
with open(out_path, "w") as f:
    json.dump(doc, f, indent=2)
PY
}

collect_pod_logs() {
  local ctx="kind-${KIND_CLUSTER_NAME}"
  mkdir -p "${OUT_DIR}/logs"
  {
    kubectl --context "${ctx}" -n kubeagents-system get pods -o wide 2>&1 || true
  } >"${OUT_DIR}/pods.txt" 2>&1 || true
  {
    for pod in $(kubectl --context "${ctx}" -n kubeagents-system get pods -o name 2>/dev/null | grep platform-agent-gateway || true); do
      echo "--- containers in ${pod} ---"
      kubectl --context "${ctx}" -n kubeagents-system get "${pod}" -o jsonpath='{range .spec.containers[*]}{.name}{" "}{end}{"\n"}' 2>&1 || true
      for ctr in $(kubectl --context "${ctx}" -n kubeagents-system get "${pod}" -o jsonpath='{range .spec.containers[*]}{.name}{"\n"}{end}' 2>/dev/null || true); do
        echo "--- logs: ${pod} container=${ctr} ---"
        kubectl --context "${ctx}" -n kubeagents-system logs "${pod}" -c "${ctr}" --tail=250 2>&1 || true
      done
    done
  } >"${OUT_DIR}/gateway-logs.txt" 2>&1 || true
  {
    for pod in $(kubectl --context "${ctx}" -n kubeagents-system get pods -l app=litellm -o name 2>/dev/null || true); do
      echo "--- logs: ${pod} ---"
      kubectl --context "${ctx}" -n kubeagents-system logs "${pod}" --all-containers --tail=200 2>&1 || true
    done
  } >"${OUT_DIR}/litellm-logs.txt" 2>&1 || true
  cp -f "${OUT_DIR}/pods.txt" "${OUT_DIR}/gateway-logs.txt" "${OUT_DIR}/litellm-logs.txt" \
    "${OUT_DIR}/bench.log" "${OUT_DIR}/kind-up.log" "${OUT_DIR}/logs/" 2>/dev/null || true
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

# Propagate the service portal interception CA into Docker builds (and the built
# kind images) so nested containers trust TLS interception without disabling MITM.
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

cleanup() {
  kind delete cluster --name "${KIND_CLUSTER_NAME}" >/dev/null 2>&1 || true
}
trap cleanup EXIT

# Pre-create the kind cluster and trust the service portal CA inside the kind
# node's containerd so public image pulls (litellm, nats, fluent-bit, etc.)
# succeed through service portal TLS interception. hack/kind-up.sh reuses the
# existing cluster automatically.
if [ -f "${SERVICE_PORTAL_CA}" ]; then
  if ! grep -qx "${KIND_CLUSTER_NAME}" <<<"$(kind get clusters 2>/dev/null || true)"; then
    kind create cluster --name "${KIND_CLUSTER_NAME}" --wait 120s >"${OUT_DIR}/kind-create.log" 2>&1
  fi
  docker cp "${SERVICE_PORTAL_CA}" "${KIND_CLUSTER_NAME}-control-plane:/usr/local/share/ca-certificates/service-portal.crt"
  docker exec "${KIND_CLUSTER_NAME}-control-plane" sh -c "update-ca-certificates && systemctl restart containerd" >/dev/null
fi

# Pull prebuilt images from EVAL_IMAGE_REGISTRY when available so we skip docker build.
echo "==> [t=${SECONDS}s] pulling prebuilt images from ${EVAL_IMAGE_REGISTRY:-unset}" >>"${OUT_DIR}/kind-up.log"
SKIP_BUILD=0
if [ -n "${EVAL_IMAGE_REGISTRY:-}" ]; then
  COMMIT="$(git -c safe.directory='*' rev-parse HEAD 2>/dev/null || true)"
  if [ -n "${COMMIT}" ]; then
    ALL_PULLED=1
    for name in platform-agent credential-proxy agent-sandbox k8s-operator hermes-bridge kube-proxy; do
      src="${EVAL_IMAGE_REGISTRY}/kube-agents/${name}:${COMMIT}"
      if docker pull "${src}" >>"${OUT_DIR}/kind-up.log" 2>&1; then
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

echo "==> [t=${SECONDS}s] running hack/kind-up.sh (SKIP_BUILD=${SKIP_BUILD})" >>"${OUT_DIR}/kind-up.log"
DISABLE_LITELLM_NETPOL=0
if [ -f "${SERVICE_PORTAL_CA}" ]; then
  DISABLE_LITELLM_NETPOL=1
fi
if ! SKIP_BUILD="${SKIP_BUILD}" DISABLE_LITELLM_NETPOL="${DISABLE_LITELLM_NETPOL}" LITELLM_MODEL_NAME="gemini-3.8-flash" ./hack/kind-up.sh >>"${OUT_DIR}/kind-up.log" 2>&1; then
  collect_pod_logs
  write_result false 0.0 "hack/kind-up.sh failed: $(tail -n 30 "${OUT_DIR}/kind-up.log")"
  exit 0
fi

# Also mount the service portal CA into LiteLLM (prebuilt image) inside the kind cluster.
echo "==> [t=${SECONDS}s] patching litellm with service-portal CA" >>"${OUT_DIR}/kind-up.log"
if [ -f "${SERVICE_PORTAL_CA}" ]; then
  kubectl --context "kind-${KIND_CLUSTER_NAME}" -n kubeagents-system delete networkpolicy litellm-policy --ignore-not-found >>"${OUT_DIR}/kind-up.log" 2>&1 || true
  kubectl --context "kind-${KIND_CLUSTER_NAME}" -n kubeagents-system create configmap service-portal-ca \
    --from-file=service-portal-ca.crt="${SERVICE_PORTAL_CA}" --dry-run=client -o yaml | \
    kubectl --context "kind-${KIND_CLUSTER_NAME}" apply -f - >>"${OUT_DIR}/kind-up.log" 2>&1
  for deploy in $(kubectl --context "kind-${KIND_CLUSTER_NAME}" -n kubeagents-system get deploy -o name | grep -i litellm || true); do
    kubectl --context "kind-${KIND_CLUSTER_NAME}" -n kubeagents-system patch "${deploy}" --type=strategic -p '{
      "spec":{"template":{"spec":{
        "volumes":[{"name":"service-portal-ca","configMap":{"name":"service-portal-ca"}}],
        "containers":[{"name":"litellm-container",
          "env":[
            {"name":"SSL_CERT_FILE","value":"/etc/service-portal/service-portal-ca.crt"},
            {"name":"REQUESTS_CA_BUNDLE","value":"/etc/service-portal/service-portal-ca.crt"},
            {"name":"CURL_CA_BUNDLE","value":"/etc/service-portal/service-portal-ca.crt"}
          ],
          "volumeMounts":[{"name":"service-portal-ca","mountPath":"/etc/service-portal","readOnly":true}]
        }]
      }}}
    }' >>"${OUT_DIR}/kind-up.log" 2>&1
    kubectl --context "kind-${KIND_CLUSTER_NAME}" -n kubeagents-system rollout status "${deploy}" --timeout=120s >>"${OUT_DIR}/kind-up.log" 2>&1
  done
fi

# Wait for k8s-operator to finish any follow-on rollout of platform-agent-gateway
# triggered after litellm restarts and exposes /v1/models, and wait until only
# one Ready gateway pod exists so devops-bench never hits a terminating pod.
echo "==> [t=${SECONDS}s] waiting for platform-agent-gateway to settle" >>"${OUT_DIR}/kind-up.log"
sleep 30
for _ in $(seq 1 30); do
  kubectl --context "kind-${KIND_CLUSTER_NAME}" -n kubeagents-system rollout status deploy/platform-agent-gateway --timeout=300s >>"${OUT_DIR}/kind-up.log" 2>&1 || true
  GW_PODS="$(kubectl --context "kind-${KIND_CLUSTER_NAME}" -n kubeagents-system get pods -o name | grep platform-agent-gateway | wc -l | tr -d ' ')"
  if [ "${GW_PODS}" = "1" ]; then
    sleep 15
    GW_PODS_AFTER="$(kubectl --context "kind-${KIND_CLUSTER_NAME}" -n kubeagents-system get pods -o name | grep platform-agent-gateway | wc -l | tr -d ' ')"
    if [ "${GW_PODS_AFTER}" = "1" ]; then
      break
    fi
  fi
  sleep 5
done
echo "==> [t=${SECONDS}s] starting devops-bench" >>"${OUT_DIR}/kind-up.log"

API_SERVER_KEY="$(kubectl --context "kind-${KIND_CLUSTER_NAME}" -n kubeagents-system get secret platform-agent-secrets -o go-template='{{index .data "API_SERVER_KEY" | base64decode}}')"
export AGENT_CLUSTER_CONTEXT="kind-${KIND_CLUSTER_NAME}"
export PLATFORM_AGENT_TOKEN="${API_SERVER_KEY}"
export JUDGE_PROVIDER="gemini"
export JUDGE_MODEL="gemini-3.8-flash"
export AGENT_API_KEY="${GEMINI_API_KEY}"
export BENCH_TF_ROOT="./tf"
export PROJECT_ID="${GOOGLE_CLOUD_PROJECT:-kind}"
export CLUSTER_NAME="kind"

BENCH_START_SECS="${SECONDS}"
if (cd bench && uv sync && uv run devops-bench "./tasks/${CASE_ID}" --agent-type kubeagents) >"${OUT_DIR}/bench.log" 2>&1; then
  collect_pod_logs
  write_result true 1.0 "devops-bench ${CASE_ID} passed" "$((SECONDS - BENCH_START_SECS))"
else
  collect_pod_logs
  write_result false 0.0 "devops-bench ${CASE_ID} failed: $(tail -n 30 "${OUT_DIR}/bench.log")" "$((SECONDS - BENCH_START_SECS))"
fi
