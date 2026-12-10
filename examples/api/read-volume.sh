#!/usr/bin/env bash
set -euo pipefail

: "${PVCGW_TOKEN:?Set PVCGW_TOKEN to a token from your users.json}"
origin="${PVCGW_URL:-http://127.0.0.1:8080}"
base="${origin%/}/api/v1/pvc-files"
namespace="${PVCGW_PVC_NAMESPACE:-pvctree-example}"
name="${PVCGW_PVC_NAME:-active-data}"
consistency="${PVCGW_CONSISTENCY:-index-only}"

for tool in curl jq; do
  command -v "$tool" >/dev/null || { printf '%s is required\n' "$tool" >&2; exit 1; }
done

uid=$(curl --fail --silent --show-error --connect-timeout 10 --max-time 120 \
  -H "Authorization: Bearer $PVCGW_TOKEN" "$base/pvcs" |
  jq -er --arg ns "$namespace" --arg name "$name" \
    '[.[] | select(.namespace == $ns and .name == $name)] |
     if length == 1 then .[0].uid else error("PVC not visible to this token") end')

curl --fail --silent --show-error --connect-timeout 10 --max-time 120 \
  -H "Authorization: Bearer $PVCGW_TOKEN" "$base/$uid/consumers" | jq .
curl --fail --silent --show-error --connect-timeout 10 --max-time 120 --get \
  -H "Authorization: Bearer $PVCGW_TOKEN" "$base/$uid/files" \
  --data-urlencode 'path=/' --data-urlencode 'limit=200' \
  --data-urlencode "consistency=$consistency" | jq .
