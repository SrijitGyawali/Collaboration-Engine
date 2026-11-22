package integration

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SrijitGyawali/Collaboration-Engine/internal/pubsub"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/store/memstore"
)

// lossyBroker drops edits while losing is set, as Redis does when a
// subscriber's connection breaks. Publish still succeeds: the publisher
// cannot tell.
type lossyBroker struct {
	broker
	losing  *atomic.Bool
	dropped *atomic.Int32
}

func (b lossyBroker) Publish(ctx context.Context, m pubsub.Message) error {
	if len(m.Ops) > 0 && b.losing.Load() {
		b.dropped.Add(1)
		return nil
	}
	return b.broker.Publish(ctx, m)
}

func lossy(next brokers) (b brokers, losing *atomic.Bool, dropped *atomic.Int32) {
	losing, dropped = new(atomic.Bool), new(atomic.Int32)
	return func(t *testing.T) broker {
		return lossyBroker{broker: next(t), losing: losing, dropped: dropped}
	}, losing, dropped
}

// A lost edit leaves a hole in the other editor's sequence numbers as soon
// as the next edit arrives; asking for it fills the hole on the same
// connection.
func TestLostMessageIsRecoveredWithoutReconnecting(t *testing.T) {
	b, losing, dropped := lossy(memoryBrokers())
	s := startCluster(t, memstore.New(), 2, b)
	alice := newClient(t, s.urls[0], "doc", "alice")
	bob := newClient(t, s.urls[1], "doc", "bob")
	alice.edit(0, 0, "one ")
	converged(t, s, "doc", alice, bob)

	losing.Store(true)
	alice.edit(4, 0, "two ") // bob never hears of this
	eventually(t, "the edit to be stored", func() error { return alice.settled() })
	losing.Store(false)
	alice.edit(8, 0, "three")

	eventually(t, "bob to notice the hole", func() error {
		if !bob.gap() {
			return errNoGap
		}
		return nil
	})
	if dropped.Load() == 0 {
		t.Fatal("nothing was dropped; the test exercised nothing")
	}
	if bob.text() == "one two three" {
		t.Fatal("bob has the lost edit already")
	}

	bob.resync()
	converged(t, s, "doc", alice, bob)
	if bob.gap() || bob.connections() != 1 {
		t.Errorf("gap %v after %d connections; want it filled on the first", bob.gap(), bob.connections())
	}
}

// Losing the very last message leaves no hole to notice; the periodic check
// finds it.
func TestLostLastMessageIsRecovered(t *testing.T) {
	b, losing, _ := lossy(memoryBrokers())
	s := startCluster(t, memstore.New(), 2, b)
	alice := newClient(t, s.urls[0], "doc", "alice")
	bob := newClient(t, s.urls[1], "doc", "bob")

	losing.Store(true)
	alice.edit(0, 0, "unheard")
	eventually(t, "the edit to be stored", func() error { return alice.settled() })
	time.Sleep(50 * time.Millisecond)
	if bob.gap() || bob.text() != "" {
		t.Fatal("bob heard something; the test exercised nothing")
	}

	bob.resync()
	converged(t, s, "doc", alice, bob)
}

// The same under load: messages are lost in bursts while everyone types, on
// real Redis; afterwards one check each brings everyone together.
func TestLossyPubSubUnderLoadConverges(t *testing.T) {
	b, losing, dropped := lossy(redisBrokers(t))
	s := startCluster(t, memstore.New(), 2, b)
	var clients []*client
	for i, name := range []string{"alice", "bob", "carol", "dave"} {
		clients = append(clients, newClient(t, s.urls[i%2], "lossy", name))
	}

	stop := make(chan struct{})
	flapping := make(chan struct{})
	go func() {
		defer close(flapping)
		for {
			select {
			case <-stop:
				return
			case <-time.After(3 * time.Millisecond):
				losing.Store(!losing.Load())
			}
		}
	}()
	editAll(clients, 60)
	close(stop)
	<-flapping
	eventually(t, "every edit to be stored", func() error {
		for _, c := range clients {
			if err := c.settled(); err != nil {
				return err
			}
		}
		return nil
	})
	if dropped.Load() == 0 {
		t.Fatal("nothing was dropped; the test exercised nothing")
	}

	for _, c := range clients {
		c.resync()
	}
	converged(t, s, "lossy", clients...)
	for _, c := range clients {
		if c.connections() != 1 {
			t.Errorf("%s reconnected", c.replica)
		}
	}
}
