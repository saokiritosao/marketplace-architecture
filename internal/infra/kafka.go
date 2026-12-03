package infra

import (
	"context"
	"errors"
	"fmt"
	"time"

	kafka "github.com/segmentio/kafka-go"
)

const Topic = "warehouse-events"
const DLQ = "warehouse-events-dlq"
const Group = "warehouse-state-consumer"

func Broker() string { return env("KAFKA_BOOTSTRAP_SERVERS", "kafka:29092") }

func Client() *kafka.Client {
	return &kafka.Client{Addr: kafka.TCP(Broker()), Timeout: 8 * time.Second}
}

func InitializeTopics(ctx context.Context, c *kafka.Client) error {
	topics := []kafka.TopicConfig{
		{Topic: Topic, NumPartitions: 1, ReplicationFactor: 1, ConfigEntries: []kafka.ConfigEntry{{ConfigName: "max.message.bytes", ConfigValue: "131072"}}},
		{Topic: DLQ, NumPartitions: 1, ReplicationFactor: 1},
	}
	r, err := c.CreateTopics(ctx, &kafka.CreateTopicsRequest{Topics: topics})
	if err != nil {
		return err
	}
	for name, err := range r.Errors {
		if err != nil && !errors.Is(err, kafka.TopicAlreadyExists) {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return CheckTopic(ctx, c)
}

func CheckTopic(ctx context.Context, c *kafka.Client) error {
	r, err := c.Metadata(ctx, &kafka.MetadataRequest{Topics: []string{Topic}})
	if err != nil {
		return err
	}
	for _, topic := range r.Topics {
		if topic.Name != Topic {
			continue
		}
		if topic.Error != nil {
			return topic.Error
		}
		if len(topic.Partitions) != 1 || topic.Partitions[0].ID != 0 {
			return fmt.Errorf("ожидалась одна партиция склада")
		}
		return topic.Partitions[0].Error
	}
	return fmt.Errorf("топик %s не найден", Topic)
}

func Publish(ctx context.Context, c *kafka.Client, topic string, key, value []byte) (int64, error) {
	r, err := c.Produce(ctx, &kafka.ProduceRequest{
		Topic: topic, Partition: 0, RequiredAcks: kafka.RequireAll,
		Records: kafka.NewRecordReader(kafka.Record{Time: time.Now(), Key: kafka.NewBytes(key), Value: kafka.NewBytes(value)}),
	})
	if err != nil {
		return 0, err
	}
	if r.Error != nil {
		return 0, r.Error
	}
	if err := r.RecordErrors[0]; err != nil {
		return 0, err
	}
	return r.BaseOffset, nil
}

type Position struct{ Committed, End int64 }

func Bounds(ctx context.Context, topic string) (int64, int64, error) {
	d := &kafka.Dialer{Timeout: 5 * time.Second}
	conn, err := d.DialLeader(ctx, "tcp", Broker(), topic, 0)
	if err != nil {
		return 0, 0, err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return 0, 0, err
	}
	return conn.ReadOffsets()
}

func Offsets(ctx context.Context, c *kafka.Client) (Position, error) {
	var pos Position
	low, high, err := Bounds(ctx, Topic)
	if err != nil {
		return pos, err
	}
	pos.Committed, pos.End = low, high
	commits, err := c.OffsetFetch(ctx, &kafka.OffsetFetchRequest{GroupID: Group, Topics: map[string][]int{Topic: {0}}})
	if err != nil {
		return pos, err
	}
	if commits.Error != nil {
		return pos, commits.Error
	}
	for _, r := range commits.Topics[Topic] {
		if r.Error != nil {
			return pos, r.Error
		}
		if r.Partition == 0 && r.CommittedOffset >= 0 {
			pos.Committed = r.CommittedOffset
		}
	}
	return pos, nil
}
