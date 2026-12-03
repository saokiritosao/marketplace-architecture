FROM golang:1.23.12-bookworm AS build
WORKDIR /src
COPY go.* ./
RUN go mod download
COPY . .
RUN go test -mod=mod ./... && go vet -mod=mod ./... && CGO_ENABLED=0 go build -mod=mod -trimpath -o /out/warehouse ./cmd/warehouse

FROM alpine:3.21
WORKDIR /app
COPY --from=build /out/warehouse /warehouse
COPY schemas schemas
COPY migrations migrations
USER 65532:65532
ENTRYPOINT ["/warehouse"]
CMD ["consumer"]
