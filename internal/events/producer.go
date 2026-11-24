package events

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/SrijitGyawali/Collaboration-Engine/internal/store"
)

// Producer publishes outbox events to Kafka.
type Producer struct {
	client *kgo.Client
}

// NewProducer connects to Kafka and checks that it answers. Records are
// acknowledged by all in-sync replicas, and the client's idempotent producer
// keeps its own retries from duplicating or reordering them.
func NewProducer(ctx context.Context, brokers []string) (*Producer, error) {
	client, err := kgo.NewClient(
		kgo.SeedBrokers(brokers...),
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.RecordDeliveryTimeout(10*time.Second),
	)
	if err != nil {
		return nil, fmt.Errorf("events: %w", err)
	}
	if err := client.Ping(ctx); err != nil {
		client.Close()
		return nil, fmt.Errorf("events: ping %v: %w", brokers, err)
	}
	return &Producer{client: client}, nil
}

// EnsureTopic creates topic with the given number of partitions, unless it
// exists already.
func (p *Producer) EnsureTopic(ctx context.Context, topic string, partitions int32) error {
	// -1: the broker's default replication.
	_, err := kadm.NewClient(p.client).CreateTopic(ctx, partitions, -1, nil, topic)
	if err != nil && !errors.Is(err, kerr.TopicAlreadyExists) {
		return fmt.Errorf("events: create topic %s: %w", topic, err)
	}
	return nil
}

// Publish sends events in order and returns once Kafka has accepted all of
// them. After an error some may have been accepted.
func (p *Producer) Publish(ctx context.Context, events []store.OutboxEvent) error {
	records := make([]*kgo.Record, len(events))
	for i, e := range events {
		// No Timestamp: the client counts the delivery timeout from it, so an
		// event that had waited in the outbox would time out before it was sent.
		records[i] = &kgo.Record{Topic: e.Topic, Key: []byte(e.Key), Value: e.Payload}
	}
	if err := p.client.ProduceSync(ctx, records...).FirstErr(); err != nil {
		return fmt.Errorf("events: publish: %w", err)
	}
	return nil
}

// Close closes the connections to Kafka.
func (p *Producer) Close() {
	p.client.Close()
}
