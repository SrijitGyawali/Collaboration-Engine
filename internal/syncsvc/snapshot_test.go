package syncsvc

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/SrijitGyawali/Collaboration-Engine/internal/crdt"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/store"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/store/memstore"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/wire"
)

// snapStore is memstore with one settable snapshot per document, recording
// where each history read started.
type snapStore struct {
	*memstore.Store
	mu     sync.Mutex
	snaps  map[string]store.Snapshot
	err    error
	starts []int64
}

func newSnapStore() *snapStore {
	return &snapStore{Store: memstore.New(), snaps: map[string]store.Snapshot{}}
}

func (s *snapStore) LatestSnapshot(_ context.Context, docID string) (store.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return store.Snapshot{}, s.err
	}
	snap, ok := s.snaps[docID]
	if !ok {
		return store.Snapshot{}, store.ErrNotFound
	}
	return snap, nil
}

func (s *snapStore) OperationsSince(ctx context.Context, docID string, afterSeq int64, limit int) ([]store.Operation, error) {
	s.mu.Lock()
	s.starts = append(s.starts, afterSeq)
	s.mu.Unlock()
	return s.Store.OperationsSince(ctx, docID, afterSeq, limit)
}

// snapshotAt builds the snapshot a worker would save after the first seq ops.
func (s *snapStore) snapshotAt(t *testing.T, doc string, seq int64) {
	t.Helper()
	ops, err := s.Store.OperationsSince(t.Context(), doc, 0, int(seq))
	if err != nil {
		t.Fatal(err)
	}
	d := crdt.NewDocument("worker")
	for _, stored := range ops {
		var w wire.Op
		if err := json.Unmarshal(stored.Payload, &w); err != nil {
			t.Fatal(err)
		}
		op, err := w.ToCRDT()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.Apply(op); err != nil {
			t.Fatal(err)
		}
	}
	state, err := d.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.snaps[doc] = store.Snapshot{DocID: doc, Seq: seq, State: state}
	s.starts = nil
	s.mu.Unlock()
}

// load writes text, snapshots the first n ops, then has a fresh service (as
// after a restart) load the document.
func load(t *testing.T, st *snapStore, n int64) string {
	t.Helper()
	first := newService(t, st, Options{})
	if _, err := first.Apply(t.Context(), "doc", typed("alice", "hello world")); err != nil {
		t.Fatal(err)
	}
	first.Close()
	st.snapshotAt(t, "doc", n)

	text, err := newService(t, st, Options{}).Text(t.Context(), "doc")
	if err != nil {
		t.Fatal(err)
	}
	return text
}

func TestLoadStartsFromTheNewestSnapshot(t *testing.T) {
	st := newSnapStore()
	if text := load(t, st, 5); text != "hello world" {
		t.Errorf("text = %q", text)
	}
	if len(st.starts) == 0 || st.starts[0] != 5 {
		t.Errorf("history read from %v, want from seq 5 only", st.starts)
	}
}

// A snapshot only saves time: if it cannot be used, the document still
// loads, from its whole history.
func TestLoadFallsBackToTheWholeHistory(t *testing.T) {
	cases := map[string]func(*snapStore){
		"unreadable": func(s *snapStore) { s.err = errors.New("database hiccup") },
		"corrupt": func(s *snapStore) {
			snap := s.snaps["doc"]
			snap.State = []byte(`{"v":1,"elements":[{"id":{"c":0,"r":""},"value":"x"}]}`)
			s.snaps["doc"] = snap
		},
	}
	for name, spoil := range cases {
		t.Run(name, func(t *testing.T) {
			st := newSnapStore()
			first := newService(t, st, Options{})
			if _, err := first.Apply(t.Context(), "doc", typed("alice", "hello")); err != nil {
				t.Fatal(err)
			}
			first.Close()
			st.snapshotAt(t, "doc", 3)
			spoil(st)

			text, err := newService(t, st, Options{}).Text(t.Context(), "doc")
			if err != nil || text != "hello" {
				t.Fatalf("text %q, err %v", text, err)
			}
			if st.starts[0] != 0 {
				t.Errorf("history read from %v, want from the start", st.starts)
			}
		})
	}
}

// Edits after a load from a snapshot are stored and acknowledged as usual,
// and a resent op from before the snapshot is still a duplicate.
func TestEditingAfterLoadingFromASnapshot(t *testing.T) {
	st := newSnapStore()
	load(t, st, 11)
	svc := newService(t, st, Options{})
	ops := typed("alice", "hello world")
	acks, err := svc.Apply(t.Context(), "doc", ops[:1])
	if err != nil || !acks[0].Duplicate || acks[0].Seq != 1 {
		t.Fatalf("resent op: %+v, %v", acks, err)
	}
	text, _ := svc.Text(t.Context(), "doc")
	more := typed("bob", "!")
	more[0].ID.Counter = 99 // newer than everything in the document
	if _, err := svc.Apply(t.Context(), "doc", more); err != nil {
		t.Fatal(err)
	}
	if got, _ := svc.Text(t.Context(), "doc"); got != "!"+text {
		t.Errorf("text = %q", got)
	}
}
