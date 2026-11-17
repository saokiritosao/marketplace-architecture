package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"notification-platform-demo/internal/platform"
)

func main() {
	addr := flag.String("listen", "127.0.0.1:8080", "HTTP listen address (demo only)")
	journal := flag.String("journal", "./var/journal.jsonl", "append-only durable journal path")
	flag.Parse()

	store, err := platform.OpenStore(*journal)
	if err != nil {
		log.Fatal(err)
	}
	defer store.Close()

	provider := platform.NewDemoProvider()
	engine := platform.NewEngine(store, provider)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	go engine.Run(ctx)

	server := &http.Server{Addr: *addr, Handler: (&platform.HTTPServer{Store: store, Provider: provider}).Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		_ = server.Shutdown(shutdown)
	}()
	log.Printf("notification demo on http://%s; journal: %s", *addr, *journal)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}
