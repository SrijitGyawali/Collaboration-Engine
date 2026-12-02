package events

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

// Handler processes a batch of events. It must be safe to call again with
// the same events: after a crash, Kafka delivers them again.
type Handler interface {
	Handle(ctx context.Context, events []OpEvent) error
}

// Consumer reads a topic as a member of a consumer group and passes each
// fetched batch to a handler. Offsets are committed only after the handler
// succeeded, so nothing is skipped: at least once, never less.
type Consumer struct {
	client *kgo.Client
	h      Handler
	log    *slog.Logger
}

// NewConsumer joins group on topic, starting from the oldest event when the
// group has no offset yet.
func NewConsumer(ctx context.Context, brokers []string, group, topic string, h Handler, log *slog.Logger) (*Consumer, error) {
	client, err := kgo.NewClient(
		kgo.SeedBrokers(brokers...),
		kgo.ConsumerGroup(group),
		kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.DisableAutoCommit(),
		// Offsets of a revoked partition are committed before it moves,
		// so the next owner does not redo what was finished here.
		kgo.BlockRebalanceOnPoll(),
	)
	if err != nil {
		return nil, fmt.Errorf("events: %w", err)
	}
	if err := client.Ping(ctx); err != nil {
		client.Close()
		return nil, fmt.Errorf("events: ping %v: %w", brokers, err)
	}
	return &Consumer{client: client, h: h, log: log}, nil
}

// Run consumes until ctx ends. A batch the handler fails is retried with
// backoff before anything newer is read, since a document's events must not
// be skipped.
func (c *Consumer) Run(ctx context.Context) {
	// Leaving the group (Close) waits for a rebalance this consumer may be
	// holding back; never leave it blocked.
	defer c.client.AllowRebalance()
	for {
		fetches := c.client.PollFetches(ctx)
		if ctx.Err() != nil {
			return
		}
		fetches.EachError(func(topic string, p int32, err error) {
			c.log.Warn("consumer: fetch failed", "topic", topic, "partition", p, "err", err)
		})
		var batch []OpEvent
		fetches.EachRecord(func(r *kgo.Record) {
			var e OpEvent
			if err := json.Unmarshal(r.Value, &e); err != nil || e.DocID == "" || e.Seq <= 0 {
				c.log.Error("consumer: skipping a malformed event", "offset", r.Offset, "err", err)
				return
			}
			batch = append(batch, e)
		})
		if !c.handle(ctx, batch) {
			return
		}
		// The batch is done; committing is best effort, a failure only
		// means some events are handled again after a restart.
		if err := c.client.CommitUncommittedOffsets(ctx); err != nil && ctx.Err() == nil {
			c.log.Warn("consumer: commit failed", "err", err)
		}
		c.client.AllowRebalance()
	}
}

// handle retries the batch until it succeeds, or reports false when ctx ends.
func (c *Consumer) handle(ctx context.Context, batch []OpEvent) bool {
	if len(batch) == 0 {
		return true
	}
	backoff := 100 * time.Millisecond
	for {
		err := c.h.Handle(ctx, batch)
		if err == nil {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		c.log.Warn("consumer: will retry", "err", err, "in", backoff)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return false
		}
		backoff = min(2*backoff, 10*time.Second)
	}
}

// Close leaves the group, committing what was handled.
func (c *Consumer) Close() {
	c.client.Close()
}
