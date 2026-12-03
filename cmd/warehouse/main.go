package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"warehouse/internal/demo"
	"warehouse/internal/infra"
	"warehouse/internal/service"
)

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("нужна команда init, wms, consumer, lag, check или healthcheck")
	}
	switch args[0] {
	case "init":
		if err := infra.InitializeTopics(ctx, infra.Client()); err != nil {
			return err
		}
		if err := infra.Migrate(ctx); err != nil {
			return err
		}
		_, err := infra.LoadSchemas(ctx, true)
		return err
	case "wms":
		return service.WMS(ctx)
	case "consumer":
		return service.Consumer(ctx)
	case "lag":
		return service.Lag(ctx)
	case "check":
		if len(args) != 3 {
			return fmt.Errorf("check <фаза> <идентификатор запуска>")
		}
		return demo.Run(ctx, args[1], args[2])
	case "healthcheck":
		c := http.Client{Timeout: 12 * time.Second}
		r, err := c.Get("http://127.0.0.1:9100/health")
		if err != nil {
			return err
		}
		defer r.Body.Close()
		if r.StatusCode != 200 {
			return fmt.Errorf("health: %s", r.Status)
		}
		return nil
	default:
		return fmt.Errorf("неизвестная команда %q", args[0])
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		log.Fatal(err)
	}
}
