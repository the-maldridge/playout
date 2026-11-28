package hub_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/the-maldridge/playout/internal/controller/hub"
	"github.com/the-maldridge/playout/internal/fakeplayer"
	"github.com/the-maldridge/playout/internal/proto"
)

// world is a hub behind a test server. The server takes the display ID
// from the "id" query parameter: authentication is the caller's job, not
// the hub's.
type world struct {
	t   *testing.T
	hub *hub.Hub
	srv *httptest.Server

	mu       sync.Mutex
	versions map[string]int64 // what the resolver returns, per display
	served   chan error
}

func newWorld(t *testing.T, opts ...hub.Option) *world {
	t.Helper()
	w := &world{t: t, versions: map[string]int64{}, served: make(chan error, 16)}
	resolve := func(_ context.Context, id string) (proto.State, error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		v, ok := w.versions[id]
		if !ok {
			return proto.State{}, errors.New("unknown display")
		}
		return proto.State{Version: v, Mode: proto.ModeBlank, FadeMS: proto.DefaultFadeMS}, nil
	}
	w.hub = hub.New(resolve, opts...)
	w.srv = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(rw, r, nil)
		if err != nil {
			return
		}
		w.served <- w.hub.Serve(r.Context(), r.URL.Query().Get("id"), r.RemoteAddr, c)
	}))
	t.Cleanup(func() {
		w.hub.Close()
		w.srv.Close()
	})
	return w
}

func (w *world) setVersion(id string, v int64) {
	w.mu.Lock()
	w.versions[id] = v
	w.mu.Unlock()
}

// player is a running fake player and everything it received.
type player struct {
	p      *fakeplayer.Player
	msgs   chan proto.Message
	done   chan error
	cancel context.CancelFunc
}

// connect starts a fake player for id, authenticated as as.
func (w *world) connect(id, as string, mod func(*fakeplayer.Config)) *player {
	w.t.Helper()
	pl := &player{msgs: make(chan proto.Message, 64), done: make(chan error, 1)}
	cfg := fakeplayer.Config{
		Controller:        w.srv.URL + "/?id=" + as,
		DisplayID:         id,
		Token:             "unused",
		StatusInterval:    -1,
		ClockSyncInterval: -1,
		OnMessage:         func(m proto.Message) { pl.msgs <- m },
	}
	if mod != nil {
		mod(&cfg)
	}
	var err error
	pl.p, err = fakeplayer.New(cfg)
	if err != nil {
		w.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	pl.cancel = cancel
	go func() { pl.done <- pl.p.Run(ctx) }()
	w.t.Cleanup(func() { cancel(); <-pl.done })
	return pl
}

func (pl *player) next(t *testing.T) proto.Message {
	t.Helper()
	select {
	case m := <-pl.msgs:
		return m
	case err := <-pl.done:
		pl.done <- err
		t.Fatalf("connection ended while waiting for a message: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a message")
	}
	return nil
}

func (pl *player) quiet(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case m := <-pl.msgs:
		t.Fatalf("unexpected %T %+v", m, m)
	case <-time.After(d):
	}
}

func (pl *player) state(t *testing.T) proto.State {
	t.Helper()
	m := pl.next(t)
	s, ok := m.(proto.StateMsg)
	if !ok {
		t.Fatalf("got %T %+v, want state", m, m)
	}
	return s.State
}

func (pl *player) ended(t *testing.T) error {
	t.Helper()
	select {
	case err := <-pl.done:
		pl.done <- err
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("connection did not end")
	}
	return nil
}

func waitOnline(t *testing.T, h *hub.Hub, n int) []hub.DisplayStatus {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		on := h.Online()
		if len(on) == n {
			return on
		}
		if time.Now().After(deadline) {
			t.Fatalf("online = %+v, want %d", on, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestConnectGetsExactlyOneState(t *testing.T) {
	w := newWorld(t)
	w.setVersion("a", 7)
	pl := w.connect("a", "a", func(c *fakeplayer.Config) { c.PlayerVersion = "test/1" })
	if st := pl.state(t); st.Version != 7 {
		t.Errorf("version %d, want 7", st.Version)
	}
	pl.quiet(t, 300*time.Millisecond)
	on := waitOnline(t, w.hub, 1)
	if on[0].ID != "a" || on[0].PlayerVersion != "test/1" || on[0].ConnectedAt.IsZero() {
		t.Errorf("online %+v", on[0])
	}
}

func TestPushReachesOnlyTargets(t *testing.T) {
	w := newWorld(t)
	for _, id := range []string{"a", "b", "c"} {
		w.setVersion(id, 1)
	}
	a, b, c := w.connect("a", "a", nil), w.connect("b", "b", nil), w.connect("c", "c", nil)
	for _, p := range []*player{a, b, c} {
		p.state(t)
	}
	waitOnline(t, w.hub, 3)

	w.setVersion("a", 2)
	w.setVersion("b", 2)
	sent := w.hub.Push("a", "b", "offline", "a")
	if len(sent) != 2 || sent[0] != "a" || sent[1] != "b" {
		t.Errorf("sent to %v", sent)
	}
	if st := a.state(t); st.Version != 2 {
		t.Errorf("a got v%d", st.Version)
	}
	if st := b.state(t); st.Version != 2 {
		t.Errorf("b got v%d", st.Version)
	}
	c.quiet(t, 300*time.Millisecond)
}

func TestSwitch(t *testing.T) {
	w := newWorld(t, hub.WithReadyTimeout(700*time.Millisecond))
	for _, id := range []string{"a", "b", "silent", "gone"} {
		w.setVersion(id, 3)
	}
	a := w.connect("a", "a", nil)
	b := w.connect("b", "b", func(c *fakeplayer.Config) { c.ReadyDelay = 100 * time.Millisecond })
	s := w.connect("silent", "silent", func(c *fakeplayer.Config) { c.Silent = true })
	for _, p := range []*player{a, b, s} {
		p.state(t)
	}
	waitOnline(t, w.hub, 3)

	start := time.Now()
	res := w.hub.Switch(context.Background(), []string{"a", "b", "silent", "gone"}, 500*time.Millisecond)
	took := time.Since(start)
	if took > 2*time.Second {
		t.Errorf("Switch took %v", took)
	}
	if got := res.Committed; len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Errorf("committed %v", got)
	}
	if len(res.FellBack) != 1 || res.FellBack[0] != "silent" || len(res.Offline) != 1 || res.Offline[0] != "gone" {
		t.Errorf("result %+v", res)
	}

	var atMS []int64
	for _, p := range []*player{a, b} {
		prep, ok := p.next(t).(proto.Prepare)
		if !ok || prep.ID != res.ID || prep.State.Version != 3 {
			t.Fatalf("want prepare %s, got %+v", res.ID, prep)
		}
		c, ok := p.next(t).(proto.Commit)
		if !ok || c.ID != res.ID {
			t.Fatalf("want commit, got %+v", c)
		}
		atMS = append(atMS, c.AtMS)
	}
	if atMS[0] != atMS[1] || atMS[0] != res.AtMS {
		t.Errorf("commit times differ: %v vs %d", atMS, res.AtMS)
	}
	if _, ok := s.next(t).(proto.Prepare); !ok {
		t.Fatal("silent player was not sent prepare")
	}
	if st := s.state(t); st.Version != 3 {
		t.Errorf("silent fallback state v%d", st.Version)
	}
	a.quiet(t, 200*time.Millisecond)

	// The committed players apply the prepared state at the commit time.
	deadline := time.Now().Add(3 * time.Second)
	for a.p.State() == nil || a.p.State().Version != 3 {
		if time.Now().After(deadline) {
			t.Fatal("committed state never applied")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSecondConnectionReplacesFirst(t *testing.T) {
	w := newWorld(t)
	w.setVersion("a", 1)
	first := w.connect("a", "a", nil)
	first.state(t)
	second := w.connect("a", "a", nil)
	second.state(t)
	if code := fakeplayer.CloseCode(first.ended(t)); code != proto.CloseReplaced {
		t.Errorf("first closed with %d, want %d", code, proto.CloseReplaced)
	}
	waitOnline(t, w.hub, 1)
	// The replaced connection's cleanup must not unregister the new one.
	time.Sleep(100 * time.Millisecond)
	if sent := w.hub.Push("a"); len(sent) != 1 {
		t.Fatal("new connection was unregistered")
	}
	second.state(t)
}

func TestHelloMustMatchAuthenticatedDisplay(t *testing.T) {
	w := newWorld(t)
	w.setVersion("a", 1)
	pl := w.connect("someone-else", "a", nil)
	if code := fakeplayer.CloseCode(pl.ended(t)); code != proto.CloseBadHello {
		t.Errorf("closed with %d, want %d", code, proto.CloseBadHello)
	}
	if on := w.hub.Online(); len(on) != 0 {
		t.Errorf("online %+v", on)
	}
}

func TestPingPongStatusAndSeen(t *testing.T) {
	server := time.UnixMilli(1_700_000_000_000)
	var mu sync.Mutex
	var seen []string
	w := newWorld(t,
		hub.WithClock(func() time.Time { return server }),
		hub.WithSeen(func(id string, _ time.Time) { mu.Lock(); seen = append(seen, id); mu.Unlock() }),
	)
	w.setVersion("a", 4)
	pl := w.connect("a", "a", func(c *fakeplayer.Config) {
		c.ClockSyncInterval = time.Hour // one ping at connect
		c.StatusInterval = 50 * time.Millisecond
	})
	var gotPong bool
	for i := 0; i < 3 && !gotPong; i++ {
		if p, ok := pl.next(t).(proto.Pong); ok {
			gotPong = true
			if p.ServerMS != server.UnixMilli() || p.T == 0 {
				t.Errorf("pong %+v", p)
			}
		}
	}
	if !gotPong {
		t.Fatal("no pong")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		on := w.hub.Online()
		if len(on) == 1 && on[0].Status != nil && on[0].AppliedVersion == 4 && on[0].Status.Mode == proto.ModeBlank {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("status never arrived: %+v", on)
		}
		time.Sleep(20 * time.Millisecond)
	}
	st := w.hub.Online()[0]
	if !st.StatusAt.Equal(server) {
		t.Errorf("status at %v, want the hub clock's %v", st.StatusAt, server)
	}
	if !st.Reporting(server.Add(hub.StatusStale-time.Second)) || st.Reporting(server.Add(hub.StatusStale)) {
		t.Errorf("reporting is not cut off at %v after the last status", hub.StatusStale)
	}
	pl.cancel()
	pl.ended(t)
	waitOnline(t, w.hub, 0)
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(seen) < 2 {
		t.Errorf("seen called %d times, want connect and disconnect at least", len(seen))
	}
}

func TestDisconnectAndClose(t *testing.T) {
	w := newWorld(t)
	w.setVersion("a", 1)
	w.setVersion("b", 1)
	a := w.connect("a", "a", nil)
	b := w.connect("b", "b", nil)
	a.state(t)
	b.state(t)
	waitOnline(t, w.hub, 2)

	if !w.hub.Disconnect("a", proto.CloseRevoked, "revoked") {
		t.Fatal("a was not connected")
	}
	if code := fakeplayer.CloseCode(a.ended(t)); code != proto.CloseRevoked {
		t.Errorf("a closed with %d", code)
	}
	if w.hub.Disconnect("nobody", proto.CloseRevoked, "") {
		t.Error("disconnected a display that was not connected")
	}

	done := make(chan struct{})
	go func() { w.hub.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return")
	}
	if code := fakeplayer.CloseCode(b.ended(t)); code != int(websocket.StatusGoingAway) {
		t.Errorf("b closed with %d, want going away", code)
	}
	if on := w.hub.Online(); len(on) != 0 {
		t.Errorf("online after Close: %+v", on)
	}
}

// A display that connected but has never sent a status is reporting until
// StatusStale after it connected.
func TestReportingBeforeFirstStatus(t *testing.T) {
	at := time.UnixMilli(1_700_000_000_000)
	s := hub.DisplayStatus{ConnectedAt: at}
	if !s.Reporting(at.Add(hub.StatusStale/2)) || s.Reporting(at.Add(hub.StatusStale+time.Second)) {
		t.Error("a new connection's grace period is wrong")
	}
	s.StatusAt = at.Add(time.Minute)
	if !s.Reporting(at.Add(time.Minute + hub.StatusStale/2)) {
		t.Error("a status does not renew reporting")
	}
}
