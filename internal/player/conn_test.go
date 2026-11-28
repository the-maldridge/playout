package player

import (
	"context"
	"errors"
	"math/rand/v2"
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
	preps    []proto.State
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
	if !notReady {
		f.preps = append(f.preps, st)
	}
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

// fakeWeb answers the page checks: every page loads, except hosts set to
// fail ("down": a connection error, "deny": X-Frame-Options, "404").
type fakeWeb struct {
	mu    sync.Mutex
	hosts map[string]string
}

func (w *fakeWeb) set(host, how string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.hosts == nil {
		w.hosts = map[string]string{}
	}
	w.hosts[host] = how
}

func (w *fakeWeb) RoundTrip(r *http.Request) (*http.Response, error) {
	w.mu.Lock()
	how := w.hosts[r.URL.Hostname()]
	w.mu.Unlock()
	resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: http.NoBody, Request: r}
	switch how {
	case "down":
		return nil, errors.New("connection refused")
	case "deny":
		resp.Header.Set("X-Frame-Options", "DENY")
	case "404":
		resp.StatusCode = 404
	}
	return resp, nil
}

type connTest struct {
	web    *fakeWeb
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
	web := &fakeWeb{}
	cfg := ConnConfig{
		PageClient: &http.Client{Transport: web},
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
	ct := &connTest{web: web, ctrl: ctrl, screen: screen, conn: conn, cache: cache, dir: dir, stop: cancel, done: make(chan struct{})}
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

// Content whose download fails shows the fallback graphic and says why,
// and is retried until it can be shown (NOTES, Phase 6 failure rules).
func TestConnContentFailsToFallback(t *testing.T) {
	ctrl := newFakeCtrl(t)
	var mu sync.Mutex
	fail := true
	ctrl.hook = func(name string, n int, w http.ResponseWriter) bool {
		mu.Lock()
		defer mu.Unlock()
		if fail && !strings.HasPrefix(name, fallbackID) {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return true
		}
		return false
	}
	ct := startConn(t, ctrl, "", nil)
	ct.cache.Attempts = 1
	c := ctrl.accept(t)
	fb := ctrl.add([]byte("fallback graphic"), "png")
	a := ctrl.add([]byte("later"), "jpg")
	st := playlistState(2, a)
	st.Fallback = &fb
	c.send(t, proto.StateMsg{State: st})
	ct.screen.waitFor(t, "the fallback", func(f *fakeScreen) bool { return len(f.states) == 1 })
	if got := ct.screen.last(); got.Layer != proto.LayerFallback || got.Mode != proto.ModeBlank ||
		got.BlankAsset == nil || got.BlankAsset.ID != fb.ID || got.Version != 2 {
		t.Errorf("shown %+v", got)
	}
	s := statusUntil(t, c, "a failure", func(s proto.Status) bool { return s.Failed != "" })
	if s.Version != 2 || s.Layer != proto.LayerFallback || !strings.Contains(s.Failed, "content playlist: download") ||
		!strings.Contains(s.Failed, "HTTP 503") {
		t.Errorf("status while failing %+v", s)
	}
	mu.Lock()
	fail = false
	mu.Unlock()
	ct.screen.waitFor(t, "the playlist", func(f *fakeScreen) bool {
		return f.states[len(f.states)-1].Mode == proto.ModePlaylist
	})
	statusUntil(t, c, "recovery", func(s proto.Status) bool { return s.Failed == "" && s.Layer == proto.LayerContent })
}

// statusUntil returns the first status that satisfies cond.
func statusUntil(t *testing.T, c *ctrlConn, what string, cond func(proto.Status) bool) proto.Status {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s := next[proto.Status](t, c); cond(s) {
			return s
		}
	}
	t.Fatalf("no status with %s", what)
	return proto.Status{}
}

// intervention is a page intervention over a playlist, with a fallback.
func intervention(v int64, url string, navigate bool, content *proto.State, fb *proto.Asset) proto.State {
	st := proto.State{Version: v, Mode: proto.ModePage, Layer: proto.LayerIntervention,
		Page: &proto.Page{URL: url, Navigate: navigate}, Fallback: fb}
	if content != nil {
		c := *content
		c.Version, c.Fallback = 0, nil
		st.Content = &c
	}
	return st
}

// An intervention that cannot be shown shows the content it covers, on
// its own epoch, and is retried until it can.
func TestConnInterventionFallsBackToContent(t *testing.T) {
	ct := startConn(t, nil, "", nil)
	c := ct.ctrl.accept(t)
	a := ct.ctrl.add([]byte("slide"), "jpg")
	content := playlistState(0, a)
	content.Playlist.EpochMS = 777
	ct.web.set("down.example", "down")
	c.send(t, proto.StateMsg{State: intervention(5, "https://down.example/", false, &content, nil)})
	ct.screen.waitFor(t, "the content", func(f *fakeScreen) bool { return len(f.states) == 1 })
	got := ct.screen.last()
	if got.Layer != proto.LayerContent || got.Mode != proto.ModePlaylist || got.Playlist.EpochMS != 777 || got.Version != 5 {
		t.Errorf("shown %+v", got)
	}
	if err := got.Validate(); err != nil {
		t.Errorf("the content level is not a valid state: %v", err)
	}
	s := statusUntil(t, c, "the failure", func(s proto.Status) bool { return s.Failed != "" })
	if s.Version != 5 || s.Layer != proto.LayerContent || s.Mode != proto.ModePlaylist ||
		!strings.Contains(s.Failed, "intervention page https://down.example/: ") {
		t.Errorf("status %+v", s)
	}
	if ap := ct.conn.Applied(); ap == nil || ap.Layer != proto.LayerIntervention {
		t.Errorf("applied %+v: the controller's state is still the intervention", ap)
	}

	// The site comes back: the retry shows it.
	ct.web.set("down.example", "")
	ct.screen.waitFor(t, "the page", func(f *fakeScreen) bool {
		return f.states[len(f.states)-1].Mode == proto.ModePage
	})
	statusUntil(t, c, "recovery", func(s proto.Status) bool { return s.Failed == "" && s.Layer == proto.LayerIntervention })
}

func TestConnFailureChain(t *testing.T) {
	ct := startConn(t, nil, "", nil)
	c := ct.ctrl.accept(t)
	fb := ct.ctrl.add([]byte("graphic"), "png")
	dash := pageState(0, "https://dash.example/")
	ct.web.set("news.example", "deny")
	ct.web.set("dash.example", "404")

	// A framed page that refuses framing, over a dashboard that is gone:
	// both fail, and the fallback graphic shows.
	c.send(t, proto.StateMsg{State: intervention(3, "https://news.example/", false, &dash, &fb)})
	ct.screen.waitFor(t, "the fallback", func(f *fakeScreen) bool { return len(f.states) == 1 })
	if got := ct.screen.last(); got.Layer != proto.LayerFallback || got.BlankAsset == nil || got.BlankAsset.ID != fb.ID {
		t.Errorf("shown %+v", got)
	}
	s := statusUntil(t, c, "the failure", func(s proto.Status) bool { return s.Failed != "" })
	if !strings.Contains(s.Failed, "refuses to be shown in a frame") || !strings.Contains(s.Failed, "HTTP 404") {
		t.Errorf("failed %q", s.Failed)
	}

	// With full navigation, framing does not matter.
	c.send(t, proto.StateMsg{State: intervention(4, "https://news.example/", true, &dash, &fb)})
	ct.screen.waitFor(t, "the navigated page", func(f *fakeScreen) bool {
		return f.states[len(f.states)-1].Mode == proto.ModePage
	})

	// No content under an intervention: straight to the fallback.
	ct.web.set("gone.example", "down")
	c.send(t, proto.StateMsg{State: intervention(5, "https://gone.example/", false, nil, &fb)})
	ct.screen.waitFor(t, "the fallback again", func(f *fakeScreen) bool {
		return f.states[len(f.states)-1].Layer == proto.LayerFallback && f.states[len(f.states)-1].Version == 5
	})
}

// A failure the shell sees moves the display down one level at a time.
func TestConnShellFailure(t *testing.T) {
	ct := startConn(t, nil, "", func(c *ConnConfig) { c.RetryWait = time.Hour })
	c := ct.ctrl.accept(t)
	dash := pageState(0, "https://dash.example/")
	c.send(t, proto.StateMsg{State: intervention(8, "https://news.example/", false, &dash, nil)})
	ct.screen.waitFor(t, "the intervention", func(f *fakeScreen) bool { return len(f.states) == 1 })

	ct.conn.ShellEvent(Event{Type: "failed", Version: 7, Layer: proto.LayerIntervention, Message: "old news"})
	ct.conn.ShellEvent(Event{Type: "failed", Version: 8, Layer: proto.LayerContent, Message: "not on screen"})
	time.Sleep(50 * time.Millisecond)
	ct.screen.mu.Lock()
	if n := len(ct.screen.states); n != 1 {
		t.Errorf("a failure of something not on screen changed it: %d states", n)
	}
	ct.screen.mu.Unlock()

	ct.conn.ShellEvent(Event{Type: "failed", Version: 8, Layer: proto.LayerIntervention, Message: "the page did not load"})
	ct.screen.waitFor(t, "the content", func(f *fakeScreen) bool { return len(f.states) == 2 })
	if got := ct.screen.last(); got.Layer != proto.LayerContent || got.Page.URL != "https://dash.example/" {
		t.Errorf("shown %+v", got)
	}
	ct.conn.ShellEvent(Event{Type: "failed", Version: 8, Layer: proto.LayerContent, Message: "this too"})
	ct.screen.waitFor(t, "the fallback", func(f *fakeScreen) bool { return len(f.states) == 3 })
	if got := ct.screen.last(); got.Layer != proto.LayerFallback || got.BlankAsset != nil {
		t.Errorf("shown %+v", got)
	}
	s := statusUntil(t, c, "both failures", func(s proto.Status) bool { return strings.Contains(s.Failed, "this too") })
	if !strings.Contains(s.Failed, "intervention page https://news.example/: the page did not load") {
		t.Errorf("failed %q", s.Failed)
	}
	// The fallback has nothing below it.
	ct.conn.ShellEvent(Event{Type: "failed", Version: 8, Layer: proto.LayerFallback, Message: "black"})
	time.Sleep(50 * time.Millisecond)
	ct.screen.mu.Lock()
	if n := len(ct.screen.states); n != 3 {
		t.Errorf("states %d", n)
	}
	ct.screen.mu.Unlock()
}

// A takeover whose page is down is prepared as the content it covers, so
// the switch still commits on time and nothing visibly changes.
func TestConnPrepareFallsBack(t *testing.T) {
	ct := startConn(t, nil, "", nil)
	c := ct.ctrl.accept(t)
	dash := pageState(0, "https://dash.example/")
	ct.web.set("down.example", "down")
	c.send(t, proto.Prepare{ID: "s1", State: intervention(2, "https://down.example/", false, &dash, nil)})
	if r := next[proto.Ready](t, c); r.ID != "s1" {
		t.Fatalf("ready %+v", r)
	}
	ct.screen.mu.Lock()
	prep := ct.screen.preps[len(ct.screen.preps)-1]
	ct.screen.mu.Unlock()
	if prep.Layer != proto.LayerContent || prep.Page.URL != "https://dash.example/" {
		t.Errorf("prepared %+v", prep)
	}
	c.send(t, proto.Commit{ID: "s1", AtMS: 1})
	s := statusUntil(t, c, "the failure", func(s proto.Status) bool { return s.Failed != "" })
	if s.Version != 2 || s.Layer != proto.LayerContent {
		t.Errorf("status %+v", s)
	}
}

// fallbackID prefixes the file name the fallback graphic is stored under
// in TestConnContentFailsToFallback.
var fallbackID = hexSHA([]byte("fallback graphic"))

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

func TestReconnectJitter(t *testing.T) {
	for _, tc := range []struct {
		r    float64
		want time.Duration
	}{{0, 800 * time.Millisecond}, {0.5, time.Second}, {0.999, 1199600 * time.Microsecond}} {
		if got := jittered(time.Second, tc.r); got != tc.want {
			t.Errorf("jittered(1s, %v) = %v, want %v", tc.r, got, tc.want)
		}
	}
	// Ten displays reconnecting after the same failure spread out.
	seen := map[time.Duration]bool{}
	for range 10 {
		w := jittered(15*time.Second, rand.Float64())
		if w < 12*time.Second || w >= 18*time.Second {
			t.Errorf("wait %v outside 15 s ±20%%", w)
		}
		seen[w.Round(10*time.Millisecond)] = true
	}
	if len(seen) < 5 {
		t.Errorf("10 waits gave only %d distinct values", len(seen))
	}
}
