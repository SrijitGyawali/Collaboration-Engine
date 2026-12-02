package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/redpanda"

	"github.com/SrijitGyawali/Collaboration-Engine/internal/crdt"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/store"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/store/storetest"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/wire"
)

func openStore(t *testing.T) *store.Store {
	t.Helper()
	url := storetest.URL(t)
	storetest.Reset(t, url)
	st, err := store.Open(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return st
}

// typeInto stores n characters typed by replica at the end of doc, and
// returns their events.
func typeInto(t *testing.T, st *store.Store, doc, replica string, n int, src *crdt.Document) []OpEvent {
	t.Helper()
	if _, err := st.EnsureDocument(t.Context(), doc); err != nil {
		t.Fatal(err)
	}
	ops, err := src.InsertText(src.Len(), fmt.Sprintf("%0*d", n, 0))
	if err != nil {
		t.Fatal(err)
	}
	news := make([]store.NewOperation, len(ops))
	for i, op := range ops {
		payload, _ := json.Marshal(wire.FromCRDT(op))
		news[i] = store.NewOperation{OpID: op.ID.String(), Payload: payload}
	}
	acks, err := st.AppendOperations(t.Context(), doc, news)
	if err != nil {
		t.Fatal(err)
	}
	evs := make([]OpEvent, len(acks))
	for i, a := range acks {
		evs[i] = OpEvent{DocID: doc, Seq: a.Seq, OpID: a.OpID}
	}
	return evs
}

func latest(t *testing.T, st *store.Store, doc string) (int64, string) {
	t.Helper()
	snap, err := st.LatestSnapshot(t.Context(), doc)
	if errors.Is(err, store.ErrNotFound) {
		return 0, ""
	}
	if err != nil {
		t.Fatal(err)
	}
	d, err := crdt.Restore("x", snap.State)
	if err != nil {
		t.Fatal(err)
	}
	return snap.Seq, d.Text()
}

func TestSnapshotterSnapshotsEveryN(t *testing.T) {
	st := openStore(t)
	s := NewSnapshotter(st, quietLog(), 100)
	src := crdt.NewDocument("a")

	if err := s.Handle(t.Context(), typeInto(t, st, "doc", "a", 99, src)); err != nil {
		t.Fatal(err)
	}
	if seq, _ := latest(t, st, "doc"); seq != 0 {
		t.Fatalf("snapshot at %d after 99 ops, want none yet", seq)
	}
	if err := s.Handle(t.Context(), typeInto(t, st, "doc", "a", 150, src)); err != nil {
		t.Fatal(err)
	}
	seq, text := latest(t, st, "doc")
	if seq != 249 || text != src.Text() {
		t.Fatalf("snapshot at %d with %d characters, want 249 and the whole text", seq, len(text))
	}

	// The next one builds on this one, and still matches.
	if err := s.Handle(t.Context(), typeInto(t, st, "doc", "a", 120, src)); err != nil {
		t.Fatal(err)
	}
	if seq, text := latest(t, st, "doc"); seq != 369 || text != src.Text() {
		t.Errorf("second snapshot at %d, text matches: %v", seq, text == src.Text())
	}
}

// Kafka delivers at least once, and possibly late: repeats and stale events
// change nothing, and a fresh worker (after a restart) carries on from the
// snapshots already saved.
func TestSnapshotterIgnoresRepeatsAndResumes(t *testing.T) {
	st := openStore(t)
	src := crdt.NewDocument("a")
	evs := typeInto(t, st, "doc", "a", 150, src)
	s := NewSnapshotter(st, quietLog(), 100)
	for range 3 {
		if err := s.Handle(t.Context(), evs); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Handle(t.Context(), evs[:10]); err != nil { // late
		t.Fatal(err)
	}

	restarted := NewSnapshotter(st, quietLog(), 100)
	if err := restarted.Handle(t.Context(), evs); err != nil {
		t.Fatal(err)
	}
	more := typeInto(t, st, "doc", "a", 100, src)
	if err := restarted.Handle(t.Context(), more); err != nil {
		t.Fatal(err)
	}
	if seq, text := latest(t, st, "doc"); seq != 250 || text != src.Text() {
		t.Errorf("snapshot at %d, text matches: %v", seq, text == src.Text())
	}
}

// Through Kafka: the relay publishes, a worker in a consumer group snapshots;
// a second worker joining the same group later redoes nothing.
func TestSnapshotWorkerThroughKafka(t *testing.T) {
	st := openStore(t)
	ctx := t.Context()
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
	if err := p.EnsureTopic(ctx, store.TopicDocEvents, 3); err != nil {
		t.Fatal(err)
	}

	docs := map[string]*crdt.Document{"one": crdt.NewDocument("a"), "two": crdt.NewDocument("b")}
	for name, src := range docs {
		typeInto(t, st, name, src.Replica(), 230, src)
	}
	runUntilEmpty(t, st, p, func() bool {
		left, err := st.UnpublishedEvents(ctx, 1)
		return err == nil && len(left) == 0
	})

	snaps := NewSnapshotter(st, quietLog(), 100)
	work := func() (stop func()) {
		c, err := NewConsumer(ctx, []string{broker}, "snapshot-worker", store.TopicDocEvents, snaps, quietLog())
		if err != nil {
			t.Fatal(err)
		}
		wctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			c.Run(wctx)
		}()
		return func() {
			cancel()
			<-done
			c.Close()
		}
	}
	stop := work()
	deadline := time.Now().Add(30 * time.Second)
	for name, src := range docs {
		for {
			seq, text := latest(t, st, name)
			if seq == 230 && text == src.Text() {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: snapshot at %d", name, seq)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	stop()

	// Restarted with new events only past the committed offsets.
	typeInto(t, st, "one", "a", 100, docs["one"])
	runUntilEmpty(t, st, p, func() bool {
		left, err := st.UnpublishedEvents(ctx, 1)
		return err == nil && len(left) == 0
	})
	snaps = NewSnapshotter(st, quietLog(), 100)
	stop = work()
	defer stop()
	for {
		if seq, text := latest(t, st, "one"); seq == 330 && text == docs["one"].Text() {
			break
		}
		if time.Now().After(deadline.Add(30 * time.Second)) {
			t.Fatal("the restarted worker did not snapshot the new events")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
