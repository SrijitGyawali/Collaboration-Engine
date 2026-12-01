package crdt

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// A snapshot is a document's whole state, so that loading a document does
// not mean replaying its entire history. It holds the characters in reading
// order (tombstones included), which deletes have been applied, and the ops
// still waiting for a character. Restoring copies that list as it is: no
// insert has to search for its place again.
//
// Snapshots do not belong to a replica. One taken by the server can be
// restored into any replica, whose clock then starts past every ID in it.

// ErrBadSnapshot is returned by Restore for data that is not a valid snapshot.
var ErrBadSnapshot = errors.New("crdt: bad snapshot")

// snapshotVersion is written into every snapshot, so the format can change
// without misreading old ones.
const snapshotVersion = 1

type snapshotJSON struct {
	Version  int          `json:"v"`
	Elements []elementRow `json:"elements"`
	Deletes  []deleteRow  `json:"deletes,omitempty"`
	Pending  []opRow      `json:"pending,omitempty"`
}

// elementRow is one character: its ID, the one it was inserted after (empty
// for the document start), the character, and whether it is deleted.
type elementRow struct {
	ID      idRow  `json:"id"`
	After   *idRow `json:"after,omitempty"`
	Value   string `json:"value"`
	Deleted bool   `json:"deleted,omitempty"`
}

type deleteRow struct {
	ID     idRow `json:"id"`
	Target idRow `json:"target"`
}

type opRow struct {
	Kind   string `json:"kind"`
	ID     idRow  `json:"id"`
	After  *idRow `json:"after,omitempty"`
	Target *idRow `json:"target,omitempty"`
	Value  string `json:"value,omitempty"`
}

type idRow struct {
	Counter uint64 `json:"c"`
	Replica string `json:"r"`
}

func toRow(id ID) idRow { return idRow(id) }

func (r idRow) id() ID { return ID(r) }

func optRow(id ID) *idRow {
	if id.IsRoot() {
		return nil
	}
	r := toRow(id)
	return &r
}

func (r *idRow) idOrRoot() ID {
	if r == nil {
		return Root
	}
	return r.id()
}

// Snapshot returns the document's state; Restore turns it back into a
// document.
func (d *Document) Snapshot() ([]byte, error) {
	s := snapshotJSON{Version: snapshotVersion, Elements: make([]elementRow, len(d.order))}
	for i, e := range d.order {
		s.Elements[i] = elementRow{ID: toRow(e.id), After: optRow(e.after), Value: string(e.value), Deleted: e.deleted}
	}
	for id, target := range d.deletes {
		s.Deletes = append(s.Deletes, deleteRow{ID: toRow(id), Target: toRow(target)})
	}
	// Map order is random; sorted, the same state always gives the same bytes.
	slices.SortFunc(s.Deletes, func(a, b deleteRow) int { return a.ID.id().Compare(b.ID.id()) })
	for _, op := range d.waiting {
		s.Pending = append(s.Pending, opRow{
			Kind: op.Kind.String(), ID: toRow(op.ID), After: optRow(op.After),
			Target: optRow(op.Target), Value: valueString(op.Value),
		})
	}
	slices.SortFunc(s.Pending, func(a, b opRow) int { return a.ID.id().Compare(b.ID.id()) })
	return json.Marshal(s)
}

func valueString(r rune) string {
	if r == 0 {
		return ""
	}
	return string(r)
}

// Restore returns a document owned by replica with the state in data, as
// Snapshot produced it. The data is checked, not trusted: a snapshot whose
// characters do not form a valid document is refused.
func Restore(replica string, data []byte, opts ...Option) (*Document, error) {
	var s snapshotJSON
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadSnapshot, err)
	}
	if s.Version != snapshotVersion {
		return nil, fmt.Errorf("%w: version %d, want %d", ErrBadSnapshot, s.Version, snapshotVersion)
	}

	d := NewDocument(replica, opts...)
	d.order = make([]*element, 0, len(s.Elements))
	for i, row := range s.Elements {
		value, err := oneRune(row.Value)
		if err != nil {
			return nil, fmt.Errorf("%w: element %d: %w", ErrBadSnapshot, i, err)
		}
		e := &element{id: row.ID.id(), after: row.After.idOrRoot(), value: value, deleted: row.Deleted}
		// The same checks a live insert gets, plus: in reading order a
		// character always comes after the one it was inserted after.
		op := Op{Kind: OpInsert, ID: e.id, After: e.after, Value: e.value}
		if err := op.Validate(); err != nil {
			return nil, fmt.Errorf("%w: element %d: %w", ErrBadSnapshot, i, err)
		}
		if _, dup := d.elements[e.id]; dup {
			return nil, fmt.Errorf("%w: %v appears twice", ErrBadSnapshot, e.id)
		}
		if !d.has(e.after) {
			return nil, fmt.Errorf("%w: %v comes before its parent %v", ErrBadSnapshot, e.id, e.after)
		}
		d.elements[e.id] = e
		d.order = append(d.order, e)
		if !e.deleted {
			d.visible++
		}
		d.clock.Observe(e.id)
	}

	if !rgaOrdered(d.order) {
		return nil, fmt.Errorf("%w: characters are not in the order inserts produce", ErrBadSnapshot)
	}

	for _, row := range s.Deletes {
		id, target := row.ID.id(), row.Target.id()
		e, ok := d.elements[target]
		if !ok || !e.deleted || id.Counter == 0 || id.Replica == "" {
			return nil, fmt.Errorf("%w: delete %v of %v", ErrBadSnapshot, id, target)
		}
		d.deletes[id] = target
		d.clock.Observe(id)
	}
	// Every tombstone must have been made by a delete the snapshot records,
	// or a repeat of that delete would not be recognised.
	deleted := make(map[ID]bool, len(d.deletes))
	for _, target := range d.deletes {
		deleted[target] = true
	}
	for _, e := range d.order {
		if e.deleted && !deleted[e.id] {
			return nil, fmt.Errorf("%w: %v is deleted by no recorded delete", ErrBadSnapshot, e.id)
		}
	}

	// Ops that were waiting go through Apply again: their character may
	// arrive later, and Apply buffers them exactly as before.
	for _, row := range s.Pending {
		op, err := row.op()
		if err != nil {
			return nil, fmt.Errorf("%w: pending %v: %w", ErrBadSnapshot, row.ID.id(), err)
		}
		status, err := d.Apply(op)
		if err != nil {
			return nil, fmt.Errorf("%w: pending %v: %w", ErrBadSnapshot, op.ID, err)
		}
		if status != Pending {
			return nil, fmt.Errorf("%w: pending %v is not waiting for anything", ErrBadSnapshot, op.ID)
		}
	}
	return d, nil
}

// rgaOrdered reports whether order is the reading order of its own tree:
// every character followed by everything inserted after it, siblings highest
// ID first (see Document). Any other order would make this replica diverge
// from the others as soon as a new character arrives.
func rgaOrdered(order []*element) bool {
	children := make(map[ID][]ID, len(order))
	for _, e := range order {
		children[e.after] = append(children[e.after], e.id)
	}
	for _, c := range children {
		slices.SortFunc(c, func(a, b ID) int { return b.Compare(a) })
	}
	// Walk the tree depth-first with an explicit stack and compare as we go.
	i := 0
	stack := []ID{Root}
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if !id.IsRoot() {
			if i >= len(order) || order[i].id != id {
				return false
			}
			i++
		}
		c := children[id]
		for j := len(c) - 1; j >= 0; j-- {
			stack = append(stack, c[j])
		}
	}
	return i == len(order)
}

func (r opRow) op() (Op, error) {
	op := Op{ID: r.ID.id(), After: r.After.idOrRoot(), Target: r.Target.idOrRoot()}
	switch r.Kind {
	case OpInsert.String():
		op.Kind = OpInsert
		v, err := oneRune(r.Value)
		if err != nil {
			return Op{}, err
		}
		op.Value = v
	case OpDelete.String():
		op.Kind = OpDelete
	default:
		return Op{}, fmt.Errorf("unknown kind %q", r.Kind)
	}
	return op, nil
}

func oneRune(s string) (rune, error) {
	runes := []rune(s)
	if len(runes) != 1 {
		return 0, fmt.Errorf("value %q is not one character", s)
	}
	return runes[0], nil
}
