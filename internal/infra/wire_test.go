package infra

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	goavro "github.com/linkedin/goavro/v2"
	"warehouse/internal/stock"
)

func codecs(t *testing.T) *Codec {
	t.Helper()
	c := &Codec{map[uint32]entry{}, map[schemaKey]entry{}}
	for i, s := range schemas {
		raw, err := os.ReadFile("../../schemas/" + s.file)
		if err != nil {
			t.Fatal(err)
		}
		av, err := goavro.NewCodec(string(raw))
		if err != nil {
			t.Fatal(err)
		}
		e := entry{s.key, av, uint32(41 + i)}
		c.byID[e.id], c.byVersion[s.key] = e, e
	}
	return c
}

func TestMixedVersions(t *testing.T) {
	c := codecs(t)
	supplier := "SUP-001"
	qty := int32(8)
	e := stock.Event{ID: stock.NewID(), Time: "2026-04-01T12:00:00Z", Type: stock.Received, Key: stock.Key{Product: "P", Zone: "A"}, Quantity: &qty}
	for v := 1; v <= 2; v++ {
		if v == 2 {
			e.Supplier = &supplier
		}
		raw, err := c.Encode(e, v)
		if err != nil {
			t.Fatal(err)
		}
		if raw[0] != 0 || binary.BigEndian.Uint32(raw[1:5]) != uint32(40+v) {
			t.Fatal("неверный заголовок Registry")
		}
		decoded, version, _, err := c.Decode(raw)
		if err != nil || version != v || decoded.Product != "P" || *decoded.Quantity != qty {
			t.Fatal(decoded, version, err)
		}
		if v == 1 && decoded.Supplier != nil || v == 2 && (decoded.Supplier == nil || *decoded.Supplier != supplier) {
			t.Fatal("поставщик", decoded.Supplier)
		}
	}
	if _, err := c.Encode(e, 1); err == nil {
		t.Fatal("V1 приняла supplier_id")
	}
}

func TestOperationRoundTrip(t *testing.T) {
	c := codecs(t)
	e := stock.Event{Type: stock.Created, ID: stock.NewID(), Time: "2026-01-01T12:00:00Z", OrderID: "O", Items: []stock.Item{{Key: stock.Key{Product: "P", Zone: "A"}, Quantity: 4}}}
	b, err := c.Encode(e, 1)
	if err != nil {
		t.Fatal(err)
	}
	got, _, _, err := c.Decode(b)
	if err != nil || got.Items[0] != e.Items[0] || got.OrderID != e.OrderID {
		t.Fatal(got, err)
	}
	for _, bad := range [][]byte{nil, {0, 0, 0, 0, 99}, b[:5], append(b, 255)} {
		if _, _, _, err := c.Decode(bad); err == nil {
			t.Fatal("повреждённая запись прошла")
		}
	}
}

func TestRegistryCompatibilityEndpoint(t *testing.T) {
	var calls []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.URL.Path == "/compatibility/subjects/ProductReceived/versions/1" {
			_ = json.NewEncoder(w).Encode(map[string]bool{"is_compatible": false})
			return
		}
		if r.URL.Path == "/subjects/ProductReceived" {
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 17, "version": 1, "schema": body["schema"]})
			return
		}
		_, _ = w.Write([]byte("{}"))
	}))
	defer s.Close()
	t.Setenv("SCHEMA_REGISTRY_URL", s.URL)
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir("../.."); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(wd) })
	if _, err := LoadSchemas(context.Background(), true); err == nil {
		t.Fatal("зарегистрирована несовместимая схема")
	}
	if len(calls) != 5 || calls[4] != "POST /compatibility/subjects/ProductReceived/versions/1" {
		t.Fatal(calls)
	}
}
