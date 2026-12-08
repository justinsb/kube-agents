#!/usr/bin/env bash
set -euo pipefail

CASE_ID="${1:?usage: run-gcp-case.sh <case-id>}"
OUT_DIR="/workspace/out"
mkdir -p "${OUT_DIR}"

write_result() {
  local passed="$1"
  local score="$2"
  local msg="$3"
  local cmd_output="${4:-}"
  local escaped_msg escaped_out
  escaped_msg="$(printf '%s' "${msg:0:4000}" | tr '\r\n' '  ' | sed 's/\\/\\\\/g; s/"/\\"/g')"
  escaped_out="$(printf '%s' "${cmd_output:0:4000}" | tr '\r\n' '  ' | sed 's/\\/\\\\/g; s/"/\\"/g')"
  cat > "${OUT_DIR}/results.json" <<EOF
{
  "schemaVersion": 1,
  "samples": [
    {
      "id": "${CASE_ID}",
      "passed": ${passed},
      "score": ${score},
      "message": "${escaped_msg}",
      "input": "gcloud projects describe \${GOOGLE_CLOUD_PROJECT} --format=value(projectId)",
      "output": "${escaped_out}",
      "transcript": [
        {
          "kind": "tool",
          "content": "gcloud projects describe ${GOOGLE_CLOUD_PROJECT:-unset} --format='value(projectId)'\\n${escaped_out}"
        },
        {
          "kind": "info",
          "content": "${escaped_msg}"
        }
      ]
    }
  ]
}
EOF
}

if [ -z "${GOOGLE_CLOUD_PROJECT:-}" ]; then
  write_result false 0.0 "GOOGLE_CLOUD_PROJECT is not set" ""
  exit 0
fi

if output="$(gcloud projects describe "${GOOGLE_CLOUD_PROJECT}" --format='value(projectId)' 2>&1)"; then
  if [ "${output}" = "${GOOGLE_CLOUD_PROJECT}" ]; then
    write_result true 1.0 "Verified GCP project ${GOOGLE_CLOUD_PROJECT} via service portal" "${output}"
  else
    write_result false 0.0 "Unexpected projectId output: ${output}" "${output}"
  fi
else
  write_result false 0.0 "gcloud projects describe failed: ${output}" "${output}"
fi
