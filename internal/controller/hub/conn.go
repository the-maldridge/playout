package hub

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/the-maldridge/playout/internal/proto"
)

// out is one queued outbound item.
type out struct {
	msg   proto.Message // sent as is, unless one of the flags below is set
	state bool          // resolve and send the current effective state
	pong  *proto.Ping   // answer this ping, stamping server time at send
}

// conn is one display's connection.
type conn struct {
	h  *Hub
	id string
	ws *websocket.Conn

	// ctx ends when the connection is closing; workers stop on it.
	ctx    context.Context
	cancel context.CancelCauseFunc

	closeOnce sync.Once
	closed    chan struct{} // closed once the close handshake has finished
	workers   sync.WaitGroup

	wake chan struct{} // signals the writer; capacity 1

	mu        sync.Mutex
	queue     []out
	waiters   map[string]chan struct{} // prepare ID -> closed on ready
	status    DisplayStatus
	lastTouch time.Time
}

func newConn(h *Hub, id, remote string, ws *websocket.Conn) *conn {
	ws.SetReadLimit(DefaultReadLimitByte)
	ctx, cancel := context.WithCancelCause(context.Background())
	return &conn{
		h: h, id: id, ws: ws,
		ctx: ctx, cancel: cancel,
		closed:  make(chan struct{}),
		wake:    make(chan struct{}, 1),
		waiters: make(map[string]chan struct{}),
		status:  DisplayStatus{ID: id, Remote: remote},
	}
}

// closeWith closes the connection once, sending code and reason to the
// peer. It does not block; wait does.
//
// The close frame is sent before the context is cancelled, because a
// cancelled read or write makes the library drop the connection without
// the code.
func (c *conn) closeWith(code websocket.StatusCode, reason string) {
	c.closeOnce.Do(func() {
		go func() {
			defer close(c.closed)
			c.ws.Close(code, reason)
			c.cancel(fmt.Errorf("closed: %d %s", code, reason))
			// Close can return early (for example when the peer already
			// went away) without releasing the socket.
			c.ws.CloseNow()
		}()
	})
}

// wait closes the connection if nothing else has, then waits for the close
// and for the writer and keepalive to stop.
func (c *conn) wait() {
	c.closeWith(websocket.StatusNormalClosure, "")
	<-c.closed
	c.workers.Wait()
}

// read reads one protocol message. Binary frames and unknown message types
// are skipped, so a newer player can add messages.
func (c *conn) read(ctx context.Context) (proto.Message, error) {
	for {
		typ, data, err := c.ws.Read(ctx)
		if err != nil {
			return nil, err
		}
		if typ != websocket.MessageText {
			continue
		}
		m, err := proto.Decode(data)
		if errors.Is(err, proto.ErrUnknownType) {
			c.h.o.log.Debug("ignoring unknown message", "display", c.id, "error", err)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("bad message: %w", err)
		}
		return m, nil
	}
}

func (c *conn) readHello() (proto.Hello, error) {
	ctx, cancel := context.WithTimeout(c.ctx, c.h.o.helloTimeout)
	defer cancel()
	m, err := c.read(ctx)
	if err != nil {
		return proto.Hello{}, fmt.Errorf("hub: waiting for hello: %w", err)
	}
	hello, ok := m.(proto.Hello)
	if !ok {
		return proto.Hello{}, fmt.Errorf("hub: first message is %q, not hello", m.Type())
	}
	return hello, nil
}

// readLoop handles inbound messages until the connection ends.
func (c *conn) readLoop() error {
	for {
		m, err := c.read(c.ctx)
		if err != nil {
			if cause := context.Cause(c.ctx); cause != nil {
				return cause
			}
			if s := websocket.CloseStatus(err); s != -1 {
				return fmt.Errorf("peer closed: %d", s)
			}
			return err
		}
		now := c.h.now()
		c.mu.Lock()
		c.status.LastSeen = now
		c.mu.Unlock()
		c.seen(now, false)

		switch m := m.(type) {
		case proto.Ping:
			c.enqueue(out{pong: &m})
		case proto.Ready:
			c.mu.Lock()
			if ch, ok := c.waiters[m.ID]; ok {
				close(ch)
				delete(c.waiters, m.ID)
			}
			c.mu.Unlock()
		case proto.Status:
			c.mu.Lock()
			st := m
			c.status.Status, c.status.StatusAt = &st, c.h.now()
			c.status.AppliedVersion = m.Version
			if n := len(m.Errors); n > 0 {
				c.status.LastError, c.status.LastErrorAt = m.Errors[n-1], c.h.now()
			}
			if m.Failed != "" {
				c.status.LastError, c.status.LastErrorAt = m.Failed, c.h.now()
			}
			c.mu.Unlock()
		default:
			c.h.o.log.Debug("ignoring unexpected message", "display", c.id, "type", m.Type())
		}
	}
}

// start launches the writer and keepalive.
func (c *conn) start() {
	c.workers.Add(2)
	go func() { defer c.workers.Done(); c.writeLoop() }()
	go func() { defer c.workers.Done(); c.keepalive() }()
}

func (c *conn) writeLoop() {
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-c.wake:
		}
		for {
			item, ok := c.pop()
			if !ok {
				break
			}
			msg, ok := c.materialize(item)
			if !ok {
				continue
			}
			if err := c.write(msg); err != nil {
				c.h.o.log.Info("write failed; closing", "display", c.id, "error", err)
				c.closeWith(websocket.StatusInternalError, "write failed")
				return
			}
		}
	}
}

// materialize turns a queued item into the message to send now.
func (c *conn) materialize(item out) (proto.Message, bool) {
	switch {
	case item.state:
		st, err := c.h.resolve(c.ctx, c.id)
		if err != nil {
			c.h.o.log.Warn("cannot resolve state", "display", c.id, "error", err)
			return nil, false
		}
		return proto.StateMsg{State: st}, true
	case item.pong != nil:
		return proto.Pong{T: item.pong.T, ServerMS: c.h.now().UnixMilli()}, true
	}
	return item.msg, true
}

func (c *conn) write(m proto.Message) error {
	data, err := proto.Encode(m)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(c.ctx, c.h.o.writeTimeout)
	defer cancel()
	return c.ws.Write(ctx, websocket.MessageText, data)
}

func (c *conn) keepalive() {
	t := time.NewTicker(c.h.o.keepalive)
	defer t.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
		}
		ctx, cancel := context.WithTimeout(c.ctx, c.h.o.keepalive)
		err := c.ws.Ping(ctx)
		cancel()
		if err != nil {
			if c.ctx.Err() == nil {
				c.h.o.log.Info("keepalive failed; closing", "display", c.id, "error", err)
				c.closeWith(websocket.StatusGoingAway, "keepalive timeout")
			}
			return
		}
		now := c.h.now()
		c.mu.Lock()
		c.status.LastSeen = now
		c.mu.Unlock()
		c.seen(now, false)
	}
}

// enqueue queues an item for the writer. A state request directly behind
// another one is dropped: both would resolve to the same state. It reports
// false if the connection is closing or too far behind (it is then closed).
func (c *conn) enqueue(item out) bool {
	if c.ctx.Err() != nil {
		return false
	}
	c.mu.Lock()
	if item.state && len(c.queue) > 0 && c.queue[len(c.queue)-1].state {
		c.mu.Unlock()
		return true
	}
	if len(c.queue) >= c.h.o.queueLimit {
		c.mu.Unlock()
		c.h.o.log.Warn("display is not reading; closing", "display", c.id)
		c.closeWith(proto.CloseTooSlow, "too far behind")
		return false
	}
	c.queue = append(c.queue, item)
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
	return true
}

func (c *conn) pop() (out, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.queue) == 0 {
		return out{}, false
	}
	item := c.queue[0]
	c.queue[0] = out{}
	c.queue = c.queue[1:]
	return item, true
}

func (c *conn) pushState() bool           { return c.enqueue(out{state: true}) }
func (c *conn) send(m proto.Message) bool { return c.enqueue(out{msg: m}) }

// expect registers interest in a ready for prepare ID id.
func (c *conn) expect(id string) <-chan struct{} {
	ch := make(chan struct{})
	c.mu.Lock()
	c.waiters[id] = ch
	c.mu.Unlock()
	return ch
}

func (c *conn) forget(id string) {
	c.mu.Lock()
	delete(c.waiters, id)
	c.mu.Unlock()
}

func (c *conn) snapshot() DisplayStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.status
	if s.Status != nil {
		st := *s.Status
		st.Errors = append([]string(nil), st.Errors...)
		s.Status = &st
	}
	return s
}

// seen reports activity to the SeenFunc, throttled unless force is set.
func (c *conn) seen(t time.Time, force bool) {
	fn := c.h.o.seenFn
	if fn == nil {
		return
	}
	c.mu.Lock()
	due := force || t.Sub(c.lastTouch) >= c.h.o.seenInterval
	if due {
		c.lastTouch = t
	}
	c.mu.Unlock()
	if due {
		fn(c.id, t)
	}
}
