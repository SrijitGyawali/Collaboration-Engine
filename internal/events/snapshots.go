package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/SrijitGyawali/Collaboration-Engine/internal/crdt"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/store"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/wire"
)

// SnapshotStore is what the snapshot worker needs; *store.Store implements it.
type SnapshotStore interface {
	LatestSnapshot(ctx context.Context, docID string) (store.Snapshot, error)
	OperationsSince(ctx context.Context, docID string, afterSeq int64, limit int) ([]store.Operation, error)
	SaveSnapshot(ctx context.Context, docID string, seq int64, state []byte) error
}

// OpEvent is one committed operation, as the relay publishes it.
type OpEvent struct {
	DocID string          `json:"doc_id"`
	Seq   int64           `json:"seq"`
	OpID  string          `json:"op_id"`
	Op    json.RawMessage `json:"op"`
}

// Snapshotter takes a new snapshot of a document each time it has grown
// Every operations past its last one.
//
// Events only say that a document grew and how far: the snapshot itself is
// built from PostgreSQL (the latest snapshot, then the operations after it),
// which has every operation in order. So events may come late, twice, or out
// of order: an event at or below the last snapshot changes nothing, and the
// state at a given seq is always the same bytes, saved once.
type Snapshotter struct {
	st    SnapshotStore
	log   *slog.Logger
	every int64
	// last is the seq of each document's newest snapshot, once known.
	last map[string]int64
}

// NewSnapshotter returns a snapshotter; every <= 0 means 100.
func NewSnapshotter(st SnapshotStore, log *slog.Logger, every int64) *Snapshotter {
	if every <= 0 {
		every = 100
	}
	return &Snapshotter{st: st, log: log, every: every, last: make(map[string]int64)}
}

// Handle processes a batch of events. On error nothing in the batch may be
// considered done; handling it again is safe.
func (s *Snapshotter) Handle(ctx context.Context, events []OpEvent) error {
	newest := make(map[string]int64)
	for _, e := range events {
		newest[e.DocID] = max(newest[e.DocID], e.Seq)
	}
	for doc, seq := range newest {
		last, err := s.lastSnapshot(ctx, doc)
		if err != nil {
			return err
		}
		if seq-last < s.every {
			continue
		}
		if err := s.snapshot(ctx, doc, last, seq); err != nil {
			return err
		}
	}
	return nil
}

func (s *Snapshotter) lastSnapshot(ctx context.Context, doc string) (int64, error) {
	if seq, ok := s.last[doc]; ok {
		return seq, nil
	}
	snap, err := s.st.LatestSnapshot(ctx, doc)
	if errors.Is(err, store.ErrNotFound) {
		s.last[doc] = 0
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	s.last[doc] = snap.Seq
	return snap.Seq, nil
}

// snapshot saves the document's state at seq, starting from the snapshot at
// from (0: none).
func (s *Snapshotter) snapshot(ctx context.Context, doc string, from, seq int64) error {
	d := crdt.NewDocument("snapshotter")
	if from > 0 {
		snap, err := s.st.LatestSnapshot(ctx, doc)
		if err != nil {
			return err
		}
		if d, err = crdt.Restore("snapshotter", snap.State); err != nil {
			return fmt.Errorf("events: snapshot %d of %q: %w", snap.Seq, doc, err)
		}
		from = snap.Seq
	}
	for from < seq {
		page, err := s.st.OperationsSince(ctx, doc, from, store.MaxPage)
		if err != nil {
			return err
		}
		if len(page) == 0 {
			return fmt.Errorf("events: %q has no operations after %d, but an event said %d", doc, from, seq)
		}
		for _, stored := range page {
			if stored.Seq > seq {
				break
			}
			if err := apply(d, stored); err != nil {
				// The sync service validated it before storing it; say so
				// loudly but keep the document usable.
				s.log.Error("snapshot: skipping unreadable stored op", "doc", doc, "seq", stored.Seq, "err", err)
			}
			from = stored.Seq
		}
		if page[len(page)-1].Seq > seq {
			break
		}
	}
	state, err := d.Snapshot()
	if err != nil {
		return err
	}
	if err := s.st.SaveSnapshot(ctx, doc, seq, state); err != nil {
		return err
	}
	s.last[doc] = seq
	s.log.Debug("snapshot saved", "doc", doc, "seq", seq, "bytes", len(state))
	return nil
}

func apply(d *crdt.Document, stored store.Operation) error {
	var w wire.Op
	if err := json.Unmarshal(stored.Payload, &w); err != nil {
		return err
	}
	op, err := w.ToCRDT()
	if err != nil {
		return err
	}
	_, err = d.Apply(op)
	return err
}
