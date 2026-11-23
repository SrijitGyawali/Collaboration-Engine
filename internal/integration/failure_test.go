package integration

import (
	"context"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SrijitGyawali/Collaboration-Engine/internal/store/memstore"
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
