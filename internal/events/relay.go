package events

import (
	"context"
	"log/slog"
	"time"

	"github.com/SrijitGyawali/Collaboration-Engine/internal/store"
)

// Outbox is where the relay reads events; *store.Store implements it.
type Outbox interface {
	UnpublishedEvents(ctx context.Context, limit int) ([]store.OutboxEvent, error)
	MarkPublished(ctx context.Context, ids []int64) error
}

// Publisher is where the relay sends events; *Producer implements it.
type Publisher interface {
	Publish(ctx context.Context, events []store.OutboxEvent) error
}

// RelayOptions tunes a Relay. The zero value means the defaults.
type RelayOptions struct {
	// Batch is the most events moved at once. 0 means 500.
	Batch int
	// Poll is how long to wait when the outbox is empty. 0 means 200 ms.
	Poll time.Duration
	// MaxBackoff is the longest wait after repeated failures. 0 means 10 s.
	MaxBackoff time.Duration
}

// Relay moves events from the outbox to Kafka, oldest first. A row is marked
// only after Kafka has accepted it, so a crash in between publishes it again:
// delivery is at least once, and consumers drop repeats by op ID.
//
// Run one relay at a time. A second would not lose anything, but would
// publish everything twice.
type Relay struct {
	outbox Outbox
	pub    Publisher
	log    *slog.Logger
	opts   RelayOptions
}

// NewRelay returns a relay; call Run to start it.
func NewRelay(outbox Outbox, pub Publisher, log *slog.Logger, opts RelayOptions) *Relay {
	if opts.Batch <= 0 {
		opts.Batch = 500
	}
	if opts.Poll <= 0 {
		opts.Poll = 200 * time.Millisecond
	}
	if opts.MaxBackoff <= 0 {
		opts.MaxBackoff = 10 * time.Second
	}
	return &Relay{outbox: outbox, pub: pub, log: log, opts: opts}
}

// Run moves events until ctx ends. Failures of Kafka or the database are
// logged and retried with backoff; nothing is skipped, since a later event of
// a document must not overtake an earlier one.
func (r *Relay) Run(ctx context.Context) {
	backoff := r.opts.Poll
	for {
		n, err := r.step(ctx)
		wait := r.opts.Poll
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			r.log.Warn("relay: will retry", "err", err, "in", backoff)
			wait = backoff
			backoff = min(2*backoff, r.opts.MaxBackoff)
		case n == r.opts.Batch:
			backoff = r.opts.Poll
			continue // a full batch: there is probably more
		default:
			backoff = r.opts.Poll
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return
		}
	}
}

// step moves one batch and reports its size.
func (r *Relay) step(ctx context.Context) (int, error) {
	events, err := r.outbox.UnpublishedEvents(ctx, r.opts.Batch)
	if err != nil || len(events) == 0 {
		return 0, err
	}
	// If any record fails, the whole batch is sent again: repeats are
	// harmless, gaps are not.
	if err := r.pub.Publish(ctx, events); err != nil {
		return 0, err
	}
	ids := make([]int64, len(events))
	for i, e := range events {
		ids[i] = e.ID
	}
	// Kafka has them now; finish the bookkeeping even during a shutdown,
	// rather than publish the batch again at the next start.
	mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := r.outbox.MarkPublished(mctx, ids); err != nil {
		return 0, err
	}
	r.log.Debug("relay: published", "events", len(events))
	return len(events), nil
}
