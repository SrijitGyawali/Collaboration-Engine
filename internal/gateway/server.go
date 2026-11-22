package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/SrijitGyawali/Collaboration-Engine/internal/presence"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/pubsub"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/store"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/syncsvc"
	"github.com/SrijitGyawali/Collaboration-Engine/internal/wire"
)

const (
	maxMessageBytes = 1 << 20 // one paste of a long document fits
	sendQueue       = 256     // messages waiting for one client
	joinTimeout     = 10 * time.Second
	writeTimeout    = 10 * time.Second
	// defaultPingInterval keeps connections alive through proxies, which
	// often drop a WebSocket idle for about a minute, and finds clients
	// that vanished without closing (a laptop going to sleep).
	defaultPingInterval = 30 * time.Second
	pingTimeout         = 10 * time.Second
)

// Backend is what the gateway needs from the sync service: store edits, and
// read history. In-process it is a *syncsvc.Service; after the split it is a
// gRPC client.
type Backend interface {
	Apply(ctx context.Context, docID string, ops []wire.Op) ([]syncsvc.Ack, error)
	OperationsSince(ctx context.Context, docID string, afterSeq int64, limit int) ([]syncsvc.SeqOp, error)
}

// Broker connects the gateways: through it a gateway hears about the
// operations committed to a document, whichever gateway they were sent
// through, and publishes its editors' presence for the others.
// pubsub.Redis and pubsub.Memory implement it. Subscribe must not return
// before delivery has started: the gateway reads history right after, and
// relies on everything newer arriving live.
type Broker interface {
	Subscribe(docID string, fn func(pubsub.Message)) (unsubscribe func(), err error)
	Publish(ctx context.Context, msg pubsub.Message) error
}

// Config configures a Server.
type Config struct {
	Backend Backend
	Log     *slog.Logger
	// Broker, if set, is where the gateway hears about committed edits:
	// it subscribes to each document while anyone here has it open, and
	// forwards what arrives to everyone but the edit's author. Use it when
	// several gateways serve the same documents, with the sync service
	// publishing to the same broker.
	//
	// If nil, the gateway only knows about edits sent through itself and
	// broadcasts those directly. That is right for a single gateway, and
	// wrong for two: each would only see its own clients' edits until they
	// reconnect.
	Broker Broker
	// AllowedOrigins are the hosts (such as "localhost:3000") whose pages
	// may connect. Browsers send an Origin header and the server refuses
	// any other host, so other websites cannot open connections with a
	// visitor's browser. Clients that send no Origin (not browsers) are
	// allowed.
	AllowedOrigins []string
	// PingInterval is how often each connection is pinged; a client that
	// does not answer within 10 seconds (or within the interval, if shorter)
	// is disconnected. 0 means 30 s.
	PingInterval time.Duration
	// Presence stores who has each document open. Gateways serving the
	// same documents must share one (presence.Redis); nil means one in
	// this process, which is right only for a single gateway.
	Presence presence.Store
	// HeartbeatInterval is how often each editor's presence is stored and
	// announced again. An entry not refreshed for three intervals expires,
	// and browsers forget a peer they have not heard from for as long.
	// 0 means 10 s.
	HeartbeatInterval time.Duration
}

// Server accepts WebSocket connections and keeps each document's clients in
// a room. It implements http.Handler.
type Server struct {
	cfg  Config
	hub  *hub
	base context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup

	mu      sync.Mutex
	conns   map[*websocket.Conn]struct{}
	closing bool

	// subs holds one pub/sub subscription per document someone here has
	// open. Only used with a Broker.
	subsMu sync.Mutex
	subs   map[string]*subscription
}

// subscription is a document's pub/sub subscription, shared by the
// document's connections on this gateway.
type subscription struct {
	users int
	// ready is closed once Subscribe has returned; err and stop are set
	// before that.
	ready chan struct{}
	err   error
	stop  func()
}

// NewServer returns a Server.
func NewServer(cfg Config) *Server {
	if cfg.Presence == nil {
		cfg.Presence = presence.NewMemory()
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = defaultHeartbeat
	}
	base, stop := context.WithCancel(context.Background())
	return &Server{
		cfg:   cfg,
		hub:   newHub(),
		base:  base,
		stop:  stop,
		conns: make(map[*websocket.Conn]struct{}),
		subs:  make(map[string]*subscription),
	}
}

// Close disconnects every client ("going away") and waits for their
// connections to finish. http.Server.Shutdown does not do this, because
// WebSocket connections are hijacked from the HTTP server.
//
// Each connection is closed explicitly with "going away" so clients know to
// reconnect. Cancelling the connections' context instead would make the
// WebSocket library drop them without saying why.
func (s *Server) Close() {
	s.mu.Lock()
	s.closing = true
	conns := make([]*websocket.Conn, 0, len(s.conns))
	for conn := range s.conns {
		conns = append(conns, conn)
	}
	s.mu.Unlock()

	for _, conn := range conns {
		go closeWith(conn, websocket.StatusGoingAway, "server shutting down")
	}
	s.wg.Wait()
	s.stop()
}

// track registers a live connection, or reports false if the server is
// closing and the connection must be turned away.
func (s *Server) track(conn *websocket.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return false
	}
	s.conns[conn] = struct{}{}
	s.wg.Add(1)
	return true
}

func (s *Server) untrack(conn *websocket.Conn) {
	s.mu.Lock()
	delete(s.conns, conn)
	s.mu.Unlock()
	s.wg.Done()
}

// ServeHTTP upgrades the request to a WebSocket and serves it until either
// side closes it.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: s.cfg.AllowedOrigins})
	if err != nil {
		s.cfg.Log.Debug("websocket handshake refused", "err", err, "origin", r.Header.Get("Origin"))
		return // Accept has already written the HTTP error
	}
	conn.SetReadLimit(maxMessageBytes)

	if !s.track(conn) {
		closeWith(conn, websocket.StatusGoingAway, "server shutting down")
		return
	}
	defer s.untrack(conn)
	ctx, cancel := context.WithCancel(s.base)
	defer cancel()
	s.serve(ctx, conn)
}

// serve runs one connection: join, catch-up, then edits until it closes.
func (s *Server) serve(ctx context.Context, conn *websocket.Conn) {
	defer func() { _ = conn.CloseNow() }()

	joinCtx, cancel := context.WithTimeout(ctx, joinTimeout)
	msg, err := read(joinCtx, conn)
	cancel()
	if err != nil {
		closeForReadError(conn, err, "expected a join message")
		return
	}
	if msg.Type != typeJoin || !store.ValidDocumentID(msg.Doc) || msg.LastSeq < 0 {
		closeWith(conn, websocket.StatusPolicyViolation, "first message must be join with a valid document name")
		return
	}
	doc := msg.Doc
	you, err := newIdentity(msg.Replica, msg.Name)
	if err != nil {
		closeWith(conn, websocket.StatusPolicyViolation, err.Error())
		return
	}

	ctx, cancelConn := context.WithCancel(ctx)
	defer cancelConn()
	var once sync.Once
	c := newClient(sendQueue, you.Replica, func(reason string) {
		once.Do(func() {
			go closeWith(conn, websocket.StatusTryAgainLater, reason)
			cancelConn()
		})
	})
	go s.write(ctx, conn, c, cancelConn)
	go s.keepAlive(ctx, conn, cancelConn)

	// Join the room, and be subscribed to the document, before reading
	// history, so nothing committed in between is missed. An op may then
	// arrive twice (live and in history); clients ignore what they already
	// have.
	s.hub.join(doc, c)
	defer s.hub.leave(doc, c)
	if s.cfg.Broker != nil {
		if err := s.subscribe(doc); err != nil {
			s.fail(conn, "could not follow the document's edits", err)
			return
		}
		defer s.unsubscribe(doc)
	}

	// A reconnecting client already has everything up to LastSeq.
	last, err := s.catchUp(ctx, c, doc, msg.LastSeq)
	if err != nil {
		s.fail(conn, "could not load the document", err)
		return
	}
	if c.push(ctx, encode(serverMessage{Type: typeJoined, Doc: doc, Seq: last, You: &you})) != nil {
		return
	}
	m, err := s.enter(ctx, doc, c, you)
	defer s.leave(m)
	if err != nil {
		return
	}

	for {
		msg, err := read(ctx, conn)
		if err != nil {
			closeForReadError(conn, err, "")
			return
		}
		if msg.Type == typeCursor {
			// A malformed cursor is dropped, not fatal: presence is
			// decoration, and the edits matter more.
			if msg.Cursor == nil || msg.Cursor.Valid() != nil {
				s.cfg.Log.Debug("gateway: ignoring a malformed cursor", "doc", doc)
				continue
			}
			s.moveCursor(ctx, m, msg.Cursor)
			continue
		}
		if msg.Type == typeCatchUp && msg.LastSeq >= 0 {
			// Pub/sub may lose messages; history never does. A client that
			// saw a hole in the sequence numbers fills it from here.
			if _, err := s.catchUp(ctx, c, doc, msg.LastSeq); err != nil {
				s.fail(conn, "could not load the document", err)
				return
			}
			continue
		}
		if msg.Type != typeOps {
			closeWith(conn, websocket.StatusPolicyViolation, "unexpected message type "+msg.Type)
			return
		}
		// A client may only send edits made by its own replica; anything
		// else would let it forge edits in someone else's name.
		if !ownedBy(msg.Ops, you.Replica) {
			closeWith(conn, websocket.StatusPolicyViolation, "ops must be made by your own replica")
			return
		}
		if err := s.handleOps(ctx, c, doc, msg.Ops); err != nil {
			s.fail(conn, "could not save edits; reconnect and send them again", err)
			return
		}
	}
}

// catchUp sends every stored op after afterSeq, one page per message, and
// returns the last sequence number sent (afterSeq if none).
func (s *Server) catchUp(ctx context.Context, c *client, doc string, afterSeq int64) (int64, error) {
	for {
		page, err := s.cfg.Backend.OperationsSince(ctx, doc, afterSeq, store.MaxPage)
		if err != nil {
			return 0, err
		}
		if len(page) == 0 {
			return afterSeq, nil
		}
		ops := make([]seqOp, len(page))
		for i, op := range page {
			ops[i] = seqOp{Seq: op.Seq, Op: op.Op}
		}
		if err := c.push(ctx, encode(serverMessage{Type: typeRemote, Ops: ops})); err != nil {
			return 0, err
		}
		afterSeq = page[len(page)-1].Seq
		if len(page) < store.MaxPage {
			return afterSeq, nil
		}
	}
}

// subscribe makes sure the gateway is subscribed to doc, and counts one more
// user of the subscription. The first user subscribes; later ones wait until
// that has finished, because until then edits could still be missed.
func (s *Server) subscribe(doc string) error {
	s.subsMu.Lock()
	sub, ok := s.subs[doc]
	if ok {
		sub.users++
		s.subsMu.Unlock()
		<-sub.ready
		return sub.err
	}
	sub = &subscription{users: 1, ready: make(chan struct{})}
	s.subs[doc] = sub
	s.subsMu.Unlock()

	// Subscribing can take a network round trip; other documents' joins
	// must not wait for it, so it runs without the lock.
	stop, err := s.cfg.Broker.Subscribe(doc, func(m pubsub.Message) { s.deliver(doc, m) })

	s.subsMu.Lock()
	sub.stop, sub.err = stop, err
	if err != nil {
		// Everyone waiting gets the error and gives up, so the next join
		// starts afresh.
		delete(s.subs, doc)
	}
	s.subsMu.Unlock()
	close(sub.ready)
	if err != nil {
		return fmt.Errorf("gateway: subscribe to %q: %w", doc, err)
	}
	return nil
}

// unsubscribe counts one user less of doc's subscription, and unsubscribes
// when it was the last. Only called after a successful subscribe.
func (s *Server) unsubscribe(doc string) {
	s.subsMu.Lock()
	sub := s.subs[doc]
	sub.users--
	if sub.users > 0 {
		s.subsMu.Unlock()
		return
	}
	delete(s.subs, doc)
	s.subsMu.Unlock()
	// A join may subscribe again before this runs. That is fine: the broker
	// counts handlers per document too, and only drops the subscription
	// when none is left.
	sub.stop()
}

// deliver forwards what arrived through pub/sub to the document's room here,
// except to its author: edits were acknowledged to their author instead,
// and an editor knows its own presence.
func (s *Server) deliver(doc string, m pubsub.Message) {
	if m.DocID != doc {
		return
	}
	if len(m.Presence) > 0 {
		s.hub.broadcastExceptAuthor(doc, m.Author, m.Presence)
		return
	}
	if len(m.Ops) == 0 {
		return
	}
	ops := make([]seqOp, len(m.Ops))
	for i, op := range m.Ops {
		ops[i] = seqOp{Seq: op.Seq, Op: op.Op}
	}
	s.hub.broadcastExceptAuthor(doc, m.Author, encode(serverMessage{Type: typeRemote, Ops: ops}))
}

// subscribed reports how many documents the gateway is subscribed to.
func (s *Server) subscribed() int {
	s.subsMu.Lock()
	defer s.subsMu.Unlock()
	return len(s.subs)
}

// handleOps stores a client's edits and acks them to the client. Without a
// Broker it also broadcasts the newly stored ones to the rest of the
// room; with one, they come back through pub/sub like everyone else's.
func (s *Server) handleOps(ctx context.Context, c *client, doc string, ops []wire.Op) error {
	if len(ops) == 0 {
		return nil
	}
	acks, err := s.cfg.Backend.Apply(ctx, doc, ops)
	if err != nil {
		return err
	}

	reply := make([]ackJSON, len(acks))
	var fresh []seqOp
	for i, a := range acks {
		reply[i] = ackJSON{OpID: a.OpID, Seq: a.Seq, Duplicate: a.Duplicate, Error: a.Err}
		// Duplicates were broadcast the first time; rejected ops never are.
		if a.Err == "" && !a.Duplicate {
			fresh = append(fresh, seqOp{Seq: a.Seq, Op: ops[i]})
		}
	}
	if err := c.push(ctx, encode(serverMessage{Type: typeAck, Acks: reply})); err != nil {
		return nil // the connection is closing anyway
	}
	if len(fresh) > 0 && s.cfg.Broker == nil {
		s.hub.broadcast(doc, c, encode(serverMessage{Type: typeRemote, Ops: fresh}))
	}
	return nil
}

// ownedBy reports whether every op was created by replica.
func ownedBy(ops []wire.Op, replica string) bool {
	for _, op := range ops {
		if op.ID.Replica != replica {
			return false
		}
	}
	return true
}

// keepAlive pings the client at a fixed interval until ctx ends. A client
// that does not answer is gone (or unreachable) and is disconnected, so it
// stops holding a place in its room. The pong is read by the connection's
// read loop, which is always running.
func (s *Server) keepAlive(ctx context.Context, conn *websocket.Conn, done context.CancelFunc) {
	interval := s.cfg.PingInterval
	if interval <= 0 {
		interval = defaultPingInterval
	}
	// A pong slower than a whole interval is a failure anyway.
	timeout := min(pingTimeout, interval)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			pctx, cancel := context.WithTimeout(ctx, timeout)
			err := conn.Ping(pctx)
			cancel()
			if err != nil {
				if ctx.Err() == nil {
					// No closing handshake: it would wait for an
					// answer from a client that has stopped answering.
					s.cfg.Log.Debug("client stopped answering pings", "err", err)
					_ = conn.CloseNow()
				}
				done()
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

// write sends queued messages until ctx ends or a write fails.
func (s *Server) write(ctx context.Context, conn *websocket.Conn, c *client, done context.CancelFunc) {
	defer done()
	for {
		select {
		case msg := <-c.send:
			wctx, cancel := context.WithTimeout(ctx, writeTimeout)
			err := conn.Write(wctx, websocket.MessageText, msg)
			cancel()
			if err != nil {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

// fail reports a backend problem to the client and closes the connection
// with "try again later": the client reconnects, catches up, and resends
// whatever was not acknowledged.
func (s *Server) fail(conn *websocket.Conn, reason string, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	s.cfg.Log.Error("gateway: "+reason, "err", err)
	closeWith(conn, websocket.StatusTryAgainLater, reason)
}

// errMalformed marks a message that is not a JSON text message.
var errMalformed = errors.New("gateway: malformed message")

// read reads one client message.
func read(ctx context.Context, conn *websocket.Conn) (clientMessage, error) {
	typ, data, err := conn.Read(ctx)
	if err != nil {
		return clientMessage{}, err
	}
	var msg clientMessage
	if typ != websocket.MessageText {
		return msg, fmt.Errorf("%w: binary", errMalformed)
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		return msg, fmt.Errorf("%w: %w", errMalformed, err)
	}
	return msg, nil
}

// closeForReadError closes the connection after a failed read: with
// "unsupported data" for a malformed message, with reason (if any) for
// anything else, such as a timeout. A connection the client closed needs
// nothing more.
func closeForReadError(conn *websocket.Conn, err error, reason string) {
	switch {
	case errors.Is(err, errMalformed):
		closeWith(conn, websocket.StatusUnsupportedData, "messages must be JSON text")
	case reason != "":
		closeWith(conn, websocket.StatusPolicyViolation, reason)
	}
}

func closeWith(conn *websocket.Conn, code websocket.StatusCode, reason string) {
	_ = conn.Close(code, reason)
}
