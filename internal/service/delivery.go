package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	kafka "github.com/segmentio/kafka-go"
	"warehouse/internal/stock"
)

type decoder interface {
	Decode([]byte) (stock.Event, int, map[string]any, error)
}

type deadLetter struct {
	Original any            `json:"original_event"`
	Raw      []byte         `json:"raw_value_base64"`
	Code     string         `json:"error_code"`
	Reason   string         `json:"error_reason"`
	Failed   time.Time      `json:"failed_at"`
	Metadata map[string]any `json:"kafka_metadata"`
}

func deliver(ctx context.Context, db stock.Store, codec decoder, msg kafka.Message,
	send func([]byte, []byte) error, commit func(int64) error) (stock.Event, string, error) {
	e, v, original, err := codec.Decode(msg.Value)
	code, result := "DECODE_ERROR", ""
	if err == nil {
		code = "VALIDATION_ERROR"
		result, err = stock.Apply(ctx, db, e, v, msg.Partition, msg.Offset)
		if err != nil && !errors.Is(err, stock.ErrInvalid) {
			return e, "", err
		}
	}
	if err != nil {
		doc := deadLetter{original, msg.Value, code, err.Error(), time.Now().UTC(), map[string]any{
			"topic": msg.Topic, "partition": msg.Partition, "offset": msg.Offset, "key_base64": msg.Key,
			"timestamp_ms": msg.Time.UnixMilli(), "headers": msg.Headers,
		}}
		data, err := json.Marshal(doc)
		if err != nil {
			return e, "", err
		}
		key := []byte(fmt.Sprintf("%d:%d", msg.Partition, msg.Offset))
		if err := send(key, data); err != nil {
			return e, "", err
		}
		result = "dlq"
	}
	return e, result, commit(msg.Offset + 1)
}
