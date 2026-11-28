package player

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/the-maldridge/playout/internal/proto"
)

// fakeScreen records what the connection asks of the shell. Prepare
// answers ready through the connection, as the shell does.
type fakeScreen struct {
	conn *Conn

	mu       sync.Mutex
	states   []proto.State
	commits  []string
	clock    int64
	noReady  bool
	notReady bool // the shell has not loaded
	changed  chan struct{}
}

func newFakeScreen() *fakeScreen { return &fakeScreen{changed: make(chan struct{}, 100)} }

func (f *fakeScreen) note() {
	select {
	case f.changed <- struct{}{}:
	default:
	}
}

func (f *fakeScreen) SetState(st proto.State) {
	f.mu.Lock()
	f.states = append(f.states, st)
	f.mu.Unlock()
	f.note()
}

func (f *fakeScreen) Prepare(id string, st proto.State) bool {
	f.mu.Lock()
	no, notReady := f.noReady, f.notReady
	f.mu.Unlock()
	if notReady {
		return false
	}
	if !no {
		go f.conn.ShellEvent(Event{Type: "ready", ID: id})
	}
	return true
}

func (f *fakeScreen) Commit(id string, atMS int64) bool {
	f.mu.Lock()
	f.commits = append(f.commits, id)
	f.mu.Unlock()
	f.note()
	return true
}

func (f *fakeScreen) SetClock(off int64) {
	f.mu.Lock()
	f.clock = off
	f.mu.Unlock()
	f.note()
}

// waitFor polls cond until it holds.
func (f *fakeScreen) waitFor(t *testing.T, what string, cond func(f *fakeScreen) bool) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		f.mu.Lock()
		ok := cond(f)
		f.mu.Unlock()
		if ok {
			return
		}
		select {
		case <-f.changed:
		case <-time.After(20 * time.Millisecond):
		case <-deadline:
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (f *fakeScreen) last() proto.State {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.states[len(f.states)-1]
}

// ctrlConn is one player connection as the fake controller sees it.
type ctrlConn struct {
	ws *websocket.Conn
	in chan proto.Message // everything but pings, which are answered
}

func (c *ctrlConn) send(t *testing.T, m proto.Message) {
	t.Helper()
	data, _ := proto.Encode(m)
	if err := c.ws.Write(context.Background(), websocket.MessageText, data); err != nil {
		t.Fatalf("send %T: %v", m, err)
	}
}

// next returns the next message of type T, skipping others.
func next[T proto.Message](t *testing.T, c *ctrlConn) T {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case m, ok := <-c.in:
			if !ok {
				t.Fatalf("connection closed waiting for %T", *new(T))
			}
			if v, ok := m.(T); ok {
				return v
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %T", *new(T))
		}
	}
}

// fakeCtrl is a controller: the display socket plus /media/ from a
// mediaServer's files.
type fakeCtrl struct {
	*mediaServer
	conns    chan *ctrlConn
	offsetMS int64        // the server clock runs this far ahead
	refuse   atomic.Int32 // HTTP status to refuse upgrades with, 0 to accept
	upgrades atomic.Int32 // upgrade requests seen
}

func newFakeCtrl(t *testing.T) *fakeCtrl {
	m := newMediaServer(t)
	f := &fakeCtrl{mediaServer: m, conns: make(chan *ctrlConn, 10), offsetMS: 5000}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pre = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != proto.SocketPath {
			return false
		}
		f.upgrades.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+m.token {
			http.Error(w, "no", http.StatusUnauthorized)
			return true
		}
		if code := f.refuse.Load(); code != 0 {
			http.Error(w, "no", int(code))
			return true
		}
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return true
		}
		c := &ctrlConn{ws: ws, in: make(chan proto.Message, 100)}
		f.conns <- c
		go func() {
			defer close(c.in)
			for {
				_, data, err := ws.Read(context.Background())
				if err != nil {
					return
				}
				msg, err := proto.Decode(data)
				if err != nil {
					continue
				}
				if p, ok := msg.(proto.Ping); ok {
					out, _ := proto.Encode(proto.Pong{T: p.T, ServerMS: time.Now().UnixMilli() + f.offsetMS})
					ws.Write(context.Background(), websocket.MessageText, out)
					continue
				}
				c.in <- msg
			}
		}()
		return true
	}
	return f
}

func (f *fakeCtrl) accept(t *testing.T) *ctrlConn {
	t.Helper()
	select {
	case c := <-f.conns:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("the player did not connect")
	}
	return nil
}

type connTest struct {
	ctrl   *fakeCtrl
	screen *fakeScreen
	conn   *Conn
	cache  *Cache
	dir    string
	stop   context.CancelFunc
	done   chan struct{}
}

func startConn(t *testing.T, ctrl *fakeCtrl, dir string, mod func(*ConnConfig)) *connTest {
	t.Helper()
	if ctrl == nil {
		ctrl = newFakeCtrl(t)
	}
	if dir == "" {
		dir = t.TempDir()
	}
	cache, err := NewCache(filepath.Join(dir, "assets"), ctrl.URL, ctrl.token, nil, testLog(t))
	if err != nil {
		t.Fatal(err)
	}
	cache.RetryWait = 10 * time.Millisecond
	t.Cleanup(cache.Close)
	screen := newFakeScreen()
	cfg := ConnConfig{
		Controller: ctrl.URL, DisplayID: "east", Token: ctrl.token, Screen: screen, Cache: cache,
		StatePath: filepath.Join(dir, "state.json"), Log: testLog(t),
		StatusInterval: 100 * time.Millisecond, ClockSpacing: 10 * time.Millisecond,
		BackoffMin: 20 * time.Millisecond, BackoffMax: 100 * time.Millisecond,
		RetryWait: 50 * time.Millisecond, PrepareTimeout: time.Second, BlankWait: 200 * time.Millisecond,
	}
	if mod != nil {
		mod(&cfg)
	}
	conn, err := NewConn(cfg)
	if err != nil {
		t.Fatal(err)
	}
	screen.conn = conn
	ctx, cancel := context.WithCancel(context.Background())
	ct := &connTest{ctrl: ctrl, screen: screen, conn: conn, cache: cache, dir: dir, stop: cancel, done: make(chan struct{})}
	conn.Resume()
	go func() {
		defer close(ct.done)
		conn.Run(ctx)
	}()
	t.Cleanup(ct.shutdown)
	return ct
}

func (ct *connTest) shutdown() {
	ct.stop()
	<-ct.done
}

func pageState(v int64, url string) proto.State {
	return proto.State{Version: v, Mode: proto.ModePage, Layer: proto.LayerContent, Page: &proto.Page{URL: url}}
}

func playlistState(v int64, as ...proto.Asset) proto.State {
	pl := &proto.Playlist{EpochMS: 1, Assets: as}
	for _, a := range as {
		pl.Items = append(pl.Items, proto.Item{AssetID: a.ID, DurMS: 5000, Fit: proto.FitCover})
	}
	return proto.State{Version: v, Mode: proto.ModePlaylist, Layer: proto.LayerContent, Playlist: pl}
}

func TestConnHelloStateAndClock(t *testing.T) {
	ct := startConn(t, nil, "", nil)
	c := ct.ctrl.accept(t)
	if h := next[proto.Hello](t, c); h.DisplayID != "east" || h.AppliedVersion != 0 {
		t.Errorf("hello %+v", h)
	}
	a := ct.ctrl.add([]byte("pixels"), "png")
	c.send(t, proto.StateMsg{State: playlistState(3, a)})
	ct.screen.waitFor(t, "the playlist", func(f *fakeScreen) bool { return len(f.states) == 1 })
	if !ct.cache.Has(a) {
		t.Error("shown before its asset was cached")
	}
	// The fake controller's clock is 5 s ahead; on loopback the estimate is
	// within a few ms.
	ct.screen.waitFor(t, "a clock sync", func(f *fakeScreen) bool { return f.clock > 4990 && f.clock < 5010 })

	st := next[proto.Status](t, c)
	for st.Version != 3 {
		st = next[proto.Status](t, c)
	}
	if st.Mode != proto.ModePlaylist || st.Errors == nil {
		t.Errorf("status %+v", st)
	}
	ct.conn.ShellEvent(Event{Type: "slide", Idx: 0})
	ct.conn.ShellEvent(Event{Type: "error", Message: "video will not play"})
	for st.ItemID == "" {
		st = next[proto.Status](t, c)
	}
	if st.ItemID != a.ID || len(st.Errors) != 1 || st.Errors[0] != "video will not play" {
		t.Errorf("status %+v", st)
	}
	if st := next[proto.Status](t, c); len(st.Errors) != 0 {
		t.Errorf("errors repeated: %+v", st)
	}

	// Saved for the next start.
	saved, err := ReadStateFile(filepath.Join(ct.dir, "state.json"))
	if err != nil || saved.Version != 3 {
		t.Errorf("saved %+v %v", saved, err)
	}
}

// A page state applies at once, even while an earlier playlist is still
// downloading; the playlist, superseded, is never shown.
func TestConnNewerStateSupersedes(t *testing.T) {
	ctrl := newFakeCtrl(t)
	block := make(chan struct{})
	ctrl.hook = func(name string, n int, w http.ResponseWriter) bool {
		<-block
		return false
	}
	defer close(block)
	ct := startConn(t, ctrl, "", nil)
	c := ctrl.accept(t)
	slow := ctrl.add([]byte("slow"), "jpg")
	c.send(t, proto.StateMsg{State: playlistState(1, slow)})
	// The applier is waiting on the download before the page arrives.
	for deadline := time.Now().Add(5 * time.Second); ctrl.count(slow.FileName()) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the playlist was never fetched")
		}
	}
	c.send(t, proto.StateMsg{State: pageState(2, "https://x.example/")})
	ct.screen.waitFor(t, "the page", func(f *fakeScreen) bool { return len(f.states) == 1 })
	time.Sleep(100 * time.Millisecond)
	ct.screen.mu.Lock()
	defer ct.screen.mu.Unlock()
	if len(ct.screen.states) != 1 || ct.screen.states[0].Mode != proto.ModePage {
		t.Errorf("shown %+v", ct.screen.states)
	}
}

// A state whose download fails keeps the current one up, reports the
// error, and is retried until it succeeds.
func TestConnRetriesFailedAssets(t *testing.T) {
	ctrl := newFakeCtrl(t)
	var mu sync.Mutex
	fail := true
	ctrl.hook = func(name string, n int, w http.ResponseWriter) bool {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			http.Error(w, "down", http.StatusServiceUnavailable)
		}
		return fail
	}
	ct := startConn(t, ctrl, "", nil)
	ct.cache.Attempts = 1
	c := ctrl.accept(t)
	c.send(t, proto.StateMsg{State: pageState(1, "https://x.example/")})
	ct.screen.waitFor(t, "the page", func(f *fakeScreen) bool { return len(f.states) == 1 })
	a := ctrl.add([]byte("later"), "jpg")
	c.send(t, proto.StateMsg{State: playlistState(2, a)})
	st := next[proto.Status](t, c)
	for len(st.Errors) == 0 {
		st = next[proto.Status](t, c)
	}
	if st.Version != 1 || !strings.Contains(st.Errors[0], "HTTP 503") {
		t.Errorf("status while failing %+v", st)
	}
	mu.Lock()
	fail = false
	mu.Unlock()
	ct.screen.waitFor(t, "the playlist", func(f *fakeScreen) bool { return len(f.states) == 2 })
	if ct.screen.last().Version != 2 {
		t.Errorf("shown %+v", ct.screen.last())
	}
}

func TestConnBlankDoesNotWaitLong(t *testing.T) {
	ctrl := newFakeCtrl(t)
	block := make(chan struct{})
	defer close(block)
	ctrl.hook = func(string, int, http.ResponseWriter) bool { <-block; return false }
	ct := startConn(t, ctrl, "", nil)
	c := ctrl.accept(t)
	img := ctrl.add([]byte("slow image"), "jpg")
	start := time.Now()
	c.send(t, proto.StateMsg{State: proto.State{Version: 1, Mode: proto.ModeBlank, Layer: proto.LayerIntervention, BlankAsset: &img}})
	ct.screen.waitFor(t, "the blank", func(f *fakeScreen) bool { return len(f.states) == 1 })
	if d := time.Since(start); d < 150*time.Millisecond || d > 2*time.Second {
		t.Errorf("blank shown after %v, want about BlankWait (200ms)", d)
	}
}

func TestConnPrepareCommit(t *testing.T) {
	ct := startConn(t, nil, "", nil)
	c := ct.ctrl.accept(t)
	a := ct.ctrl.add([]byte("prepared"), "webp")
	c.send(t, proto.Prepare{ID: "s1", State: playlistState(4, a)})
	if r := next[proto.Ready](t, c); r.ID != "s1" {
		t.Errorf("ready %+v", r)
	}
	if !ct.cache.Has(a) {
		t.Error("ready before the asset was cached")
	}
	c.send(t, proto.Commit{ID: "s1", AtMS: 123})
	ct.screen.waitFor(t, "the commit", func(f *fakeScreen) bool {
		got := ct.conn.Applied()
		return len(f.commits) == 1 && got != nil && got.Version == 4
	})

	// A state pushed between a prepare and its commit wins.
	c.send(t, proto.Prepare{ID: "s2", State: pageState(5, "https://old.example/")})
	next[proto.Ready](t, c)
	c.send(t, proto.StateMsg{State: pageState(6, "https://new.example/")})
	ct.screen.waitFor(t, "the newer state", func(f *fakeScreen) bool { return len(f.states) == 1 })
	c.send(t, proto.Commit{ID: "s2", AtMS: 1})
	c.send(t, proto.Commit{ID: "unknown", AtMS: 1})
	time.Sleep(100 * time.Millisecond)
	ct.screen.mu.Lock()
	if len(ct.screen.commits) != 1 {
		t.Errorf("stale commit applied: %v", ct.screen.commits)
	}
	ct.screen.mu.Unlock()
	if got := ct.conn.Applied(); got.Version != 6 {
		t.Errorf("applied %+v", got)
	}
	// An older state on the same connection is ignored.
	c.send(t, proto.StateMsg{State: pageState(5, "https://older.example/")})
	time.Sleep(100 * time.Millisecond)
	if got := ct.conn.Applied(); got.Page.URL != "https://new.example/" {
		t.Errorf("older state applied: %+v", got)
	}
}

// A prepare the player cannot load in time, or while the shell is not
// loaded, gets no ready: the hub falls back to a plain state.
func TestConnPrepareNotReady(t *testing.T) {
	ctrl := newFakeCtrl(t)
	block := make(chan struct{})
	defer close(block)
	ctrl.hook = func(string, int, http.ResponseWriter) bool { <-block; return false }
	ct := startConn(t, ctrl, "", func(c *ConnConfig) { c.PrepareTimeout = 100 * time.Millisecond })
	c := ctrl.accept(t)
	a := ctrl.add([]byte("too slow"), "jpg")
	c.send(t, proto.Prepare{ID: "s1", State: playlistState(1, a)})
	ct.screen.mu.Lock()
	ct.screen.notReady = true
	ct.screen.mu.Unlock()
	c.send(t, proto.Prepare{ID: "s2", State: pageState(2, "https://x.example/")})
	select {
	case m := <-c.in:
		if r, ok := m.(proto.Ready); ok {
			t.Errorf("ready %+v", r)
		}
	case <-time.After(300 * time.Millisecond):
	}
}

func TestConnReconnectsAndResumes(t *testing.T) {
	ctrl := newFakeCtrl(t)
	dir := t.TempDir()
	ct := startConn(t, ctrl, dir, nil)
	c := ctrl.accept(t)
	next[proto.Hello](t, c)
	c.send(t, proto.StateMsg{State: pageState(9, "https://x.example/")})
	ct.screen.waitFor(t, "the page", func(f *fakeScreen) bool { return len(f.states) == 1 })

	// The controller drops the connection; the player comes back and
	// says what it shows.
	c.ws.CloseNow()
	c2 := ctrl.accept(t)
	if h := next[proto.Hello](t, c2); h.AppliedVersion != 9 {
		t.Errorf("hello after reconnect %+v", h)
	}
	// A new controller database: a lower version is still taken on a new
	// connection.
	c2.send(t, proto.StateMsg{State: pageState(2, "https://reset.example/")})
	ct.screen.waitFor(t, "the reset state", func(f *fakeScreen) bool { return len(f.states) == 2 })

	// A restart with the controller refusing everyone resumes from disk.
	ct.shutdown()
	ctrl.refuse.Store(http.StatusServiceUnavailable)
	ct2 := startConn(t, ctrl, dir, nil)
	ct2.screen.waitFor(t, "the resumed state", func(f *fakeScreen) bool { return len(f.states) == 1 })
	if st := ct2.screen.last(); st.Page.URL != "https://reset.example/" {
		t.Errorf("resumed %+v", st)
	}
}

func TestConnBacksOffOnRefusal(t *testing.T) {
	ctrl := newFakeCtrl(t)
	ct := startConn(t, ctrl, "", func(c *ConnConfig) {
		c.Token = "wrong"
		c.BackoffMin, c.BackoffMax = 10*time.Millisecond, 200*time.Millisecond
	})
	time.Sleep(700 * time.Millisecond)
	ct.shutdown()
	// A refused token waits BackoffMax (±20%) between tries: about 4 in
	// 700ms, not the dozens BackoffMin would allow.
	if n := ctrl.upgrades.Load(); n < 2 || n > 6 {
		t.Errorf("%d attempts", n)
	}
}

func TestNewConnChecksConfig(t *testing.T) {
	c, _ := NewCache(t.TempDir(), "http://x", "t", nil, nil)
	defer c.Close()
	for name, cfg := range map[string]ConnConfig{
		"no token":   {Controller: "http://x", DisplayID: "a", Screen: newFakeScreen(), Cache: c},
		"bad scheme": {Controller: "ftp://x", DisplayID: "a", Token: "t", Screen: newFakeScreen(), Cache: c},
		"no host":    {Controller: "http://", DisplayID: "a", Token: "t", Screen: newFakeScreen(), Cache: c},
		"no screen":  {Controller: "http://x", DisplayID: "a", Token: "t", Cache: c},
	} {
		if _, err := NewConn(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
