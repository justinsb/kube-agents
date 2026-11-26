#!/usr/bin/env bash
set -euo pipefail

CASE_ID="${1:?usage: run-gcp-case.sh <case-id>}"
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

if [ -z "${GOOGLE_CLOUD_PROJECT:-}" ]; then
  write_result false 0.0 "GOOGLE_CLOUD_PROJECT is not set"
  exit 0
fi

if output="$(gcloud projects describe "${GOOGLE_CLOUD_PROJECT}" --format='value(projectId)' 2>&1)"; then
  if [ "${output}" = "${GOOGLE_CLOUD_PROJECT}" ]; then
    write_result true 1.0 "Verified GCP project ${GOOGLE_CLOUD_PROJECT} via service portal"
  else
    write_result false 0.0 "Unexpected projectId output: ${output}"
  fi
else
  write_result false 0.0 "gcloud projects describe failed: ${output}"
fi
