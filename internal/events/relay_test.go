package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/redpanda"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/SrijitGyawali/Collaboration-Engine/internal/store"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/store/storetest"
)

func TestMain(m *testing.M) {
	code := m.Run()
	storetest.Stop()
	os.Exit(code)
}

func quietLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// fakeOutbox holds n events; failMark makes that many MarkPublished calls
// fail, like a relay crashing right after publishing.
type fakeOutbox struct {
	mu       sync.Mutex
	events   []store.OutboxEvent
	failMark int
	failRead int
}

func newFakeOutbox(n int) *fakeOutbox {
	o := &fakeOutbox{}
	for i := range n {
		o.events = append(o.events, store.OutboxEvent{ID: int64(i + 1)})
	}
	return o
}

func (o *fakeOutbox) UnpublishedEvents(_ context.Context, limit int) ([]store.OutboxEvent, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.failRead > 0 {
		o.failRead--
		return nil, errors.New("database is down")
	}
	return slices.Clone(o.events[:min(limit, len(o.events))]), nil
}

func (o *fakeOutbox) MarkPublished(_ context.Context, ids []int64) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.failMark > 0 {
		o.failMark--
		return errors.New("crashed before marking")
	}
	o.events = slices.DeleteFunc(o.events, func(e store.OutboxEvent) bool { return slices.Contains(ids, e.ID) })
	return nil
}

func (o *fakeOutbox) left() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.events)
}

type fakePublisher struct {
	mu   sync.Mutex
	got  []int64
	fail int
}

func (p *fakePublisher) Publish(_ context.Context, events []store.OutboxEvent) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail > 0 {
		p.fail--
		return errors.New("kafka is down")
	}
	for _, e := range events {
		p.got = append(p.got, e.ID)
	}
	return nil
}

// runUntilEmpty runs a relay until the outbox is empty, then stops it.
func runUntilEmpty(t *testing.T, o Outbox, p Publisher, empty func() bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		NewRelay(o, p, quietLog(), RelayOptions{Batch: 4, Poll: time.Millisecond, MaxBackoff: 5 * time.Millisecond}).Run(ctx)
	}()
	deadline := time.Now().Add(20 * time.Second)
	for !empty() {
		if time.Now().After(deadline) {
			t.Error("the outbox never emptied")
			break
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop when its context ended")
	}
}

func TestRelayMovesEverythingInOrder(t *testing.T) {
	o, p := newFakeOutbox(10), &fakePublisher{}
	runUntilEmpty(t, o, p, func() bool { return o.left() == 0 })
	if want := []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}; !slices.Equal(p.got, want) {
		t.Errorf("published %v", p.got)
	}
}

func TestRelayRetriesUntilKafkaAndTheDatabaseAnswer(t *testing.T) {
	o, p := newFakeOutbox(3), &fakePublisher{fail: 3}
	o.failRead = 2
	runUntilEmpty(t, o, p, func() bool { return o.left() == 0 })
	if !slices.Equal(p.got, []int64{1, 2, 3}) {
		t.Errorf("published %v", p.got)
	}
}

// Crashing between publishing and marking repeats the batch, in order:
// at least once, never less.
func TestRelayRepeatsAnUnmarkedBatch(t *testing.T) {
	o, p := newFakeOutbox(3), &fakePublisher{}
	o.failMark = 1
	runUntilEmpty(t, o, p, func() bool { return o.left() == 0 })
	if !slices.Equal(p.got, []int64{1, 2, 3, 1, 2, 3}) {
		t.Errorf("published %v, want the batch twice", p.got)
	}
}

// The real thing: operations appended to PostgreSQL come out of Redpanda,
// each document's in sequence order on one partition.
func TestRelayFromPostgresToKafka(t *testing.T) {
	url := storetest.URL(t) // skips without Docker
	storetest.Reset(t, url)
	ctx := t.Context()
	st, err := store.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)

	rp, err := redpanda.Run(ctx, "redpandadata/redpanda:v25.3.18")
	testcontainers.CleanupContainer(t, rp)
	if err != nil {
		t.Fatal(err)
	}
	broker, err := rp.KafkaSeedBroker(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewProducer(ctx, []string{broker})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	for range 2 { // the second time it exists already
		if err := p.EnsureTopic(ctx, store.TopicDocEvents, 3); err != nil {
			t.Fatal(err)
		}
	}

	const perDoc = 20
	docs := []string{"one", "two", "three", "four"}
	for _, d := range docs {
		if _, err := st.EnsureDocument(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	for i := range perDoc {
		for _, d := range docs {
			op := store.NewOperation{OpID: fmt.Sprintf("%d@a", i+1), Payload: json.RawMessage(`{}`)}
			if _, err := st.AppendOperations(ctx, d, []store.NewOperation{op}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Events that waited a long time, while Kafka was down, still go out.
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(ctx, `UPDATE outbox SET created_at = now() - interval '7 days'`); err != nil {
		t.Fatal(err)
	}
	runUntilEmpty(t, st, p, func() bool {
		left, err := st.UnpublishedEvents(ctx, 1)
		return err == nil && len(left) == 0
	})

	c, err := kgo.NewClient(kgo.SeedBrokers(broker), kgo.ConsumeTopics(store.TopicDocEvents),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	last := map[string]int64{}
	partition := map[string]int32{}
	for n := 0; n < perDoc*len(docs); {
		fetches := c.PollFetches(rctx)
		if err := rctx.Err(); err != nil {
			t.Fatalf("read %d events: %v", n, err)
		}
		fetches.EachRecord(func(r *kgo.Record) {
			n++
			var e struct {
				DocID string `json:"doc_id"`
				Seq   int64  `json:"seq"`
			}
			if err := json.Unmarshal(r.Value, &e); err != nil {
				t.Errorf("event %s: %v", r.Value, err)
			}
			if string(r.Key) != e.DocID || e.Seq != last[e.DocID]+1 {
				t.Errorf("key %s, doc %s seq %d after %d", r.Key, e.DocID, e.Seq, last[e.DocID])
			}
			if at, ok := partition[e.DocID]; ok && at != r.Partition {
				t.Errorf("%s is on partitions %d and %d", e.DocID, at, r.Partition)
			}
			last[e.DocID], partition[e.DocID] = e.Seq, r.Partition
		})
	}
}

func TestNewProducerFailsFastWithoutKafka(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := NewProducer(ctx, []string{"127.0.0.1:1"}); err == nil {
		t.Error("NewProducer succeeded with nothing listening")
	}
}
