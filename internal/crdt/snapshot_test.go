package crdt

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"testing"
)

// randomOps makes n random edits across three replicas, each seeing the
// others' ops, and returns every op in the order they were made.
func randomOps(t *testing.T, seed uint64, n int) []Op {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, 1))
	docs := []*Document{NewDocument("a"), NewDocument("b"), NewDocument("c")}
	var all []Op
	for range n {
		d := docs[rng.IntN(len(docs))]
		ids := visibleIDs(d)
		var (
			op  Op
			err error
		)
		if len(ids) > 0 && rng.IntN(3) == 0 {
			op, err = d.Delete(ids[rng.IntN(len(ids))])
		} else {
			after := Root
			if len(ids) > 0 && rng.IntN(len(ids)+1) > 0 {
				after = ids[rng.IntN(len(ids))]
			}
			op, err = d.InsertAfter(after, rune('a'+rng.IntN(26)))
		}
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, op)
		for _, other := range docs {
			if other != d {
				applyAll(t, other, []Op{op})
			}
		}
	}
	return all
}

func restore(t *testing.T, d *Document, replica string) *Document {
	t.Helper()
	data, err := d.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	r, err := Restore(replica, data)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	checkInvariants(t, r)
	return r
}

// A document restored from a snapshot at any point behaves exactly like the
// original from then on: the same text after the same later ops, in any
// order, with repeats recognised as duplicates.
func TestSnapshotRestoresEquivalentDocument(t *testing.T) {
	for seed := range uint64(100) {
		ops := randomOps(t, seed, 80)
		rng := rand.New(rand.NewPCG(seed, 2))
		cut := rng.IntN(len(ops) + 1)

		original := NewDocument("server")
		applyAll(t, original, ops[:cut])
		copied := restore(t, original, "server")
		if copied.Text() != original.Text() || copied.Len() != original.Len() {
			t.Fatalf("seed %d: restored %q, original %q", seed, copied.Text(), original.Text())
		}

		// The rest arrives shuffled, with the start repeated.
		rest := append([]Op(nil), ops[cut:]...)
		rng.Shuffle(len(rest), func(i, j int) { rest[i], rest[j] = rest[j], rest[i] })
		rest = append(rest, ops[:cut/2]...)
		for _, op := range rest {
			want, err1 := original.Apply(op)
			got, err2 := copied.Apply(op)
			if want != got || (err1 == nil) != (err2 == nil) {
				t.Fatalf("seed %d: %v: original %v %v, restored %v %v", seed, op.ID, want, err1, got, err2)
			}
		}
		assertConverged(t, original, copied)
	}
}

// Ops waiting for a missing character survive the snapshot and are released
// when it arrives.
func TestSnapshotKeepsPendingOps(t *testing.T) {
	src := NewDocument("a")
	ops := typeOps(t, src, Root, "hey")
	d := NewDocument("server")
	applyAll(t, d, []Op{ops[2], ops[1]}) // both wait for "h"

	r := restore(t, d, "server")
	if r.PendingCount() != 2 || r.Text() != "" {
		t.Fatalf("pending %d, text %q", r.PendingCount(), r.Text())
	}
	applyAll(t, r, ops[:1])
	if r.Text() != "hey" || r.PendingCount() != 0 {
		t.Errorf("after the missing op: %q, %d pending", r.Text(), r.PendingCount())
	}
}

// A replica restored from a snapshot never reissues an ID in it.
func TestRestoredClockStartsPastTheSnapshot(t *testing.T) {
	a := NewDocument("a")
	typeOps(t, a, Root, "abc")
	r := restore(t, a, "a")
	op, err := r.InsertAfter(Root, 'x')
	if err != nil {
		t.Fatal(err)
	}
	if op.ID.Counter <= 3 {
		t.Errorf("new op %v reuses a counter from the snapshot", op.ID)
	}
}

func TestSnapshotIsDeterministic(t *testing.T) {
	ops := randomOps(t, 7, 60)
	a, b := NewDocument("x"), NewDocument("y")
	applyAll(t, a, ops)
	applyAll(t, b, ops)
	sa, _ := a.Snapshot()
	sb, _ := b.Snapshot()
	if !bytes.Equal(sa, sb) {
		t.Error("the same state gave different snapshots")
	}
}

func TestRestoreRefusesBadSnapshots(t *testing.T) {
	bad := map[string]string{
		"not JSON":              `{`,
		"wrong version":         `{"v":2,"elements":[]}`,
		"two characters":        `{"v":1,"elements":[{"id":{"c":1,"r":"a"},"value":"ab"}]}`,
		"no id":                 `{"v":1,"elements":[{"id":{"c":0,"r":""},"value":"a"}]}`,
		"parent after child":    `{"v":1,"elements":[{"id":{"c":2,"r":"a"},"after":{"c":1,"r":"a"},"value":"b"},{"id":{"c":1,"r":"a"},"value":"a"}]}`,
		"siblings out of order": `{"v":1,"elements":[{"id":{"c":1,"r":"0"},"value":"a"},{"id":{"c":1,"r":"1"},"value":"b"}]}`,
		"duplicate":             `{"v":1,"elements":[{"id":{"c":1,"r":"a"},"value":"a"},{"id":{"c":1,"r":"a"},"value":"a"}]}`,
		"delete of nothing":     `{"v":1,"elements":[],"deletes":[{"id":{"c":2,"r":"a"},"target":{"c":1,"r":"a"}}]}`,
		"unexplained hole":      `{"v":1,"elements":[{"id":{"c":1,"r":"a"},"value":"a","deleted":true}]}`,
		"pending not waiting":   `{"v":1,"elements":[],"pending":[{"kind":"insert","id":{"c":1,"r":"a"},"value":"a"}]}`,
	}
	for name, data := range bad {
		if _, err := Restore("x", []byte(data)); !errors.Is(err, ErrBadSnapshot) {
			t.Errorf("%s: got %v, want ErrBadSnapshot", name, err)
		}
	}
}

func FuzzRestore(f *testing.F) {
	d := NewDocument("a")
	ops := typeOps(f, d, Root, "hi")
	_, _ = d.Delete(ops[0].ID)
	good, _ := d.Snapshot()
	f.Add(good)
	f.Add([]byte(`{"v":1,"elements":[]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		r, err := Restore("x", data)
		if err != nil {
			return
		}
		// Whatever it accepts is a consistent document that snapshots
		// back to an equivalent one.
		checkInvariants(t, r)
		again, err := r.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		r2, err := Restore("x", again)
		if err != nil || r2.Text() != r.Text() {
			t.Fatalf("a restored snapshot does not restore again: %v", err)
		}
	})
}
