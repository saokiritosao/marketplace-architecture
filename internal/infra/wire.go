package infra

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"time"

	goavro "github.com/linkedin/goavro/v2"
	"warehouse/internal/stock"
)

type schemaKey struct {
	subject string
	version int
}
type schemaSpec struct {
	key  schemaKey
	file string
}

var schemas = []schemaSpec{
	{schemaKey{"ProductReceived", 1}, "received-v1.avsc"},
	{schemaKey{"ProductReceived", 2}, "received-v2.avsc"},
	{schemaKey{"WarehouseOperation", 1}, "operation-v1.avsc"},
}

var httpClient = &http.Client{Timeout: 12 * time.Second}

func registry(ctx context.Context, method, path string, body, result any) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, env("SCHEMA_REGISTRY_URL", "http://schema-registry:8081")+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/vnd.schemaregistry.v1+json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("registry %s: %s %s", path, resp.Status, b)
	}
	if result == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(result)
}

type entry struct {
	key   schemaKey
	codec *goavro.Codec
	id    uint32
}
type Codec struct {
	byID      map[uint32]entry
	byVersion map[schemaKey]entry
}

func LoadSchemas(ctx context.Context, register bool) (*Codec, error) {
	c := &Codec{map[uint32]entry{}, map[schemaKey]entry{}}
	for _, spec := range schemas {
		key := spec.key
		b, err := os.ReadFile("schemas/" + spec.file)
		if err != nil {
			return nil, err
		}
		body := map[string]string{"schema": string(b), "schemaType": "AVRO"}
		path := "/subjects/" + key.subject
		if register {
			err = registry(ctx, "PUT", "/config/"+key.subject, map[string]string{"compatibility": "BACKWARD"}, nil)
			if err != nil {
				return nil, err
			}
			if key.version > 1 {
				var reply struct {
					Compatible bool `json:"is_compatible"`
				}
				err = registry(ctx, "POST", fmt.Sprintf("/compatibility%s/versions/%d", path, key.version-1), body, &reply)
				if err != nil {
					return nil, err
				}
				if !reply.Compatible {
					return nil, fmt.Errorf("%s V%d несовместима с предыдущей версией", key.subject, key.version)
				}
			}
			if err := registry(ctx, "POST", path+"/versions", body, nil); err != nil {
				return nil, err
			}
		}
		// Registry сопоставляет локальную writer schema с реальным ID и версией.
		var meta struct {
			ID      uint32
			Version int
			Schema  string
		}
		if err := registry(ctx, "POST", path, body, &meta); err != nil {
			return nil, err
		}
		if meta.Version != key.version {
			return nil, fmt.Errorf("%s: ожидалась V%d, получена V%d", key.subject, key.version, meta.Version)
		}
		avro, err := goavro.NewCodec(meta.Schema)
		if err != nil {
			return nil, err
		}
		e := entry{key, avro, meta.ID}
		c.byID[e.id], c.byVersion[key] = e, e
	}
	return c, nil
}

func nullableText(s string) any {
	if s == "" {
		return nil
	}
	return goavro.Union("string", s)
}

func nullableInt(n *int32) any {
	if n == nil {
		return nil
	}
	return goavro.Union("int", *n)
}

func (c *Codec) Encode(e stock.Event, version int) ([]byte, error) {
	subject := "WarehouseOperation"
	if e.Type == stock.Received {
		subject = "ProductReceived"
	}
	writer, ok := c.byVersion[schemaKey{subject, version}]
	if !ok {
		return nil, fmt.Errorf("нет %s V%d", subject, version)
	}
	row := map[string]any{"event_id": e.ID, "event_type": e.Type, "timestamp": e.Time}
	if subject == "ProductReceived" {
		if e.Quantity == nil || e.Product == "" || e.Zone == "" {
			return nil, fmt.Errorf("для приёмки нужны product_id, zone_id и quantity")
		}
		if len(e.Items) > 0 || e.To != "" || e.OrderID != "" || e.Count != nil {
			return nil, fmt.Errorf("поля не входят в схему приёмки")
		}
		row["product_id"], row["zone_id"], row["quantity"] = e.Product, e.Zone, *e.Quantity
		if version == 1 && e.Supplier != nil {
			return nil, fmt.Errorf("supplier_id доступен с V2")
		}
		if version == 2 {
			row["supplier_id"] = nil
			if e.Supplier != nil {
				row["supplier_id"] = goavro.Union("string", *e.Supplier)
			}
		}
	} else {
		if e.Supplier != nil {
			return nil, fmt.Errorf("supplier_id относится к приёмке")
		}
		row["product_id"], row["zone_id"] = nullableText(e.Product), nullableText(e.Zone)
		row["order_id"], row["to_zone_id"] = nullableText(e.OrderID), nullableText(e.To)
		row["quantity"], row["counted_quantity"] = nullableInt(e.Quantity), nullableInt(e.Count)
		items := make([]any, 0, len(e.Items))
		for _, i := range e.Items {
			if i.Quantity < math.MinInt32 || i.Quantity > math.MaxInt32 {
				return nil, fmt.Errorf("quantity не помещается в Avro int")
			}
			items = append(items, map[string]any{"product_id": i.Product, "zone_id": i.Zone, "quantity": int32(i.Quantity)})
		}
		row["items"] = items
	}
	frame := make([]byte, 5)
	binary.BigEndian.PutUint32(frame[1:], writer.id)
	return writer.codec.BinaryFromNative(frame, row)
}

func (c *Codec) Decode(raw []byte) (stock.Event, int, map[string]any, error) {
	var e stock.Event
	if len(raw) < 5 || raw[0] != 0 {
		return e, 0, nil, fmt.Errorf("повреждён заголовок Confluent Avro")
	}
	writer, ok := c.byID[binary.BigEndian.Uint32(raw[1:5])]
	if !ok {
		return e, 0, nil, fmt.Errorf("неизвестный schema ID")
	}
	data, rest, err := writer.codec.NativeFromBinary(raw[5:])
	if err != nil {
		return e, 0, nil, err
	}
	if len(rest) != 0 {
		return e, 0, nil, fmt.Errorf("лишние байты после Avro record")
	}
	row := data.(map[string]any)
	// В goavro непустой union представлен объектом с одним полем.
	for k, v := range row {
		if union, ok := v.(map[string]any); ok {
			for _, value := range union {
				row[k] = value
			}
		}
	}
	b, err := json.Marshal(row)
	if err != nil {
		return e, 0, nil, err
	}
	if err := json.Unmarshal(b, &e); err != nil {
		return e, 0, nil, err
	}
	if (writer.key.subject == "ProductReceived") != (e.Type == stock.Received) {
		return e, 0, row, fmt.Errorf("event_type не соответствует схеме")
	}
	if writer.key.subject == "ProductReceived" && writer.key.version == 1 {
		e.Supplier = nil
	}
	return e, writer.key.version, row, nil
}
