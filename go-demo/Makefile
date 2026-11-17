.PHONY: test race vet run smoke build

test:
	go test ./...

race:
	go test -race ./...

vet:
	go vet ./...

run:
	go run ./cmd/notification-platform

smoke:
	bash ./scripts/smoke.sh

build:
	go build -o notification-platform ./cmd/notification-platform
