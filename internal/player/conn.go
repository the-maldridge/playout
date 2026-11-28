package player

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/the-maldridge/playout/internal/proto"
)

// Screen is what the connection drives. *Player implements it.
type Screen interface {
	SetState(proto.State)
	Prepare(id string, st proto.State) bool
	Commit(id string, atMS int64) bool
	SetClock(offsetMS int64)
}

// ConnConfig configures a controller connection. Zero durations take the
// defaults in brackets.
type ConnConfig struct {
	Controller    string // base URL: http(s) or ws(s), with optional path prefix
	DisplayID     string
	Token         string
	PlayerVersion string

	Screen Screen
	Cache  *Cache
	// StatePath is where the last applied state is kept, to resume from at
	// startup without the controller. Empty disables it.
	StatePath  string
	Log        *slog.Logger
	HTTPClient *http.Client // for the upgrade request; nil is the default

	StatusInterval time.Duration // status reports [5 s]
	ClockInterval  time.Duration // between clock-sync rounds [30 s]
	ClockSamples   int           // pings per round [5]
	ClockSpacing   time.Duration // between a round's pings [200 ms]
	// PrepareTimeout bounds the asset download before answering prepare
	// [4 s], under the hub's 5 s ready timeout: a later answer is wasted,
	// since the hub has already sent a plain state instead.
	PrepareTimeout time.Duration
	// BlankWait is how long a blank state waits for its image before it is
	// shown without it [5 s]: a blank is meant to apply at once.
	BlankWait  time.Duration
	BackoffMin time.Duration // first reconnect wait [1 s]
	BackoffMax time.Duration // longest reconnect wait [15 s]
	// RetryWait is the wait before trying a failed state again [30 s]; it
	// doubles with each failure of the same state, up to RetryMax [5 min].
	RetryWait time.Duration
	RetryMax  time.Duration
	// PageTimeout bounds the check of a page before it is shown [8 s].
	PageTimeout time.Duration
	// PageClient makes the page checks; nil is a default client.
	PageClient *http.Client
	// StableAfter is how long a connection must last for the reconnect
	// backoff to start again from BackoffMin [10 s].
	StableAfter time.Duration
}

func (c *ConnConfig) defaults() {
	set := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	set(&c.StatusInterval, 5*time.Second)
	set(&c.ClockInterval, 30*time.Second)
	set(&c.ClockSpacing, 200*time.Millisecond)
	set(&c.PrepareTimeout, 4*time.Second)
	set(&c.BlankWait, 5*time.Second)
	set(&c.BackoffMin, time.Second)
	set(&c.BackoffMax, 15*time.Second)
	set(&c.RetryWait, 30*time.Second)
	set(&c.RetryMax, 5*time.Minute)
	set(&c.PageTimeout, 8*time.Second)
	set(&c.StableAfter, 10*time.Second)
	if c.ClockSamples <= 0 {
		c.ClockSamples = 5
	}
	if c.PlayerVersion == "" {
		c.PlayerVersion = "dev"
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
}

// maxErrors bounds the errors kept between two status reports.
const maxErrors = 10

// Conn keeps a player connected to the controller (DESIGN 6.2) and shows
// what it is sent (apply.go).
//
// Versions are checked within a connection, where they matter: a state
// pushed between a prepare and its commit makes the commit stale. The first
// state on a new connection is taken whatever its version, so a controller
// whose counter started again (a new database) is still followed.
type Conn struct {
	cfg     ConnConfig
	log     *slog.Logger
	clock   Clock
	started time.Time
	wake    chan struct{} // the applier has work
	pageHC  *http.Client

	mu sync.Mutex
	// want is the next state for the applier, tried from level wantFrom
	// of its chain. changed is closed when want changes.
	want      *proto.State
	wantFrom  int
	wantPrior string // why the levels above wantFrom failed
	changed   chan struct{}
	// intended is the controller's state in effect; shown is what is on
	// screen, intended or a level below it (level), and failed says why
	// it is not intended.
	intended *proto.State
	shown    *proto.State
	level    int
	failed   string
	// retry is the pending retry of a failed state; retryWait doubles
	// with each failure of the same state.
	retry     *time.Timer
	retryWait time.Duration

	floor    int64 // the lowest version this connection accepts
	prepared map[string]*prepared
	ws       *websocket.Conn // the live connection, nil between connections
	item     string          // asset on screen, from slide events
	errs     []string
}

// prepared is a prepare: the controller's state and, once resolved, what
// will be shown for it.
type prepared struct {
	st     proto.State
	shown  *proto.State
	level  int
	failed string
}

// NewConn returns a connection; Run starts it.
func NewConn(cfg ConnConfig) (*Conn, error) {
	if cfg.Controller == "" || cfg.DisplayID == "" || cfg.Token == "" {
		return nil, errors.New("player: controller, display ID, and token are required")
	}
	if cfg.Screen == nil || cfg.Cache == nil {
		return nil, errors.New("player: a screen and a cache are required")
	}
	if _, err := proto.SocketURL(cfg.Controller); err != nil {
		return nil, err
	}
	cfg.defaults()
	hc := cfg.PageClient
	if hc == nil {
		hc = newPageClient()
	}
	return &Conn{
		cfg: cfg, log: cfg.Log, started: time.Now(), pageHC: hc,
		wake: make(chan struct{}, 1), changed: make(chan struct{}),
		prepared: make(map[string]*prepared), retryWait: cfg.RetryWait,
	}, nil
}

// Resume takes up the state saved by an earlier run, as if the controller
// had just sent it, so the display shows it (or what it falls back to)
// without the controller. Call it before Run; it returns the state, or nil.
func (c *Conn) Resume() *proto.State {
	if c.cfg.StatePath == "" {
		return nil
	}
	st, err := ReadStateFile(c.cfg.StatePath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			c.log.Warn("saved state not resumed", "error", err)
		}
		return nil
	}
	c.cfg.Cache.Touch(st.Assets())
	c.mu.Lock()
	c.intended = &st
	c.mu.Unlock()
	c.setWant(st)
	c.log.Info("resuming saved state", "mode", st.Mode, "version", st.Version)
	return &st
}

// Applied returns the controller's state in effect, or nil. What is on
// screen may be a level below it, if it failed.
func (c *Conn) Applied() *proto.State {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.intended == nil {
		return nil
	}
	st := *c.intended
	return &st
}

// Run connects, reconnecting with backoff, until ctx is done.
func (c *Conn) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.applier(ctx)
	}()

	backoff := c.cfg.BackoffMin
	for {
		start := time.Now()
		err := c.session(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if time.Since(start) >= c.cfg.StableAfter {
			backoff = c.cfg.BackoffMin
		}
		switch code := websocket.CloseStatus(err); {
		case code == proto.CloseReplaced:
			c.log.Warn("another player connected as this display; is the ID used twice?", "display", c.cfg.DisplayID)
			backoff = c.cfg.BackoffMax
		case code == proto.CloseRevoked:
			c.log.Error("the controller revoked this display's token", "display", c.cfg.DisplayID)
			backoff = c.cfg.BackoffMax
		case isAuthRefusal(err):
			c.log.Error("the controller refused this display's token", "display", c.cfg.DisplayID, "error", err)
			backoff = c.cfg.BackoffMax
		}
		wait := jittered(backoff, rand.Float64())
		c.log.Info("disconnected; reconnecting", "error", err, "wait", wait.Round(time.Millisecond))
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
		backoff = min(backoff*2, c.cfg.BackoffMax)
	}
}

// dialError is an upgrade the controller answered with an HTTP status.
type dialError struct {
	status int
	err    error
}

func (e *dialError) Error() string {
	return fmt.Sprintf("upgrade refused with HTTP %d: %v", e.status, e.err)
}
func (e *dialError) Unwrap() error { return e.err }

func isAuthRefusal(err error) bool {
	var de *dialError
	return errors.As(err, &de) && (de.status == http.StatusUnauthorized || de.status == http.StatusForbidden)
}

// session serves one connection until it ends.
func (c *Conn) session(ctx context.Context) error {
	u, err := proto.SocketURL(c.cfg.Controller)
	if err != nil {
		return err
	}
	h := http.Header{}
	h.Set("Authorization", "Bearer "+c.cfg.Token)
	dctx, cancelDial := context.WithTimeout(ctx, 15*time.Second)
	ws, resp, err := websocket.Dial(dctx, u, &websocket.DialOptions{HTTPHeader: h, HTTPClient: c.cfg.HTTPClient})
	cancelDial()
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			return &dialError{status: resp.StatusCode, err: err}
		}
		return err
	}
	defer ws.CloseNow()
	ws.SetReadLimit(64 << 20) // states with large playlists

	sctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()

	c.mu.Lock()
	c.ws = ws
	c.floor = -1 << 63 // the first state is taken whatever its version
	clear(c.prepared)
	var applied int64
	if c.intended != nil {
		applied = c.intended.Version
	}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.ws = nil
		c.mu.Unlock()
	}()

	if err := c.send(sctx, ws, proto.Hello{DisplayID: c.cfg.DisplayID, AppliedVersion: applied, PlayerVersion: c.cfg.PlayerVersion}); err != nil {
		return err
	}
	c.log.Info("connected", "controller", u, "applied_version", applied)

	wg.Add(2)
	go func() {
		defer wg.Done()
		every(sctx, c.cfg.StatusInterval, func() { c.send(sctx, ws, c.status()) })
	}()
	go func() {
		defer wg.Done()
		c.syncClock(sctx, ws)
		every(sctx, c.cfg.ClockInterval, func() { c.syncClock(sctx, ws) })
	}()

	// Stopping sends a close frame; a cancelled read would drop the
	// connection without one.
	stop := context.AfterFunc(sctx, func() { ws.Close(websocket.StatusGoingAway, "player stopping") })
	defer stop()
	for {
		typ, data, err := ws.Read(context.Background())
		if err != nil {
			return err
		}
		if typ != websocket.MessageText {
			continue
		}
		m, err := proto.Decode(data)
		if err != nil {
			c.log.Warn("bad message from the controller", "error", err)
			continue
		}
		c.handle(sctx, ws, &wg, m)
	}
}

func (c *Conn) handle(ctx context.Context, ws *websocket.Conn, wg *sync.WaitGroup, m proto.Message) {
	switch m := m.(type) {
	case proto.StateMsg:
		if !c.acceptable(m.State, "state") {
			return
		}
		c.setWant(m.State)
	case proto.Prepare:
		if !c.acceptable(m.State, "prepare") {
			return
		}
		p := &prepared{st: m.State}
		c.mu.Lock()
		c.prepared[m.ID] = p
		c.mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.prepare(ctx, m.ID, p)
		}()
	case proto.Commit:
		c.mu.Lock()
		p, ok := c.prepared[m.ID]
		delete(c.prepared, m.ID)
		stale := ok && p.st.Version < c.floor
		resolved := ok && p.shown != nil
		c.mu.Unlock()
		switch {
		case !ok:
			c.log.Debug("commit for an unknown prepare", "id", m.ID)
		case stale:
			c.log.Info("commit is stale: a newer state arrived since its prepare", "id", m.ID, "version", p.st.Version)
		case resolved && c.cfg.Screen.Commit(m.ID, m.AtMS):
			c.log.Info("commit", "id", m.ID, "at_ms", m.AtMS, "mode", p.shown.Mode, "layer", p.shown.Layer, "version", p.st.Version)
			c.committed(p)
		default:
			// Not prepared (the shell reloaded, or the commit came before
			// the ready, which the hub never sends): show it plainly.
			c.setWant(p.st)
		}
	case proto.Pong:
		if s, ok := NewSample(m.T, m.ServerMS, time.Now().UnixMilli()); ok {
			c.clock.Add(s)
		}
	}
}

// acceptable validates a state and checks its version against the
// connection's floor, raising the floor to it.
func (c *Conn) acceptable(st proto.State, what string) bool {
	if err := st.Validate(); err != nil {
		c.log.Warn("invalid state from the controller", "via", what, "error", err)
		c.addError("invalid " + what + ": " + err.Error())
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if st.Version < c.floor {
		c.log.Info("stale state ignored", "via", what, "version", st.Version, "have", c.floor)
		return false
	}
	c.floor = st.Version
	return true
}

// syncClock runs one round of clock samples and gives the result to the
// screen.
func (c *Conn) syncClock(ctx context.Context, ws *websocket.Conn) {
	c.clock.Begin()
	for i := 0; i < c.cfg.ClockSamples; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				c.clock.End()
				return
			case <-time.After(c.cfg.ClockSpacing):
			}
		}
		if c.send(ctx, ws, proto.Ping{T: time.Now().UnixMilli()}) != nil {
			c.clock.End()
			return
		}
	}
	// Give the last pong time to come back.
	select {
	case <-ctx.Done():
		c.clock.End()
		return
	case <-time.After(max(c.cfg.ClockSpacing, 500*time.Millisecond)):
	}
	if best, ok := c.clock.End(); ok {
		c.log.Debug("clock synced", "offset_ms", best.Offset, "rtt_ms", best.RTT)
		c.cfg.Screen.SetClock(best.Offset)
	}
}

func (c *Conn) send(ctx context.Context, ws *websocket.Conn, m proto.Message) error {
	data, err := proto.Encode(m)
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return ws.Write(wctx, websocket.MessageText, data)
}

// every calls fn every d until ctx is done.
func every(ctx context.Context, d time.Duration, fn func()) {
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			fn()
		}
	}
}

// jittered is a reconnect wait: backoff, ±20% by r in [0, 1), so displays
// restarted together (a controller restart, a power cut) do not all
// reconnect in step.
func jittered(backoff time.Duration, r float64) time.Duration {
	return time.Duration(float64(backoff) * (0.8 + 0.4*r))
}
