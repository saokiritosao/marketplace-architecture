# Notification Platform - Go demo

Небольшой учебный Go-сервис к архитектурному RFC. На нём можно локально посмотреть, как работают идемпотентность, повторы и переключение на резервный канал. Сервис использует только стандартную библиотеку Go и не заменяет production-систему на Kafka и PostgreSQL.

## Требования и запуск

- Go 1.23+ для локального прототипа; для production используйте поддерживаемый релиз Go.
- Linux/macOS/Windows (исходники переносимы); `curl` и Python 3 нужны только для smoke-скрипта.

```bash
cd go-demo
go test ./...
go test -race ./...     # если toolchain поддерживает race detector
go run ./cmd/notification-platform
```

Сервер слушает `http://127.0.0.1:8080`. Journal по умолчанию: `./var/journal.jsonl`. После остановки и повторного запуска история восстанавливается из файла.

В другом терминале:

```bash
cd go-demo
bash scripts/smoke.sh
```

Команды вручную:

```bash
curl -X PUT http://127.0.0.1:8080/demo/providers/PUSH/rejected
curl -X PUT http://127.0.0.1:8080/demo/providers/SMS/accepted
curl -s http://127.0.0.1:8080/healthz
curl -s -X POST http://127.0.0.1:8080/v1/notifications \
  -H 'Content-Type: application/json' \
  --data-binary @examples/transaction.json
curl -s -X PUT http://127.0.0.1:8080/v1/preferences/demo-user-1 \
  -H 'Content-Type: application/json' \
  --data-binary @examples/preferences.json
curl -s http://127.0.0.1:8080/metrics
```

Проверить ответ `notification_id` через `GET /v1/notifications/{id}`. Второй POST с идентичным телом и ключом: HTTP 200 и `idempotent_replay=true`; тот же ключ с другим содержимым: HTTP 409.

## Демо аварийных сценариев

`PUT /demo/providers/{PUSH|SMS|EMAIL}/{mode}` (только локальный стенд):

- `accepted`: провайдер принял запрос;
- `rejected`: окончательный отказ (push -> SMS);
- `temporary`: временный сбой, до двух повторов с backoff, затем failover;
- `unknown_accepted`: запрос принят провайдером, ответ потерян; статус выясняется через `Lookup`, SMS **не** отправляется;
- `unknown_unconfirmed`: подтверждения нет, после grace window выполняется SMS с пометкой `duplicate_risk=true`.

Приоритет каналов задаётся `preferred_channels` и ограничивается политикой. По умолчанию `PUSH -> SMS -> EMAIL`. Критические транзакционные не отключаются через preferences, маркетинговые по умолчанию подавляются без opt-in.

## Что реализовано и что нет

**Реализовано и протестировано:** REST POST/GET, идемпотентность, 409 конфликт payload, WAL-подобный JSONL с `fsync` и восстановлением, последовательные канальные попытки, retry, авто-failover, статус UNKNOWN и reconciliation, пользовательские предпочтения, базовые метрики, HTTP smoke, unit и race tests.

**Не реализовано:** Kafka, PostgreSQL, real push/SMS/email, настоящая репликация, multi-AZ и RPO=0, multi-process coordination, rate-limits, mTLS/OAuth, реальные delivery receipts, полноценная телеметрия, high load 10k RPS, правовые политики. Локальный JSONL-журнал не предназначен для 30 млн событий/сутки и не заменяет HA базу данных. End-to-end delivery не гарантирована.

Поэтому **SLO и Go 10k RPS являются проектными требованиями RFC, а не характеристиками прототипа**. Реализация для production обозначена на диаграммах и в RFC: Go + `pgx/v5` + franz-go (Kafka) + PostgreSQL outbox + Redis + OTel. Компоненты требуют отдельного внедрения, интеграционных и нагрузочных тестов.

В прототипе нет аутентификации. По умолчанию он доступен только на `127.0.0.1`; не открывайте его в публичную сеть. Демонстрационные endpoints управления провайдерами необходимо удалить в production.
