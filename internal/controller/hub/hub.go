// Package hub keeps the live WebSocket connection of every display and
// sends them state.
//
// It knows nothing about HTTP routing, authentication, or the database: the
// caller authenticates the display, accepts the WebSocket, and hands both to
// Serve; state comes from a Resolver. That keeps it testable with plain
// WebSocket pairs.
//
// Delivery is level-triggered. A "push" does not carry a state; it asks the
// connection's writer to resolve the display's effective state at the moment
// it sends. Pushes therefore coalesce, and a display can never be sent an
// older state after a newer one.
package hub

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/the-maldridge/playout/internal/proto"
)

// Resolver returns a display's full effective state.
type Resolver func(ctx context.Context, displayID string) (proto.State, error)

// SeenFunc records that a display was heard from at t. It is called when a
// display connects, at most once per seen interval while it stays connected,
// and when it disconnects.
type SeenFunc func(displayID string, t time.Time)

// DisplayStatus is what the hub knows about one connected display.
type DisplayStatus struct {
	ID             string
	Remote         string // the peer address the caller supplied, if any
	ConnectedAt    time.Time
	LastSeen       time.Time // last message or keepalive answer
	PlayerVersion  string
	AppliedVersion int64         // from hello, then from each status
	Status         *proto.Status // the last status report, nil before one
	StatusAt       time.Time     // when Status arrived
	// LastError is the most recent error a status reported, and when. A
	// status reports each error once, so it is kept here.
	LastError   string
	LastErrorAt time.Time
}

// StatusStale is how long a connected display may go without a status
// report before it counts as offline (DESIGN Phase 10). Players report
// every 5 s.
const StatusStale = 20 * time.Second

// Reporting reports whether the display has sent a status within
// StatusStale of now, counting a display that has just connected as
// reporting. A display can stay connected, answering keepalives, while
// its player is stuck; this tells the two apart.
func (s DisplayStatus) Reporting(now time.Time) bool {
	last := s.StatusAt
	if last.IsZero() {
		last = s.ConnectedAt
	}
	return now.Sub(last) < StatusStale
}

// SwitchResult reports a prepare/commit switch.
type SwitchResult struct {
	ID        string   // the prepare/commit ID
	AtMS      int64    // the commit time, server ms; 0 if nothing committed
	Committed []string // answered ready and were sent commit
	FellBack  []string // connected but not ready in time; sent a plain state
	Offline   []string // not connected; they get the state when they connect
}

// Hub holds one live connection per display.
type Hub struct {
	resolve Resolver
	o       options

	ctx    context.Context
	cancel context.CancelFunc
	serves sync.WaitGroup
	seq    atomic.Uint64

	mu     sync.Mutex
	conns  map[string]*conn
	closed bool
}

// ErrClosed is returned by Serve after Close.
var ErrClosed = errors.New("hub: closed")

// New returns a hub that resolves states with resolve.
func New(resolve Resolver, opts ...Option) *Hub {
	o := defaults()
	for _, opt := range opts {
		opt(&o)
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Hub{resolve: resolve, o: o, ctx: ctx, cancel: cancel, conns: make(map[string]*conn)}
}

// Close disconnects every display and waits for their Serve calls to
// return. Later Serve calls fail with ErrClosed.
func (h *Hub) Close() {
	h.mu.Lock()
	h.closed = true
	conns := make([]*conn, 0, len(h.conns))
	for _, c := range h.conns {
		conns = append(conns, c)
	}
	h.mu.Unlock()
	for _, c := range conns {
		c.closeWith(websocket.StatusGoingAway, "controller shutting down")
	}
	h.cancel()
	h.serves.Wait()
}

func (h *Hub) now() time.Time { return h.o.clock() }

func (h *Hub) get(id string) *conn {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.conns[id]
}

// register makes c the display's connection, returning the one it replaces.
func (h *Hub) register(c *conn) (old *conn, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, ErrClosed
	}
	old = h.conns[c.id]
	h.conns[c.id] = c
	return old, nil
}

func (h *Hub) unregister(c *conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conns[c.id] == c {
		delete(h.conns, c.id)
	}
}

// Serve runs one display's connection until it closes, and returns why.
// The caller has already authenticated the display as displayID and
// accepted ws; Serve owns ws from here and always closes it.
//
// The first message must be a hello naming the same display. The display is
// then registered (replacing any older connection for it) and sent exactly
// one state.
func (h *Hub) Serve(ctx context.Context, displayID, remote string, ws *websocket.Conn) error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		ws.Close(websocket.StatusGoingAway, "controller shutting down")
		return ErrClosed
	}
	h.serves.Add(1)
	h.mu.Unlock()
	defer h.serves.Done()

	c := newConn(h, displayID, remote, ws)
	stop := context.AfterFunc(ctx, func() { c.closeWith(websocket.StatusGoingAway, "request ended") })
	defer stop()
	stopHub := context.AfterFunc(h.ctx, func() { c.closeWith(websocket.StatusGoingAway, "controller shutting down") })
	defer stopHub()
	defer c.wait()

	hello, err := c.readHello()
	if err != nil {
		c.closeWith(proto.CloseBadHello, "expected hello")
		return err
	}
	if hello.DisplayID != displayID {
		c.closeWith(proto.CloseBadHello, "hello display_id does not match the token")
		return fmt.Errorf("hub: hello for %q on a connection authenticated as %q", hello.DisplayID, displayID)
	}
	now := h.now()
	c.mu.Lock()
	c.status.PlayerVersion = hello.PlayerVersion
	c.status.AppliedVersion = hello.AppliedVersion
	c.status.ConnectedAt, c.status.LastSeen = now, now
	c.mu.Unlock()

	old, err := h.register(c)
	if err != nil {
		c.closeWith(websocket.StatusGoingAway, "controller shutting down")
		return err
	}
	defer h.unregister(c)
	if old != nil {
		h.o.log.Info("display reconnected; closing its older connection", "display", displayID)
		old.closeWith(proto.CloseReplaced, "replaced by a newer connection")
	}
	h.o.log.Info("display connected", "display", displayID, "remote", remote, "player_version", hello.PlayerVersion)
	c.seen(now, true)
	defer func() { c.seen(h.now(), true) }()

	c.pushState()
	c.start()
	err = c.readLoop()
	h.o.log.Info("display disconnected", "display", displayID, "reason", err)
	return err
}

// Online returns the connected displays, ordered by ID.
func (h *Hub) Online() []DisplayStatus {
	h.mu.Lock()
	conns := make([]*conn, 0, len(h.conns))
	for _, c := range h.conns {
		conns = append(conns, c)
	}
	h.mu.Unlock()
	out := make([]DisplayStatus, 0, len(conns))
	for _, c := range conns {
		out = append(out, c.snapshot())
	}
	slices.SortFunc(out, func(a, b DisplayStatus) int {
		switch {
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		}
		return 0
	})
	return out
}

// Push asks each connected display among ids to be sent its current
// effective state, and returns the ones that were connected. The others
// get their state when they next connect.
func (h *Hub) Push(ids ...string) []string {
	var sent []string
	for _, id := range dedupe(ids) {
		if c := h.get(id); c != nil && c.pushState() {
			sent = append(sent, id)
		}
	}
	return sent
}

// Disconnect closes a display's connection with code and reason, and
// reports whether it was connected. Used when a display's credentials are
// revoked: the open socket outlives the token check it passed at upgrade.
func (h *Hub) Disconnect(id string, code websocket.StatusCode, reason string) bool {
	c := h.get(id)
	if c == nil {
		return false
	}
	c.closeWith(code, reason)
	return true
}

// Switch moves displays to their current effective state together:
//
//  1. each connected target is sent prepare{id, state};
//  2. the hub waits, up to the ready timeout, for each one's ready;
//  3. those that answered are sent commit{id, at_ms}, all with the same
//     at_ms = now + lead;
//  4. those that did not are sent a plain state.
//
// Targets that are not connected are reported as offline, not as errors.
func (h *Hub) Switch(ctx context.Context, ids []string, lead time.Duration) SwitchResult {
	res := SwitchResult{ID: fmt.Sprintf("s%d", h.seq.Add(1))}
	type waiting struct {
		c     *conn
		ready <-chan struct{}
	}
	var pending []waiting
	for _, id := range dedupe(ids) {
		c := h.get(id)
		if c == nil {
			res.Offline = append(res.Offline, id)
			continue
		}
		st, err := h.resolve(ctx, id)
		if err != nil {
			h.o.log.Warn("switch: cannot resolve state", "display", id, "error", err)
			res.FellBack = append(res.FellBack, id)
			c.pushState()
			continue
		}
		ready := c.expect(res.ID)
		if !c.send(proto.Prepare{ID: res.ID, State: st}) {
			c.forget(res.ID)
			res.Offline = append(res.Offline, id)
			continue
		}
		pending = append(pending, waiting{c, ready})
	}

	deadline := time.NewTimer(h.o.readyTimeout)
	defer deadline.Stop()
	expired := false
	var ready []*conn
	for _, p := range pending {
		ok := false
		if !expired {
			select {
			case <-p.ready:
				ok = true
			case <-p.c.ctx.Done():
			case <-deadline.C:
				expired = true
			case <-ctx.Done():
				expired = true
			}
		} else {
			// Past the deadline, take only answers that already came.
			select {
			case <-p.ready:
				ok = true
			default:
			}
		}
		if ok {
			ready = append(ready, p.c)
			continue
		}
		p.c.forget(res.ID)
		res.FellBack = append(res.FellBack, p.c.id)
		// The display may have reconnected meanwhile; push to whichever
		// connection it has now.
		h.Push(p.c.id)
	}

	if len(ready) > 0 {
		res.AtMS = h.now().Add(lead).UnixMilli()
		for _, c := range ready {
			if c.send(proto.Commit{ID: res.ID, AtMS: res.AtMS}) {
				res.Committed = append(res.Committed, c.id)
			} else {
				res.FellBack = append(res.FellBack, c.id)
				h.Push(c.id)
			}
		}
	}
	slices.Sort(res.Committed)
	slices.Sort(res.FellBack)
	slices.Sort(res.Offline)
	return res
}

func dedupe(ids []string) []string {
	out := slices.Clone(ids)
	slices.Sort(out)
	return slices.Compact(out)
}
