package syncsvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/SrijitGyawali/Collaboration-Engine/internal/crdt"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/pubsub"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/store"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/wire"
)

// actor is the one goroutine that owns a document's CRDT. Every write to the
// document goes through its inbox, one at a time, so the CRDT needs no locks
// and operations are validated and stored in a single order.
type actor struct {
	svc   *Service
	docID string
	inbox chan request
	// users counts callers between acquire and release; guarded by svc.mu.
	users int
	// doc is the CRDT, loaded from storage on first use; nil until then, or
	// after a storage failure (it is then rebuilt from storage).
	doc *crdt.Document
}

type request struct {
	fn    func(*actor) error
	reply chan error
}

func (a *actor) run() {
	defer a.svc.wg.Done()
	idle := time.NewTimer(a.svc.idle)
	defer idle.Stop()

	for {
		select {
		case req := <-a.inbox:
			req.reply <- req.fn(a)
			idle.Reset(a.svc.idle)
		case <-idle.C:
			if a.svc.retire(a) {
				return
			}
			idle.Reset(a.svc.idle)
		case <-a.svc.done:
			return
		}
	}
}

// loaded returns the CRDT, building it from storage if needed: the document
// is created if new, restored from its newest snapshot when the store keeps
// them, and the history after that replayed.
func (a *actor) loaded(ctx context.Context) (*crdt.Document, error) {
	if a.doc != nil {
		return a.doc, nil
	}
	st := a.svc.store
	if _, err := st.EnsureDocument(ctx, a.docID); err != nil {
		return nil, err
	}

	// The server's replica only receives ops; it never makes local edits,
	// so its name is never used in an ID.
	doc, after := a.fromSnapshot(ctx)
	for {
		page, err := st.OperationsSince(ctx, a.docID, after, store.MaxPage)
		if err != nil {
			return nil, err
		}
		for _, stored := range page {
			if err := replay(doc, stored); err != nil {
				// A stored op was valid when stored; if it no longer
				// is, keep going rather than make the document
				// unusable, and say so loudly.
				a.svc.log.Error("skipping unreadable stored op", "doc", a.docID, "seq", stored.Seq, "err", err)
			}
			after = stored.Seq
		}
		if len(page) < store.MaxPage {
			break
		}
	}
	a.svc.log.Debug("document loaded", "doc", a.docID, "seq", after)
	a.doc = doc
	return doc, nil
}

// fromSnapshot returns the document's newest snapshot and its seq, or an
// empty document and 0. A snapshot only saves time: if it is missing,
// unreadable or invalid, the whole history is replayed instead.
func (a *actor) fromSnapshot(ctx context.Context) (*crdt.Document, int64) {
	// The server's replica only receives ops; it never makes local edits,
	// so its name is never used in an ID.
	empty := crdt.NewDocument("server")
	snaps, ok := a.svc.store.(Snapshots)
	if !ok {
		return empty, 0
	}
	snap, err := snaps.LatestSnapshot(ctx, a.docID)
	if errors.Is(err, store.ErrNotFound) {
		return empty, 0
	}
	if err != nil {
		a.svc.log.Warn("could not read the snapshot; replaying everything", "doc", a.docID, "err", err)
		return empty, 0
	}
	doc, err := crdt.Restore("server", snap.State)
	if err != nil {
		a.svc.log.Error("bad snapshot; replaying everything", "doc", a.docID, "seq", snap.Seq, "err", err)
		return empty, 0
	}
	return doc, snap.Seq
}

func replay(doc *crdt.Document, stored store.Operation) error {
	var w wire.Op
	if err := json.Unmarshal(stored.Payload, &w); err != nil {
		return err
	}
	op, err := w.ToCRDT()
	if err != nil {
		return err
	}
	_, err = doc.Apply(op)
	return err
}

// apply validates and applies ops to the CRDT, stores the valid ones in one
// call, and returns their acks.
func (a *actor) apply(ctx context.Context, ops []wire.Op) ([]Ack, error) {
	doc, err := a.loaded(ctx)
	if err != nil {
		return nil, err
	}

	acks := make([]Ack, len(ops))
	toStore := make([]store.NewOperation, 0, len(ops))
	positions := make([]int, 0, len(ops)) // acks[positions[j]] belongs to toStore[j]
	for i, w := range ops {
		acks[i].OpID = fmt.Sprintf("%d@%s", w.ID.Counter, w.ID.Replica)
		op, err := w.ToCRDT()
		if err != nil {
			acks[i].Err = err.Error()
			continue
		}
		// Applied, Duplicate and Pending are all fine: a pending op is
		// valid, its dependency is just not here yet, and it must be
		// stored so other replicas receive it too.
		if _, err := doc.Apply(op); err != nil {
			acks[i].Err = err.Error()
			continue
		}
		payload, err := json.Marshal(w)
		if err != nil {
			acks[i].Err = err.Error()
			continue
		}
		toStore = append(toStore, store.NewOperation{OpID: acks[i].OpID, Payload: payload})
		positions = append(positions, i)
	}

	stored, err := a.svc.store.AppendOperations(ctx, a.docID, toStore)
	if err != nil {
		// The CRDT now holds ops that were not saved. Drop it; the next
		// request rebuilds it from what storage really has.
		a.doc = nil
		return nil, err
	}
	var fresh []freshOp
	for j, st := range stored {
		acks[positions[j]].Seq = st.Seq
		acks[positions[j]].Duplicate = st.Duplicate
		if !st.Duplicate {
			fresh = append(fresh, freshOp{seq: st.Seq, op: ops[positions[j]]})
		}
	}
	a.publish(ctx, fresh)
	return acks, nil
}

type freshOp struct {
	seq int64
	op  wire.Op
}

// publish announces newly stored ops to the gateways, one message per run of
// ops by the same author. It runs on the actor goroutine, so a document's
// messages go out in sequence order.
//
// Fan-out is best effort: the ops are already stored, so a failed publish is
// logged and the edit still succeeds; clients that miss the message catch up
// by sequence number. It does not depend on the caller still waiting either:
// a stored edit is announced even if the request that made it was cancelled.
func (a *actor) publish(ctx context.Context, fresh []freshOp) {
	pub := a.svc.publisher
	if pub == nil || len(fresh) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publishTimeout)
	defer cancel()

	for start := 0; start < len(fresh); {
		author := fresh[start].op.ID.Replica
		msg := pubsub.Message{DocID: a.docID, Author: author}
		end := start
		for ; end < len(fresh) && fresh[end].op.ID.Replica == author; end++ {
			msg.Ops = append(msg.Ops, pubsub.SeqOp{Seq: fresh[end].seq, Op: fresh[end].op})
		}
		if err := pub.Publish(ctx, msg); err != nil {
			a.svc.log.Warn("could not publish committed ops", "doc", a.docID, "ops", len(msg.Ops), "err", err)
		}
		start = end
	}
}
