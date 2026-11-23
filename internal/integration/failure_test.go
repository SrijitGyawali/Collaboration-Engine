package integration

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SrijitGyawali/Collaboration-Engine/internal/store"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/store/memstore"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/store/storetest"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/syncsvc"
)

// wirecutter forwards TCP connections until cut, which drops them all at
// once without a WebSocket close: what clients see when a gateway's machine
// dies, unlike the polite goodbye of a shutdown.
type wirecutter struct {
	lis    net.Listener
	target string

	mu    sync.Mutex
	conns []net.Conn
	cut   bool
}

// through returns a WebSocket URL that reaches url by way of the wirecutter.
func through(t *testing.T, url string) (*wirecutter, string) {
	t.Helper()
	addr := strings.TrimSuffix(strings.TrimPrefix(url, "ws://"), "/ws")
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	w := &wirecutter{lis: lis, target: addr}
	go w.accept()
	t.Cleanup(w.sever)
	return w, "ws://" + lis.Addr().String() + "/ws"
}

func (w *wirecutter) accept() {
	for {
		in, err := w.lis.Accept()
		if err != nil {
			return
		}
		out, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", w.target)
		if err != nil {
			_ = in.Close()
			continue
		}
		w.mu.Lock()
		if w.cut {
			w.mu.Unlock()
			_, _ = in.Close(), out.Close()
			return
		}
		w.conns = append(w.conns, in, out)
		w.mu.Unlock()
		go func() { _, _ = io.Copy(out, in) }()
		go func() { _, _ = io.Copy(in, out) }()
	}
}

func (w *wirecutter) sever() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.cut = true
	_ = w.lis.Close()
	for _, c := range w.conns {
		_ = c.Close()
	}
}

// A gateway dies without a word while two of its editors are typing as fast
// as they can. They move to the other gateway and nobody loses a letter.
func TestGatewayKilledMidEdit(t *testing.T) {
	s := startCluster(t, memstore.New(), 2, redisBrokers(t))
	wire, url := through(t, s.urls[1])
	alice := newClient(t, s.urls[0], "doc", "alice")
	bob := newClient(t, url, "doc", "bob")
	carol := newClient(t, url, "doc", "carol")

	done := make(chan struct{})
	go func() {
		defer close(done)
		editAll([]*client{alice, bob, carol}, 150)
	}()
	time.Sleep(40 * time.Millisecond)
	wire.sever()
	<-done
	if bob.pending() == 0 && carol.pending() == 0 {
		t.Fatal("nothing was unacknowledged at the kill; the test exercised nothing")
	}

	bob.moveTo(s.urls[0])
	carol.moveTo(s.urls[0])
	converged(t, s, "doc", alice, bob, carol)
}

// crashAfterCommit is a store whose next append commits and then reports an
// error: the sync service dying after the transaction and before anyone was
// told. With staysOff it then stays unusable until revived.
type crashAfterCommit struct {
	syncsvc.Store
	armed    atomic.Bool
	staysOff bool
	off      atomic.Bool
}

var errCrash = errors.New("crashed after commit")

func (c *crashAfterCommit) AppendOperations(ctx context.Context, docID string, ops []store.NewOperation) ([]store.Ack, error) {
	if c.off.Load() {
		return nil, errCrash
	}
	acks, err := c.Store.AppendOperations(ctx, docID, ops)
	if err == nil && c.armed.CompareAndSwap(true, false) {
		c.off.Store(c.staysOff)
		return nil, errCrash
	}
	return acks, err
}

func (c *crashAfterCommit) OperationsSince(ctx context.Context, docID string, afterSeq int64, limit int) ([]store.Operation, error) {
	if c.off.Load() {
		return nil, errCrash
	}
	return c.Store.OperationsSince(ctx, docID, afterSeq, limit)
}

// The worst moment to crash: the edit is stored but never acknowledged. The
// client sends it again, and the restarted service answers with the original
// sequence numbers instead of storing it twice.
func crashBeforeAck(t *testing.T, real syncsvc.Store) {
	st := &crashAfterCommit{Store: real, staysOff: true}
	s := startSystem(t, st)
	alice := newClient(t, s.url, "doc", "alice")
	bob := newClient(t, s.url, "doc", "bob")

	st.armed.Store(true)
	alice.edit(0, 0, "once")
	if !alice.closedByServer(10 * time.Second) {
		t.Fatal("alice was not told to retry")
	}
	if alice.pending() != 4 {
		t.Fatalf("%d edits kept for the retry, want 4", alice.pending())
	}
	s.stopSync()
	st.off.Store(false)
	s.startSync()

	alice.reconnect()
	converged(t, s, "doc", alice)
	bob.reconnect() // the crash swallowed the broadcast too
	converged(t, s, "doc", alice, bob)

	if got := bob.text(); got != "once" {
		t.Errorf("text = %q, want it stored exactly once", got)
	}
	if n := alice.duplicates(); n != 4 {
		t.Errorf("%d of the resent edits were acknowledged as duplicates, want 4", n)
	}
	ops, err := real.OperationsSince(t.Context(), "doc", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) != 4 || ops[3].Seq != 4 {
		t.Errorf("%d operations stored, want 4 numbered 1 to 4", len(ops))
	}
}

// A crash the gateway's gRPC client retries past is invisible to the author:
// the retry is acknowledged as already stored. But nothing announces an op
// twice, so the other editor misses it and has to notice by itself.
func TestRetriedCrashIsRecoveredByTheOtherEditor(t *testing.T) {
	st := &crashAfterCommit{Store: memstore.New()}
	s := startCluster(t, st, 2, memoryBrokers())
	alice := newClient(t, s.urls[0], "doc", "alice")
	bob := newClient(t, s.urls[1], "doc", "bob")

	st.armed.Store(true)
	alice.edit(0, 0, "quiet ")
	eventually(t, "the retry to be acknowledged", alice.settled)
	if alice.duplicates() != 6 || alice.connections() != 1 {
		t.Fatalf("%d duplicates over %d connections; want a retry alice never saw", alice.duplicates(), alice.connections())
	}

	alice.edit(6, 0, "loud")
	eventually(t, "bob to notice the hole", func() error {
		if !bob.gap() {
			return errNoGap
		}
		return nil
	})
	bob.resync()
	converged(t, s, "doc", alice, bob)
	if got := bob.text(); got != "quiet loud" {
		t.Errorf("bob sees %q", got)
	}
}

func TestCrashBeforeAckKeepsTheOriginalAck(t *testing.T) {
	crashBeforeAck(t, memstore.New())
}

func TestCrashBeforeAckKeepsTheOriginalAckOnPostgres(t *testing.T) {
	url := storetest.URL(t)
	storetest.Reset(t, url)
	st, err := store.Open(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	crashBeforeAck(t, st)

	// Exactly one outbox event per edit, so Kafka will not see it twice
	// either.
	events, err := st.UnpublishedEvents(t.Context(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 4 {
		t.Errorf("%d outbox events, want 4", len(events))
	}
}
