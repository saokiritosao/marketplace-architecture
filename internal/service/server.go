package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	kafka "github.com/segmentio/kafka-go"
	"warehouse/internal/infra"
	"warehouse/internal/stock"
)

func jsonReply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		log.Print(err)
	}
}

func fail(w http.ResponseWriter, status int, err error) {
	jsonReply(w, status, map[string]string{"error": err.Error()})
}

func serve(ctx context.Context, addr string, h http.Handler) error {
	s := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 5 * time.Second}
	go func() { <-ctx.Done(); _ = s.Close() }()
	err := s.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func WMS(ctx context.Context) error {
	codec, err := infra.LoadSchemas(ctx, false)
	if err != nil {
		return err
	}
	k := infra.Client()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /events", func(w http.ResponseWriter, r *http.Request) {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 65536))
		dec.DisallowUnknownFields()
		var e stock.Event
		if err := dec.Decode(&e); err != nil {
			fail(w, 400, err)
			return
		}
		if dec.Decode(new(any)) != io.EOF {
			fail(w, 400, fmt.Errorf("ожидался один JSON-объект"))
			return
		}
		version := 1
		if v := r.URL.Query().Get("version"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				fail(w, 400, err)
				return
			}
			version = n
		}
		if e.Type == "" {
			fail(w, 400, fmt.Errorf("нужен event_type"))
			return
		}
		if e.ID == "" {
			e.ID = stock.NewID()
		}
		if e.Time == "" {
			e.Time = time.Now().UTC().Format(time.RFC3339Nano)
		}
		raw, err := codec.Encode(e, version)
		if err != nil {
			fail(w, 400, err)
			return
		}
		offset, err := infra.Publish(r.Context(), k, infra.Topic, []byte("main"), raw)
		if err != nil {
			fail(w, 503, err)
			return
		}
		jsonReply(w, 202, map[string]any{"event_id": e.ID, "partition": 0, "offset": offset})
	})
	return serve(ctx, ":8080", mux)
}

type metrics struct {
	reg         *prometheus.Registry
	lag         *prometheus.GaugeVec
	applied     *prometheus.CounterVec
	duration    prometheus.Histogram
	writeErrors prometheus.Counter
}

func newMetrics() *metrics {
	m := &metrics{
		reg:         prometheus.NewRegistry(),
		lag:         prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "consumer_lag", Help: "Partition end minus committed group offset."}, []string{"partition"}),
		applied:     prometheus.NewCounterVec(prometheus.CounterOpts{Name: "events_processed_total", Help: "Applied warehouse events."}, []string{"event_type"}),
		duration:    prometheus.NewHistogram(prometheus.HistogramOpts{Name: "event_processing_duration_seconds", Help: "Record handling time including commit."}),
		writeErrors: prometheus.NewCounter(prometheus.CounterOpts{Name: "cassandra_write_errors_total", Help: "Failed state write requests."}),
	}
	m.reg.MustRegister(m.lag, m.applied, m.duration, m.writeErrors)
	for _, kind := range stock.Kinds {
		m.applied.WithLabelValues(kind)
	}
	return m
}

func (m *metrics) sample(ctx context.Context, k *kafka.Client) {
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		p, err := infra.Offsets(ctx, k)
		if err != nil {
			m.lag.DeleteLabelValues("0")
		} else {
			m.lag.WithLabelValues("0").Set(float64(max(int64(0), p.End-p.Committed)))
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func Lag(ctx context.Context) error {
	m := newMetrics()
	go m.sample(ctx, infra.Client())
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{}))
	return serve(ctx, ":9101", mux)
}

func consume(ctx context.Context, db *infra.DB, codec *infra.Codec, k *kafka.Client, m *metrics, ready *atomic.Bool) error {
	group, err := kafka.NewConsumerGroup(kafka.ConsumerGroupConfig{ID: infra.Group, Brokers: []string{infra.Broker()}, Topics: []string{infra.Topic}, StartOffset: kafka.FirstOffset})
	if err != nil {
		return err
	}
	defer group.Close()
	for {
		generation, err := group.Next(ctx)
		if err != nil {
			return err
		}
		assign := generation.Assignments[infra.Topic]
		if len(assign) == 0 {
			continue
		}
		part := assign[0]
		generation.Start(func(gctx context.Context) {
			r := kafka.NewReader(kafka.ReaderConfig{Brokers: []string{infra.Broker()}, Topic: infra.Topic, Partition: part.ID, MinBytes: 1, MaxBytes: 2 << 20})
			defer r.Close()
			if err := r.SetOffset(part.Offset); err != nil {
				log.Print(err)
				return
			}
			ready.Store(true)
			defer ready.Store(false)
			for {
				msg, err := r.FetchMessage(gctx)
				if err != nil {
					if gctx.Err() == nil {
						log.Print(err)
					}
					return
				}
				start := time.Now()
				e, result, err := deliver(gctx, db, codec, msg, func(key, value []byte) error {
					_, err := infra.Publish(gctx, k, infra.DLQ, key, value)
					return err
				}, func(next int64) error {
					return generation.CommitOffsets(map[string]map[int]int64{infra.Topic: {part.ID: next}})
				})
				m.duration.Observe(time.Since(start).Seconds())
				if err != nil {
					log.Printf("partition=%d offset=%d retry: %v", part.ID, msg.Offset, err)
					return
				}
				if result == "applied" {
					m.applied.WithLabelValues(e.Type).Inc()
				}
				log.Printf("result=%s event_id=%s event_type=%s partition=%d offset=%d", result, e.ID, e.Type, part.ID, msg.Offset)
			}
		})
	}
}

func Consumer(ctx context.Context) error {
	m := newMetrics()
	k := infra.Client()
	go m.sample(ctx, k)
	var active atomic.Pointer[infra.DB]
	var ready atomic.Bool
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{}))
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		db := active.Load()
		if db == nil || !ready.Load() {
			fail(w, 503, fmt.Errorf("consumer подключается"))
			return
		}
		if err := infra.CheckTopic(r.Context(), k); err != nil {
			fail(w, 503, err)
			return
		}
		z, err := db.Zone(r.Context(), "ZONE-A")
		if err != nil {
			fail(w, 503, err)
			return
		}
		if z == nil {
			fail(w, 503, fmt.Errorf("таблица зон не готова"))
			return
		}
		jsonReply(w, 200, map[string]string{"status": "ok"})
	})
	go func() {
		for ctx.Err() == nil {
			err := func() error {
				db, err := infra.OpenDB()
				if err != nil {
					return err
				}
				defer db.Session.Close()
				db.WriteError = m.writeErrors.Inc
				codec, err := infra.LoadSchemas(ctx, false)
				if err != nil {
					return err
				}
				if err := infra.CheckTopic(ctx, k); err != nil {
					return err
				}
				active.Store(db)
				defer active.Store(nil)
				return consume(ctx, db, codec, k, m, &ready)
			}()
			if ctx.Err() == nil {
				log.Printf("переподключение: %v", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
	}()
	return serve(ctx, ":9100", mux)
}
