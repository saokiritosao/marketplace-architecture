#!/bin/sh
set -eu
cd "$(dirname "$0")"
if docker compose version >/dev/null 2>&1; then
  dc() { docker compose "$@"; }
elif command -v docker-compose >/dev/null 2>&1; then
  dc() { docker-compose "$@"; }
else
  echo "Для сценариев нужен Docker Compose" >&2
  exit 127
fi

phase() { dc exec -T wms /warehouse check "$1" "$run"; }

ring() {
  tries=0
  while [ "$tries" -lt 120 ]; do
    status=$(dc exec -T cassandra-1 nodetool status) || status=''
    counts=$(echo "$status" | awk '$1=="UN"{u++} $1=="DN"{d++} END{print u+0, d+0}')
    if [ "$counts" = "$1 $2" ]; then echo "$status"; return 0; fi
    tries=$((tries+1))
    sleep 3
  done
  echo "Не дождались $1 UN и $2 DN" >&2
  return 1
}

restore=''
cleanup() { if [ -n "$restore" ]; then dc start "$restore"; fi; }
trap cleanup EXIT
trap 'exit 130' INT TERM
if [ "$#" -eq 0 ]; then set -- 1 2 3 4 5 6 7 8; fi
tries=0
until dc exec -T consumer /warehouse healthcheck >/dev/null 2>&1; do
  tries=$((tries+1))
  if [ "$tries" -ge 180 ]; then echo 'Consumer не готов' >&2; exit 1; fi
  sleep 3
done
for n in "$@"; do
  run="$n-$(date +%s)-$$"
  echo "Сценарий $n, SKU-$run"
  case "$n" in
    1|2|3|4|5|8) phase "$n" ;;
    6)
      ring 3 0
      phase 6-before
      restore=cassandra-2
      dc stop cassandra-2
      ring 2 1
      phase 6-down
      dc start cassandra-2
      restore=''
      ring 3 0 ;;
    7)
      phase 7-before
      restore=consumer
      dc stop consumer
      phase 7-queue
      phase 7-alert
      dc start consumer
      restore=''
      phase 7-after ;;
    *) echo "Номер сценария должен быть от 1 до 8" >&2; exit 2 ;;
  esac
  echo "Сценарий $n: OK"
done
