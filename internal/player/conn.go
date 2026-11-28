package player

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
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
	// RetryWait is the pause before trying again to fetch the assets of a
	// state whose download failed [5 s].
	RetryWait time.Duration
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
	set(&c.RetryWait, 5*time.Second)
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

// Conn keeps a player connected to the controller (DESIGN 6.2) and applies
// what it is sent.
//
// States reach the screen two ways. A plain state is applied by a single
// worker once the assets it shows are cached (a page at once; a blank
// after at most BlankWait), the current content staying up until then; a
// newer state supersedes one still waiting. A prepare is fetched within
// PrepareTimeout and handed to the shell, whose ready is passed on, and the
// commit then shows it at the controller's time.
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
	wake    chan struct{} // the applier has a new want

	mu       sync.Mutex
	want     *proto.State  // the latest accepted state, until applied
	changed  chan struct{} // closed when want changes
	applied  *proto.State  // the state on screen (or committed)
	floor    int64         // the lowest version this connection accepts
	prepared map[string]proto.State
	ws       *websocket.Conn // the live connection, nil between connections
	item     string          // asset on screen, from slide events
	errs     []string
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
	return &Conn{
		cfg: cfg, log: cfg.Log, started: time.Now(),
		wake: make(chan struct{}, 1), changed: make(chan struct{}),
		prepared: make(map[string]proto.State),
	}, nil
}

// Resume shows the state saved by an earlier run, if there is one. Call it
// before Run; it returns the state, or nil.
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
	c.mu.Lock()
	c.applied = &st
	c.mu.Unlock()
	c.cfg.Cache.Touch(st.Assets())
	c.cfg.Screen.SetState(st)
	c.log.Info("resumed saved state", "mode", st.Mode, "version", st.Version)
	return &st
}

// Applied returns the state on screen, or nil.
func (c *Conn) Applied() *proto.State {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.applied == nil {
		return nil
	}
	st := *c.applied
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
		// Jitter of ±20%, so displays restarted together do not reconnect
		// in step.
		wait := time.Duration(float64(backoff) * (0.8 + 0.4*rand.Float64()))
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
	if c.applied != nil {
		applied = c.applied.Version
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
		c.mu.Lock()
		c.prepared[m.ID] = m.State
		c.mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.prepare(ctx, m.ID, m.State)
		}()
	case proto.Commit:
		c.mu.Lock()
		st, ok := c.prepared[m.ID]
		delete(c.prepared, m.ID)
		stale := ok && st.Version < c.floor
		c.mu.Unlock()
		switch {
		case !ok:
			c.log.Debug("commit for an unknown prepare", "id", m.ID)
		case stale:
			c.log.Info("commit is stale: a newer state arrived since its prepare", "id", m.ID, "version", st.Version)
		case c.cfg.Screen.Commit(m.ID, m.AtMS):
			c.log.Info("commit", "id", m.ID, "at_ms", m.AtMS, "mode", st.Mode, "version", st.Version)
			c.committed(st)
		default:
			// The shell reloaded since the prepare: show it plainly.
			c.setWant(st)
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

// prepare fetches a prepared state's assets and hands it to the shell,
// which answers with a ready event (ShellEvent).
func (c *Conn) prepare(ctx context.Context, id string, st proto.State) {
	c.cfg.Cache.Prefetch(st.Assets())
	pctx, cancel := context.WithTimeout(ctx, c.cfg.PrepareTimeout)
	defer cancel()
	if err := c.cfg.Cache.Fetch(pctx, shownAssets(st)); err != nil {
		// No ready: the hub sends a plain state, applied once cached.
		c.log.Info("prepare not ready in time", "id", id, "error", err)
		return
	}
	if !c.cfg.Screen.Prepare(id, st) {
		c.log.Info("prepare skipped: the shell has not loaded", "id", id)
	}
}

// committed records a committed state as the one on screen.
func (c *Conn) committed(st proto.State) {
	c.mu.Lock()
	c.applied = &st
	if c.want != nil && c.want.Version <= st.Version {
		c.want = nil
		close(c.changed)
		c.changed = make(chan struct{})
	}
	c.mu.Unlock()
	c.saved(st)
}

// setWant makes st the state for the applier to show next.
func (c *Conn) setWant(st proto.State) {
	c.mu.Lock()
	c.want = &st
	close(c.changed)
	c.changed = make(chan struct{})
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// applier shows wanted states once their assets are cached.
func (c *Conn) applier(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.wake:
		}
		for ctx.Err() == nil {
			c.mu.Lock()
			st, changed := c.want, c.changed
			c.mu.Unlock()
			if st == nil {
				break
			}
			c.applyOne(ctx, st, changed)
		}
	}
}

// applyOne fetches what st shows and then shows it, unless a newer want
// arrives first. On a failed download it waits RetryWait and returns, to be
// called again while st is still wanted.
func (c *Conn) applyOne(ctx context.Context, st *proto.State, changed chan struct{}) {
	c.cfg.Cache.Prefetch(st.Assets())
	// wctx ends when a newer state is wanted.
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-changed:
			cancel()
		case <-wctx.Done():
		}
	}()
	fctx := wctx
	if st.Mode == proto.ModeBlank {
		var cancelBlank context.CancelFunc
		fctx, cancelBlank = context.WithTimeout(wctx, c.cfg.BlankWait)
		defer cancelBlank()
	}
	err := c.cfg.Cache.Fetch(fctx, shownAssets(*st))
	if wctx.Err() != nil {
		return // superseded, or stopping
	}
	if err != nil {
		if st.Mode != proto.ModeBlank {
			c.log.Warn("state waiting for its assets", "version", st.Version, "error", err)
			c.addError(err.Error())
			select {
			case <-wctx.Done():
			case <-time.After(c.cfg.RetryWait):
			}
			return
		}
		c.log.Warn("blank shown without its image", "error", err)
		c.addError(err.Error())
	}
	c.mu.Lock()
	if c.want != st {
		c.mu.Unlock()
		return
	}
	c.want = nil
	c.applied = st
	c.mu.Unlock()
	c.cfg.Screen.SetState(*st)
	c.log.Info("applied", "mode", st.Mode, "layer", st.Layer, "version", st.Version)
	c.saved(*st)
}

// saved persists the state on screen and tidies the cache around it.
func (c *Conn) saved(st proto.State) {
	assets := st.Assets()
	c.cfg.Cache.Touch(assets)
	c.cfg.Cache.GC(assets)
	if c.cfg.StatePath == "" {
		return
	}
	if err := writeFileAtomic(c.cfg.StatePath, st); err != nil {
		c.log.Warn("cannot save state", "error", err)
	}
}

// shownAssets are the assets a state needs before it can be shown: a
// playlist's or a blank's image. The covered content and the fallback are
// fetched too, but not waited for.
func shownAssets(st proto.State) []proto.Asset {
	switch {
	case st.Mode == proto.ModePlaylist && st.Playlist != nil:
		return st.Playlist.Assets
	case st.Mode == proto.ModeBlank && st.BlankAsset != nil:
		return []proto.Asset{*st.BlankAsset}
	}
	return nil
}

func writeFileAtomic(path string, st proto.State) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".state-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	// Without this the rename may be lost in a power cut, and the player
	// would resume the state before it. Best effort (see syncDir).
	syncDir(filepath.Dir(path))
	return nil
}

// ShellEvent takes the shell's events: ready answers a prepare, slide says
// which item is on screen, error goes into the next status.
func (c *Conn) ShellEvent(e Event) {
	switch e.Type {
	case "ready":
		c.mu.Lock()
		_, ok := c.prepared[e.ID]
		ws := c.ws
		c.mu.Unlock()
		if ok && ws != nil {
			c.send(context.Background(), ws, proto.Ready{ID: e.ID})
		}
	case "slide":
		c.mu.Lock()
		if a := c.applied; a != nil && a.Mode == proto.ModePlaylist && a.Playlist != nil &&
			e.Idx >= 0 && e.Idx < len(a.Playlist.Items) {
			c.item = a.Playlist.Items[e.Idx].AssetID
		}
		c.mu.Unlock()
	case "error":
		c.addError(e.Message)
	}
}

func (c *Conn) addError(msg string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.errs) < maxErrors {
		c.errs = append(c.errs, msg)
	}
}

// status builds a report and starts the next error list.
func (c *Conn) status() proto.Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := proto.Status{
		UptimeS:      int64(time.Since(c.started) / time.Second),
		CachePending: c.cfg.Cache.Pending(),
		Errors:       c.errs,
	}
	if s.Errors == nil {
		s.Errors = []string{}
	}
	c.errs = nil
	if a := c.applied; a != nil {
		s.Mode, s.Version = a.Mode, a.Version
		if a.Mode == proto.ModePlaylist {
			s.ItemID = c.item
		}
	}
	return s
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
