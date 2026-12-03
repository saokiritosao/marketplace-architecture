package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	kafka "github.com/segmentio/kafka-go"
	"warehouse/internal/stock"
)

type testCodec struct {
	e   stock.Event
	err error
}

func (d testCodec) Decode([]byte) (stock.Event, int, map[string]any, error) { return d.e, 1, nil, d.err }

type replayStore struct {
	stock.Store
	written bool
	fail    bool
}

func (s *replayStore) Done(context.Context, string) (*int64, error) { return nil, nil }
func (s *replayStore) Pending(context.Context, string) (*stock.Plan, error) {
	return &stock.Plan{Audit: stock.Audit{Result: "applied"}}, nil
}
func (s *replayStore) Project(context.Context, string, *stock.Plan) error {
	if s.fail {
		return errors.New("Cassandra timeout")
	}
	s.written = true
	return nil
}

func TestCommitAfterCassandra(t *testing.T) {
	db := &replayStore{}
	msg := kafka.Message{Offset: 41}
	committed := false
	_, _, err := deliver(context.Background(), db, testCodec{e: stock.Event{ID: stock.NewID()}}, msg, nil, func(n int64) error {
		if !db.written || n != 42 {
			t.Fatal("преждевременный commit", n)
		}
		committed = true
		return nil
	})
	if err != nil || !committed {
		t.Fatal(err)
	}
}

func TestCassandraFailureDoesNotCommit(t *testing.T) {
	db := &replayStore{fail: true}
	_, _, err := deliver(context.Background(), db, testCodec{e: stock.Event{ID: stock.NewID()}}, kafka.Message{}, nil, nil)
	if err == nil || db.written {
		t.Fatal("ожидалась ошибка записи")
	}
}

func TestDLQAckBeforeCommit(t *testing.T) {
	msg := kafka.Message{Topic: "warehouse-events", Partition: 0, Offset: 8, Value: []byte{255, 1}}
	for _, kind := range []string{"DECODE_ERROR", "VALIDATION_ERROR"} {
		dec := testCodec{e: stock.Event{ID: "invalid"}}
		if kind == "DECODE_ERROR" {
			dec.err = errors.New("invalid frame")
		}
		sent := false
		_, result, err := deliver(context.Background(), nil, dec, msg, func(key, raw []byte) error {
			var doc deadLetter
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatal(err)
			}
			if doc.Code != kind || doc.Reason == "" || !bytes.Equal(doc.Raw, msg.Value) || string(key) != "0:8" {
				t.Fatal(doc)
			}
			sent = true
			return nil
		}, func(n int64) error {
			if !sent || n != 9 {
				t.Fatal(n)
			}
			return nil
		})
		if err != nil || result != "dlq" {
			t.Fatal(result, err)
		}
	}
}

func TestDLQFailureDoesNotCommit(t *testing.T) {
	broken := errors.New("DLQ offline")
	_, _, err := deliver(context.Background(), nil, testCodec{err: errors.New("bad avro")}, kafka.Message{},
		func([]byte, []byte) error { return broken }, nil)
	if !errors.Is(err, broken) {
		t.Fatal(err)
	}
}
