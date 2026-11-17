#!/usr/bin/env bash
set -euo pipefail
BASE="${BASE:-http://127.0.0.1:8080}"
HERE="$(cd "$(dirname "$0")/.." && pwd)"
echo "1) Провайдер push отказал; резерв SMS доступен"
curl -sSf -X PUT "$BASE/demo/providers/PUSH/rejected" | python3 -m json.tool
curl -sSf -X PUT "$BASE/demo/providers/SMS/accepted" | python3 -m json.tool
KEY="transfer-$(date +%s)-$$"
python3 - "$HERE/examples/transaction.json" "$KEY" > /tmp/np-request-$$.json <<'PY'
import json,sys
with open(sys.argv[1],encoding='utf-8') as f: data=json.load(f)
data['idempotency_key']=sys.argv[2]
print(json.dumps(data,ensure_ascii=False))
PY
trap 'rm -f /tmp/np-request-$$.json' EXIT
curl -sSf -X POST "$BASE/v1/notifications" -H 'Content-Type: application/json' --data-binary @/tmp/np-request-$$.json > /tmp/np-response-$$.json
trap 'rm -f /tmp/np-request-$$.json /tmp/np-response-$$.json' EXIT
cat /tmp/np-response-$$.json | python3 -m json.tool
ID="$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1]))["notification_id"])' /tmp/np-response-$$.json)"
echo "2) Повторный POST с тем же ключом -> idempotent_replay=true"
curl -sSf -X POST "$BASE/v1/notifications" -H 'Content-Type: application/json' --data-binary @/tmp/np-request-$$.json | python3 -m json.tool
sleep 0.5
echo "3) Статус и список попыток; PUSH failure -> SMS accepted"
curl -sSf "$BASE/v1/notifications/$ID" | python3 -m json.tool
echo "4) Метрики"
curl -sSf "$BASE/metrics"
