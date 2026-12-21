#!/bin/bash
# Run sdk_e2e.py against an agent-sandbox deployment.
#   API_HOST       host:port of the ApiServer (e.g. a Pod IP:10000 when Pod IPs are
#                  routable); unset: kubectl port-forward to svc/agent-sandbox
#   PYTHON         python with `e2b` (and optionally `e2b-code-interpreter`) installed
#   NS             namespace (default agent-sandbox)
#   E2B_API_KEY / E2B_API_KEY_OTHER   two keys from the agent-sandbox Secret
#   E2E_CAPACITY, E2E_CODE_TEMPLATE   see sdk_e2e.py
set -euo pipefail
NS=${NS:-agent-sandbox}
if [ -z "${API_HOST:-}" ]; then
  PORT=${PORT:-18080}
  kubectl -n "$NS" port-forward svc/agent-sandbox "$PORT:80" >/dev/null 2>&1 &
  PF=$!
  trap 'kill $PF 2>/dev/null' EXIT
  API_HOST=localhost:$PORT
fi
for _ in $(seq 50); do curl -sf "$API_HOST/healthz" >/dev/null && break; sleep 0.2; done
E2B_API_URL="http://$API_HOST/api/e2b" E2B_DOMAIN="$API_HOST" \
  "${PYTHON:-python3}" "$(dirname "$0")/sdk_e2e.py"
