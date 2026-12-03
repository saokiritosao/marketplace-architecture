// Package demo выполняет проверки из контейнера WMS, имеющего доступ к Kafka и Cassandra.
package demo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gocql/gocql"
	kafka "github.com/segmentio/kafka-go"
	"warehouse/internal/infra"
	"warehouse/internal/stock"
)

var httpClient = &http.Client{Timeout: 15 * time.Second}

type check struct {
	ctx        context.Context
	db         *infra.DB
	kafka      *kafka.Client
	sku, order string
}
type receipt struct {
	ID        string `json:"event_id"`
	Partition int    `json:"partition"`
	Offset    int64  `json:"offset"`
}

func Run(ctx context.Context, phase, run string) error {
	db, err := infra.OpenDB()
	if err != nil {
		return err
	}
	defer db.Session.Close()
	c := check{ctx, db, infra.Client(), "SKU-" + run, "ORDER-" + run}
	switch phase {
	case "1":
		return c.cycle()
	case "2":
		return c.duplicate()
	case "3":
		return c.tables()
	case "4":
		return c.stale()
	case "5":
		return c.dlq()
	case "6-before":
		return c.clusterBefore()
	case "6-down":
		return c.clusterDown()
	case "7-before":
		return c.metricsBefore()
	case "7-queue":
		for i := 0; i < 12; i++ {
			if _, err := c.send(c.event(stock.Received, 1), 1, false); err != nil {
				return err
			}
		}
		return nil
	case "7-alert":
		return c.alert()
	case "7-after":
		if err := wait(ctx, "lag = 0", func() (bool, error) { p, e := infra.Offsets(ctx, c.kafka); return p.End == p.Committed, e }); err != nil {
			return err
		}
		if err := wait(ctx, "Prometheus показывает lag = 0", func() (bool, error) { v, e := c.prom(`consumer_lag{job="lag"}`); return v == 0, e }); err != nil {
			return err
		}
		return c.balance("ZONE-A", 62, 1)
	case "8":
		return c.evolution()
	default:
		return fmt.Errorf("неизвестная проверка %q", phase)
	}
}

func request(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	r, err := http.NewRequestWithContext(ctx, method, path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	if r.URL.Host == "grafana:3000" {
		r.SetBasicAuth("admin", "warehouse")
	}
	resp, err := httpClient.Do(r)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("%s: %s %s", path, resp.Status, data)
	}
	return data, nil
}

func wait(ctx context.Context, label string, probe func() (bool, error)) error {
	until := time.Now().Add(120 * time.Second)
	var last error
	for time.Now().Before(until) {
		ok, err := probe()
		if err == nil && ok {
			return nil
		}
		last = err
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(400 * time.Millisecond):
		}
	}
	return fmt.Errorf("не дождались %s (последняя ошибка %v)", label, last)
}

func (c *check) event(kind string, n int32) stock.Event {
	return stock.Event{Type: kind, Key: stock.Key{Product: c.sku, Zone: "ZONE-A"}, Quantity: &n}
}

func (c *check) send(e stock.Event, version int, committed bool) (receipt, error) {
	var r receipt
	b, err := json.Marshal(e)
	if err != nil {
		return r, err
	}
	b, err = request(c.ctx, "POST", fmt.Sprintf("http://wms:8080/events?version=%d", version), b)
	if err != nil {
		return r, err
	}
	if err = json.Unmarshal(b, &r); err != nil {
		return r, err
	}
	fmt.Printf("%s %s partition=%d offset=%d\n", e.Type, r.ID, r.Partition, r.Offset)
	if committed {
		err = wait(c.ctx, "commit "+strconv.FormatInt(r.Offset+1, 10), func() (bool, error) {
			pos, err := infra.Offsets(c.ctx, c.kafka)
			return pos.Committed > r.Offset, err
		})
	}
	return r, err
}

func (c *check) post(e stock.Event) error { _, err := c.send(e, 1, true); return err }

func (c *check) balance(zone string, available, reserved int64) error {
	cell, err := c.db.Cell(c.ctx, stock.Key{Product: c.sku, Zone: zone})
	if err != nil {
		return err
	}
	if cell == nil || cell.Available != available || cell.Reserved != reserved {
		return fmt.Errorf("%s %s: ожидалось %d/%d, получено %+v", c.sku, zone, available, reserved, cell)
	}
	var a, r int64
	err = c.db.Session.Query("SELECT available_quantity,reserved_quantity FROM inventory_by_zone WHERE zone_id=? AND product_id=?", zone, c.sku).WithContext(c.ctx).Scan(&a, &r)
	if err != nil {
		return err
	}
	if a != available || r != reserved {
		return fmt.Errorf("расхождение inventory_by_zone: %d/%d", a, r)
	}
	fmt.Printf("%s %s: available=%d reserved=%d\n", c.sku, zone, a, r)
	return nil
}

func (c *check) total(a, r int64) error {
	t, err := c.db.Total(c.ctx, c.sku)
	if err != nil {
		return err
	}
	if t == nil || t.Available != a || t.Reserved != r {
		return fmt.Errorf("сумма по SKU: ожидалось %d/%d, получено %+v", a, r, t)
	}
	return nil
}

func (c *check) cycle() error {
	move := c.event(stock.Moved, 20)
	move.To = "ZONE-B"
	create := stock.Event{Type: stock.Created, OrderID: c.order, Items: []stock.Item{{Key: stock.Key{Product: c.sku, Zone: "ZONE-A"}, Quantity: 15}}}
	steps := []struct {
		e    stock.Event
		a, r int64
	}{
		{c.event(stock.Received, 100), 100, 0}, {c.event(stock.Reserved, 30), 70, 30},
		{move, 50, 30}, {c.event(stock.Shipped, 10), 40, 30}, {create, 25, 45},
		{stock.Event{Type: stock.Completed, OrderID: c.order}, 25, 30},
	}
	for _, s := range steps {
		if err := c.post(s.e); err != nil {
			return err
		}
		if err := c.balance("ZONE-A", s.a, s.r); err != nil {
			return err
		}
		switch s.e.Type {
		case stock.Received:
			if err := c.total(100, 0); err != nil {
				return err
			}
		case stock.Moved:
			if err := c.balance("ZONE-B", 20, 0); err != nil {
				return err
			}
		case stock.Created, stock.Completed:
			o, err := c.db.Order(c.ctx, c.order)
			if err != nil {
				return err
			}
			if o == nil || o.Status != strings.TrimPrefix(s.e.Type, "ORDER_") {
				return fmt.Errorf("заказ: %+v", o)
			}
		}
	}
	return c.total(45, 30)
}

func (c *check) duplicate() error {
	e := c.event(stock.Received, 50)
	e.ID, e.Time = stock.NewID(), time.Now().UTC().Format(time.RFC3339Nano)
	first, err := c.send(e, 1, true)
	if err != nil {
		return err
	}
	if err := c.balance("ZONE-A", 50, 0); err != nil {
		return err
	}
	if err := c.post(e); err != nil {
		return err
	}
	marker, err := c.db.Done(c.ctx, e.ID)
	if err != nil {
		return err
	}
	if marker == nil || *marker != first.Offset {
		return errors.New("изменился исходный offset")
	}
	if err := c.total(50, 0); err != nil {
		return err
	}
	return c.balance("ZONE-A", 50, 0)
}

func (c *check) tables() error {
	if err := c.post(c.event(stock.Received, 100)); err != nil {
		return err
	}
	if err := c.balance("ZONE-A", 100, 0); err != nil {
		return err
	}
	return c.total(100, 0)
}

func (c *check) stale() error {
	for _, s := range []struct {
		kind, minute string
		qty          int32
	}{{stock.Received, "00", 100}, {stock.Shipped, "05", 20}, {stock.Received, "02", 50}} {
		e := c.event(s.kind, s.qty)
		e.Time = "2026-04-01T12:" + s.minute + ":00Z"
		r, err := c.send(e, 1, true)
		if err != nil {
			return err
		}
		if s.minute == "02" {
			var result string
			if err := c.db.Session.Query("SELECT result FROM processed_events WHERE event_id=?", r.ID).Scan(&result); err != nil {
				return err
			}
			if result != "stale" {
				return fmt.Errorf("результат: %s", result)
			}
		}
	}
	if err := c.total(80, 0); err != nil {
		return err
	}
	return c.balance("ZONE-A", 80, 0)
}

func (c *check) dlq() error {
	_, high, err := infra.Bounds(c.ctx, infra.DLQ)
	if err != nil {
		return err
	}
	reader := kafka.NewReader(kafka.ReaderConfig{Brokers: []string{infra.Broker()}, Topic: infra.DLQ, Partition: 0, MaxBytes: 2 << 20})
	defer reader.Close()
	if err := reader.SetOffset(high); err != nil {
		return err
	}
	bad, err := c.send(c.event(stock.Shipped, -5), 1, true)
	if err != nil {
		return err
	}
	broken := []byte("broken-avro-" + c.sku)
	if _, err := infra.Publish(c.ctx, c.kafka, infra.Topic, []byte("main"), broken); err != nil {
		return err
	}
	until, cancel := context.WithTimeout(c.ctx, 90*time.Second)
	defer cancel()
	business, wire := false, false
	for !business || !wire {
		msg, err := reader.ReadMessage(until)
		if err != nil {
			return err
		}
		var doc struct {
			Raw      []byte       `json:"raw_value_base64"`
			Original *stock.Event `json:"original_event"`
			Code     string       `json:"error_code"`
			Reason   string       `json:"error_reason"`
			Failed   string       `json:"failed_at"`
			Meta     receipt      `json:"kafka_metadata"`
		}
		if err := json.Unmarshal(msg.Value, &doc); err != nil {
			return err
		}
		if doc.Original != nil && doc.Original.ID == bad.ID {
			if doc.Code != "VALIDATION_ERROR" || !strings.Contains(doc.Reason, "-5") || doc.Original.Quantity == nil || *doc.Original.Quantity != -5 || doc.Meta.Offset != bad.Offset || doc.Meta.Partition != bad.Partition || doc.Failed == "" {
				return fmt.Errorf("неверное сообщение DLQ: %s", msg.Value)
			}
			business = true
			fmt.Println(string(msg.Value))
		}
		if bytes.Equal(doc.Raw, broken) && doc.Code == "DECODE_ERROR" {
			wire = true
		}
	}
	if err := c.post(c.event(stock.Received, 7)); err != nil {
		return err
	}
	return c.balance("ZONE-A", 7, 0)
}

func (c *check) clusterBefore() error {
	if err := c.post(c.event(stock.Received, 200)); err != nil {
		return err
	}
	return c.balance("ZONE-A", 200, 0)
}

func (c *check) clusterDown() error {
	if err := c.post(c.event(stock.Shipped, 50)); err != nil {
		return err
	}
	if err := c.balance("ZONE-A", 150, 0); err != nil {
		return err
	}
	for _, cl := range []gocql.Consistency{gocql.One, gocql.Quorum, gocql.All} {
		var n int64
		err := c.db.Session.Query("SELECT total_available FROM inventory_by_product WHERE product_id=?", c.sku).Consistency(cl).WithContext(c.ctx).Scan(&n)
		fmt.Printf("CL=%s available=%d err=%v\n", cl, n, err)
		if cl == gocql.All {
			var unavailable *gocql.RequestErrUnavailable
			var timeout *gocql.RequestErrReadTimeout
			if !errors.As(err, &unavailable) && !errors.As(err, &timeout) {
				return fmt.Errorf("ожидался отказ ALL, получено %v", err)
			}
		} else if err != nil || n != 150 {
			return fmt.Errorf("CL=%s: ожидалось 150, получено %d (%v)", cl, n, err)
		}
	}
	return nil
}

func (c *check) counter() (float64, error) {
	b, err := request(c.ctx, "GET", "http://consumer:9100/metrics", nil)
	if err != nil {
		return 0, err
	}
	text := string(b)
	for _, name := range []string{"consumer_lag{", "event_processing_duration_seconds_bucket", "cassandra_write_errors_total"} {
		if !strings.Contains(text, name) {
			return 0, fmt.Errorf("нет метрики %s", name)
		}
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, `events_processed_total{event_type="PRODUCT_RECEIVED"} `) {
			return strconv.ParseFloat(strings.Fields(line)[1], 64)
		}
	}
	return 0, errors.New("нет счётчика приёмок")
}

func (c *check) metricsBefore() error {
	if _, err := request(c.ctx, "GET", "http://consumer:9100/health", nil); err != nil {
		return err
	}
	var before float64
	if err := wait(c.ctx, "первый замер lag", func() (bool, error) { n, err := c.counter(); before = n; return err == nil, err }); err != nil {
		return err
	}
	for i := 0; i < 6; i++ {
		if err := c.post(c.event(stock.Received, 10)); err != nil {
			return err
		}
	}
	n := int32(50)
	for _, e := range []stock.Event{c.event(stock.Reserved, 3), c.event(stock.Released, 2), c.event(stock.Shipped, 1), {Type: stock.Counted, Key: stock.Key{Product: c.sku, Zone: "ZONE-A"}, Count: &n}} {
		if err := c.post(e); err != nil {
			return err
		}
	}
	if err := c.balance("ZONE-A", 50, 1); err != nil {
		return err
	}
	after, err := c.counter()
	if err != nil {
		return err
	}
	if after < before+6 {
		return fmt.Errorf("счётчик: было %v, стало %v", before, after)
	}
	raw, err := request(c.ctx, "GET", "http://grafana:3000/api/dashboards/uid/smart-warehouse", nil)
	if err != nil {
		return err
	}
	var d struct {
		Dashboard struct{ Panels []json.RawMessage }
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return err
	}
	if len(d.Dashboard.Panels) < 3 {
		return errors.New("не хватает панелей Grafana")
	}
	return nil
}

func (c *check) prom(q string) (float64, error) {
	raw, err := request(c.ctx, "GET", "http://prometheus:9090/api/v1/query?query="+url.QueryEscape(q), nil)
	if err != nil {
		return 0, err
	}
	var d struct {
		Data struct {
			Result []struct{ Value []json.RawMessage }
		}
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return 0, err
	}
	if len(d.Data.Result) == 0 {
		return math.NaN(), nil
	}
	v := d.Data.Result[0].Value
	if len(v) != 2 {
		return 0, errors.New("неожиданный ответ Prometheus")
	}
	var s string
	if err := json.Unmarshal(v[1], &s); err != nil {
		return 0, err
	}
	return strconv.ParseFloat(s, 64)
}

func (c *check) alert() error {
	if err := wait(c.ctx, "lag >= 12", func() (bool, error) { v, e := c.prom(`consumer_lag{job="lag"}`); return v >= 12, e }); err != nil {
		return err
	}
	return wait(c.ctx, "WarehouseConsumerLag = firing", func() (bool, error) {
		v, e := c.prom(`ALERTS{alertname="WarehouseConsumerLag",alertstate="firing"}`)
		return v == 1, e
	})
}

func (c *check) evolution() error {
	supplier := "SUP-001"
	for v := 1; v <= 2; v++ {
		e := c.event(stock.Received, int32(4+v))
		if v == 2 {
			e.Supplier = &supplier
		}
		r, err := c.send(e, v, true)
		if err != nil {
			return err
		}
		var got *string
		var version int
		if err := c.db.Session.Query("SELECT supplier_id,schema_version FROM processed_events WHERE event_id=?", r.ID).Scan(&got, &version); err != nil {
			return err
		}
		if v != version || (v == 1 && got != nil) || (v == 2 && (got == nil || *got != supplier)) {
			return fmt.Errorf("ошибка V%d для %s", v, r.ID)
		}
		value := "null"
		if got != nil {
			value = *got
		}
		fmt.Printf("%s V%d supplier_id=%s\n", r.ID, v, value)
	}
	b, err := request(c.ctx, "GET", "http://schema-registry:8081/subjects/ProductReceived/versions", nil)
	if err != nil {
		return err
	}
	var versions []int
	if err := json.Unmarshal(b, &versions); err != nil {
		return err
	}
	if len(versions) < 2 || versions[0] != 1 || versions[1] != 2 {
		return fmt.Errorf("версии Registry: %s", b)
	}
	fmt.Println("ProductReceived:", versions)
	return c.balance("ZONE-A", 11, 0)
}
