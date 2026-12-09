package workforcehandoff

import (
	"context"
	"time"

	"github.com/segmentio/kafka-go"
)

// KafkaSource reads the register's event topic as a consumer group, committing
// only when told, so a message is not lost before its answer is recorded.
type KafkaSource struct{ r *kafka.Reader }

func NewKafkaSource(brokers []string, topic, groupID string) *KafkaSource {
	return &KafkaSource{r: kafka.NewReader(kafka.ReaderConfig{
		Brokers:     brokers,
		Topic:       topic,
		GroupID:     groupID,
		MinBytes:    1,
		MaxBytes:    1 << 20,
		MaxWait:     time.Second,
		StartOffset: kafka.FirstOffset, // a new group must not miss handoffs requested before it started
	})}
}

func (k *KafkaSource) Fetch(ctx context.Context) (Message, error) {
	m, err := k.r.FetchMessage(ctx)
	if err != nil {
		return Message{}, err
	}
	return Message{Value: m.Value, Raw: m}, nil
}

func (k *KafkaSource) Commit(ctx context.Context, m Message) error {
	return k.r.CommitMessages(ctx, m.Raw.(kafka.Message))
}

func (k *KafkaSource) Close() error { return k.r.Close() }
