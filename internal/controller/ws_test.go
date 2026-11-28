package controller

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/the-maldridge/webapp"
	"github.com/the-maldridge/webapp/auth"
	"github.com/the-maldridge/webapp/webapptest"

	"github.com/the-maldridge/playout/internal/controller/modules/ws"
	"github.com/the-maldridge/playout/internal/controller/service"
	"github.com/the-maldridge/playout/internal/fakeplayer"
	"github.com/the-maldridge/playout/internal/proto"
)

// serverTimeout is the http.Server read and write timeout the live tests
// run under. It is far shorter than the tests, so a socket that kept the
// server's deadlines would be cut off part way through.
const serverTimeout = time.Second

// liveApp is the controller served on a real listener, as in production.
type liveApp struct {
	*webapptest.App
	base string
	live *ws.Live
	svc  *service.Service
}

func newLiveApp(t *testing.T) *liveApp {
	t.Helper()
	a := newTestAppWith(t, Config{DataDir: t.TempDir()},
		webapp.WithTimeouts(webapp.Timeouts{ReadHeaderTimeout: serverTimeout, ReadTimeout: serverTimeout, WriteTimeout: serverTimeout}))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- a.ServeListener(ln) }()
	lv, _ := a.Module(ws.Name)
	la := &liveApp{App: a, base: "http://" + ln.Addr().String(), live: lv.(*ws.Live), svc: stateService(t, a)}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		a.Shutdown(ctx)
		<-served
	})
	// Runs before the shutdown above: hijacked sockets are not the
	// server's to close.
	t.Cleanup(la.live.Close)
	return la
}

// fake is a running fake player and the messages it received.
type fake struct {
	p    *fakeplayer.Player
	msgs chan proto.Message
	done chan error
	stop context.CancelFunc
}

func (la *liveApp) start(t *testing.T, id, token string, mod func(*fakeplayer.Config)) *fake {
	t.Helper()
	f := &fake{msgs: make(chan proto.Message, 64), done: make(chan error, 1)}
	cfg := fakeplayer.Config{
		Controller: la.base, DisplayID: id, Token: token,
		StatusInterval: 200 * time.Millisecond, ClockSyncInterval: -1,
		OnMessage: func(m proto.Message) {
			if _, ok := m.(proto.Pong); !ok {
				f.msgs <- m
			}
		},
	}
	if mod != nil {
		mod(&cfg)
	}
	var err error
	if f.p, err = fakeplayer.New(cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	f.stop = cancel
	go func() { f.done <- f.p.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-f.done; f.done <- nil })
	return f
}

func (f *fake) next(t *testing.T) proto.Message {
	t.Helper()
	select {
	case m := <-f.msgs:
		return m
	case err := <-f.done:
		f.done <- err
		t.Fatalf("connection ended: %v", err)
	case <-time.After(8 * time.Second):
		t.Fatal("timed out waiting for a message")
	}
	return nil
}

func (f *fake) state(t *testing.T) proto.State {
	t.Helper()
	m := f.next(t)
	s, ok := m.(proto.StateMsg)
	if !ok {
		t.Fatalf("got %T %+v, want state", m, m)
	}
	return s.State
}

func (f *fake) quiet(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case m := <-f.msgs:
		t.Fatalf("unexpected %T %+v", m, m)
	case <-time.After(d):
	}
}

func (f *fake) ended(t *testing.T) error {
	t.Helper()
	select {
	case err := <-f.done:
		f.done <- err
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("connection did not end")
	}
	return nil
}

func pageOf(s proto.State) string {
	if s.Page == nil {
		return s.Mode
	}
	return s.Page.URL
}

func (la *liveApp) waitOnline(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(la.live.Online()) != n {
		if time.Now().After(deadline) {
			t.Fatalf("online = %+v, want %d", la.live.Online(), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// savePage returns the ID of the saved page showing u, saving it (named
// for the URL) on first use.
func (la *liveApp) savePage(t *testing.T, u string) uint {
	t.Helper()
	ps, err := la.svc.ListPages(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if p.URL == u {
			return p.ID
		}
	}
	p, err := la.svc.CreatePage(t.Context(), service.PageInput{Name: u, URL: u})
	if err != nil {
		t.Fatal(err)
	}
	return p.ID
}

// pageInput is the scope input showing u, saved as a page.
func (la *liveApp) pageInput(t *testing.T, u string) service.ScopeInput {
	t.Helper()
	return service.ScopeInput{Mode: proto.ModePage, PageID: la.savePage(t, u)}
}

// pageForm is the control form's page_id value for u, saved as a page.
func (la *liveApp) pageForm(t *testing.T, u string) []string {
	t.Helper()
	return []string{strconv.FormatUint(uint64(la.savePage(t, u)), 10)}
}

func (la *liveApp) set(t *testing.T, key, page string) {
	t.Helper()
	if _, err := la.svc.SetScope(t.Context(), key, service.LayerContent, la.pageInput(t, page)); err != nil {
		t.Fatal(err)
	}
	if _, err := la.live.PushScope(t.Context(), key); err != nil {
		t.Fatal(err)
	}
}

// TestPhase4Acceptance runs DESIGN.md Phase 4's acceptance list against the
// controller in-process with three fake players.
func TestPhase4Acceptance(t *testing.T) {
	la := newLiveApp(t)
	signInAdmin(t, la.App)
	lobby := createGroup(t, la.App, "Lobby")
	cafe := createGroup(t, la.App, "Cafe")
	tokens := map[string]string{
		"lobby-1": createDisplay(t, la.App, "lobby-1", lobby),
		"lobby-2": createDisplay(t, la.App, "lobby-2", lobby),
		"cafe-1":  createDisplay(t, la.App, "cafe-1", cafe),
	}
	gid := func(s string) uint {
		var id uint
		for _, c := range s {
			id = id*10 + uint(c-'0')
		}
		return id
	}

	top := t // fakes started in subtests must outlive them
	l1 := la.start(t, "lobby-1", tokens["lobby-1"], nil)
	l2 := la.start(t, "lobby-2", tokens["lobby-2"], func(c *fakeplayer.Config) { c.ReadyDelay = 200 * time.Millisecond })
	c1 := la.start(t, "cafe-1", tokens["cafe-1"], func(c *fakeplayer.Config) { c.Silent = true })

	t.Run("a new connection gets exactly one state", func(t *testing.T) {
		for _, f := range []*fake{l1, l2, c1} {
			if st := f.state(t); st.Mode != proto.ModeBlank {
				t.Errorf("initial state %+v", st)
			}
		}
		for _, f := range []*fake{l1, l2, c1} {
			f.quiet(t, 300*time.Millisecond)
		}
		la.waitOnline(t, 3)
	})

	t.Run("the socket outlives the server's read and write timeouts", func(t *testing.T) {
		time.Sleep(serverTimeout + 500*time.Millisecond)
		la.waitOnline(t, 3)
		if sent := la.live.Push("lobby-1"); len(sent) != 1 {
			t.Fatalf("push reached %v", sent)
		}
		l1.state(t)
	})

	t.Run("group scope pushes only to the group; override wins; clear restores", func(t *testing.T) {
		la.set(t, service.GroupScope(gid(lobby)), "https://lobby.example/")
		for _, f := range []*fake{l1, l2} {
			if got := pageOf(f.state(t)); got != "https://lobby.example/" {
				t.Errorf("lobby display shows %s", got)
			}
		}
		c1.quiet(t, 300*time.Millisecond)

		la.set(t, service.DisplayScope("lobby-1"), "https://override.example/")
		if got := pageOf(l1.state(t)); got != "https://override.example/" {
			t.Errorf("override: %s", got)
		}
		l2.quiet(t, 200*time.Millisecond)

		if _, _, err := la.svc.ClearScope(t.Context(), service.DisplayScope("lobby-1"), service.LayerContent); err != nil {
			t.Fatal(err)
		}
		la.live.PushScope(t.Context(), service.DisplayScope("lobby-1"))
		if got := pageOf(l1.state(t)); got != "https://lobby.example/" {
			t.Errorf("after clear: %s", got)
		}
	})

	t.Run("switch commits answering players together and falls back for the silent one", func(t *testing.T) {
		start := time.Now()
		res := la.live.Hub().Switch(t.Context(), []string{"lobby-1", "lobby-2", "cafe-1", "not-connected"}, time.Second)
		if took := time.Since(start); took >= 6*time.Second {
			t.Errorf("Switch took %v", took)
		}
		if strings.Join(res.Committed, ",") != "lobby-1,lobby-2" ||
			strings.Join(res.FellBack, ",") != "cafe-1" ||
			strings.Join(res.Offline, ",") != "not-connected" {
			t.Fatalf("result %+v", res)
		}
		var at []int64
		for _, f := range []*fake{l1, l2} {
			if _, ok := f.next(t).(proto.Prepare); !ok {
				t.Fatal("no prepare")
			}
			c, ok := f.next(t).(proto.Commit)
			if !ok {
				t.Fatal("no commit")
			}
			at = append(at, c.AtMS)
		}
		if at[0] != at[1] {
			t.Errorf("commit times differ: %v", at)
		}
		if _, ok := c1.next(t).(proto.Prepare); !ok {
			t.Fatal("silent player got no prepare")
		}
		c1.state(t)
	})

	t.Run("a second connection for a display replaces the first", func(t *testing.T) {
		l2b := la.start(top, "lobby-2", tokens["lobby-2"], nil)
		l2b.state(t)
		if code := fakeplayer.CloseCode(l2.ended(t)); code != proto.CloseReplaced {
			t.Errorf("replaced connection closed with %d", code)
		}
		la.waitOnline(t, 3)
	})

	t.Run("the dashboard shows who is online", func(t *testing.T) {
		deadline := time.Now().Add(3 * time.Second)
		for {
			body := webapptest.Body(t, la.Get("/"))
			if strings.Contains(body, "3 of 3 online") && strings.Contains(body, "fakeplayer") && strings.Contains(body, ">page<") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("dashboard:\n%s", body)
			}
			time.Sleep(100 * time.Millisecond)
		}
	})

	t.Run("invalid or revoked tokens cannot upgrade", func(t *testing.T) {
		refused := func(token, id string) int {
			t.Helper()
			p, err := fakeplayer.New(fakeplayer.Config{Controller: la.base, DisplayID: id, Token: token})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			err = p.Run(ctx)
			var de *fakeplayer.DialError
			if !errors.As(err, &de) {
				t.Fatalf("token %.8s… for %s was not refused: %v", token, id, err)
			}
			return de.StatusCode
		}
		if code := refused("bogus", "lobby-1"); code != http.StatusUnauthorized {
			t.Errorf("bogus token: %d", code)
		}

		// An administrator's token passes the guard (CORE:ADMIN satisfies
		// every permission) but is not a display. The grant is made in the
		// database: SignIn's groups live only in the session.
		if err := la.Auth.Grant(t.Context(), "admin", auth.CoreAdmin().String()); err != nil {
			t.Fatal(err)
		}
		res, err := la.Auth.NewToken(t.Context(), "admin", "cli", 0)
		if err != nil {
			t.Fatal(err)
		}
		if code := refused(res.Token, "admin"); code != http.StatusForbidden {
			t.Errorf("admin token: %d", code)
		}

		// Replacing a token drops the live socket and refuses the old token.
		resp := la.PostForm("/displays/cafe-1/token", "")
		webapptest.Body(t, resp)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("rotate = %d", resp.StatusCode)
		}
		if code := fakeplayer.CloseCode(c1.ended(t)); code != proto.CloseRevoked {
			t.Errorf("rotated display closed with %d", code)
		}
		if code := refused(tokens["cafe-1"], "cafe-1"); code != http.StatusUnauthorized {
			t.Errorf("old token after rotate: %d", code)
		}

		// Disabling drops the live socket and refuses the token.
		resp = la.PostFormValues("/displays/lobby-1/edit", url.Values{"name": {"Lobby 1"}, "group_ids": {lobby}})
		webapptest.Body(t, resp)
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("disable = %d", resp.StatusCode)
		}
		if code := fakeplayer.CloseCode(l1.ended(t)); code != proto.CloseRevoked {
			t.Errorf("disabled display closed with %d", code)
		}
		if code := refused(tokens["lobby-1"], "lobby-1"); code != http.StatusForbidden {
			t.Errorf("disabled display's token: %d", code)
		}
	})

	t.Run("last seen is recorded", func(t *testing.T) {
		d, err := la.svc.GetDisplay(t.Context(), "lobby-2")
		if err != nil || d.LastSeen == nil {
			t.Errorf("lobby-2 last seen: %+v %v", d, err)
		}
		// The display list formats LastSeen once it is set (pongo2's date
		// filter rejects the *time.Time this used to pass it).
		resp := la.Get("/displays/")
		body := webapptest.Body(t, resp)
		if resp.StatusCode != http.StatusOK || !strings.Contains(body, "<td>"+d.LastSeen.Local().Format("2006-01-02 15:04:05")+"</td>") {
			t.Errorf("display list with seen displays = %d:\n%s", resp.StatusCode, body)
		}
	})
}

// TestDisplayEditPushes checks that changing a display's groups sends it its
// new state at once.
func TestDisplayEditPushes(t *testing.T) {
	la := newLiveApp(t)
	signInAdmin(t, la.App)
	lobby := createGroup(t, la.App, "Lobby")
	token := createDisplay(t, la.App, "east")
	f := la.start(t, "east", token, nil)
	f.state(t)

	var gid uint
	for _, c := range lobby {
		gid = gid*10 + uint(c-'0')
	}
	if _, err := la.svc.SetScope(t.Context(), service.GroupScope(gid), service.LayerContent, la.pageInput(t, "https://lobby.example/")); err != nil {
		t.Fatal(err)
	}
	resp := la.PostFormValues("/displays/east/edit", url.Values{"name": {"East"}, "group_ids": {lobby}, "enabled": {"true"}})
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("edit = %d", resp.StatusCode)
	}
	if got := pageOf(f.state(t)); got != "https://lobby.example/" {
		t.Errorf("after joining Lobby: %s", got)
	}
}

// TestWSNeedsDisplayToken checks the endpoint's refusals without a
// listener: an admin session is not a display.
func TestWSNeedsDisplayToken(t *testing.T) {
	a := newTestApp(t)
	resp := a.Get(ws.Path)
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("anonymous = %d", resp.StatusCode)
	}
	signInAdmin(t, a)
	resp = a.Get(ws.Path)
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("admin session = %d, want 403", resp.StatusCode)
	}
}
