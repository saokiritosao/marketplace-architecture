FROM golang:1.27-alpine AS builder
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /notification-platform ./cmd/notification-platform

FROM alpine:3.22
RUN addgroup -S app && adduser -S app -G app && mkdir -p /var/lib/notification && chown app:app /var/lib/notification
USER app
COPY --from=builder /notification-platform /usr/local/bin/notification-platform
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/notification-platform", "-listen", "0.0.0.0:8080", "-journal", "/var/lib/notification/journal.jsonl"]
