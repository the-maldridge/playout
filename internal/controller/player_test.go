package controller

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/the-maldridge/playout/internal/controller/service"
	"github.com/the-maldridge/playout/internal/player"
	"github.com/the-maldridge/playout/internal/proto"
)

// shell stands in for the player's page: it records what it is asked to
// show and answers prepare with ready, as the shell does.
type shell struct {
	conn *player.Conn

	mu      sync.Mutex
	states  []proto.State
	commits map[string]int64 // prepare ID -> at_ms
	clocked bool
}

func (s *shell) SetState(st proto.State) { s.mu.Lock(); s.states = append(s.states, st); s.mu.Unlock() }
func (s *shell) SetClock(int64)          { s.mu.Lock(); s.clocked = true; s.mu.Unlock() }
func (s *shell) Prepare(id string, st proto.State) bool {
	go s.conn.ShellEvent(player.Event{Type: "ready", ID: id})
	return true
}
func (s *shell) Commit(id string, atMS int64) bool {
	s.mu.Lock()
	s.commits[id] = atMS
	s.mu.Unlock()
	return true
}

// realPlayer is the player's connection and cache, without a window.
type realPlayer struct {
	*shell
	cache *player.Cache
	dir   string
}

func (la *liveApp) player(t *testing.T, id, token string) *realPlayer {
	t.Helper()
	dir := t.TempDir()
	cache, err := player.NewCache(filepath.Join(dir, "assets"), la.base, token, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cache.Close)
	sh := &shell{commits: map[string]int64{}}
	conn, err := player.NewConn(player.ConnConfig{
		Controller: la.base, DisplayID: id, Token: token, PlayerVersion: "test",
		Screen: sh, Cache: cache, StatePath: filepath.Join(dir, "state.json"),
		StatusInterval: 100 * time.Millisecond, ClockSpacing: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	sh.conn = conn
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn.Run(ctx)
	}()
	// Before the live app's cleanups, which run later (LIFO).
	t.Cleanup(func() { cancel(); <-done })
	return &realPlayer{shell: sh, cache: cache, dir: dir}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// TestPlayerAgainstController runs the player's connection and cache
// against the real controller: the Phase 8 acceptance flow, with a stand-in
// for the page.
func TestPlayerAgainstController(t *testing.T) {
	la := newLiveApp(t)
	signInAdmin(t, la.App)
	lobby := createGroup(t, la.App, "Lobby")
	p1 := la.player(t, "lobby-1", createDisplay(t, la.App, "lobby-1", lobby))
	p2 := la.player(t, "lobby-2", createDisplay(t, la.App, "lobby-2", lobby))
	la.waitOnline(t, 2)

	a, b := testJPEG(t, 9, 9, 31), testJPEG(t, 11, 7, 32)
	uploadFiles(t, la.App, upload{"a.jpg", a}, upload{"b.jpg", b})
	library(t, la.App).Wait()
	media := assets(t, la.App)
	pl, err := la.svc.CreatePlaylist(t.Context(), "Loop")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"a.jpg", "b.jpg"} {
		if _, err := la.svc.AddItem(t.Context(), pl.ID, media[n].ID, 0, ""); err != nil {
			t.Fatal(err)
		}
	}

	la.control(t, url.Values{"target": {"group:" + lobby}, "layer": {"content"}, "action": {"playlist"},
		"playlist_id": {strconv.Itoa(int(pl.ID))}})

	// Both downloaded, verified, prepared, and committed at one time.
	var at int64
	for i, p := range []*realPlayer{p1, p2} {
		p.mu.Lock()
		n := len(p.commits)
		for _, ms := range p.commits {
			if at == 0 {
				at = ms
			}
			if ms != at {
				t.Errorf("player %d commits at %d, the other at %d", i+1, ms, at)
			}
		}
		p.mu.Unlock()
		if n != 1 {
			t.Fatalf("player %d: %d commits", i+1, n)
		}
		for name, data := range map[string][]byte{"a": a, "b": b} {
			got, err := os.ReadFile(filepath.Join(p.cache.Dir(), hexSum(data)+".jpg"))
			if err != nil || string(got) != string(data) {
				t.Errorf("player %d: asset %s cached wrongly: %v", i+1, name, err)
			}
		}
	}

	// The status reports reach the dashboard's view of the displays, and
	// the clock was synced.
	eventually(t, "status with the playlist", func() bool {
		on := la.live.Hub().Online()
		if len(on) != 2 {
			return false
		}
		for _, d := range on {
			if d.Status == nil || d.Status.Mode != proto.ModePlaylist || d.AppliedVersion == 0 {
				return false
			}
		}
		return true
	})
	eventually(t, "a clock sync", func() bool {
		p1.mu.Lock()
		defer p1.mu.Unlock()
		return p1.clocked
	})

	// The committed state was saved for a restart without the controller.
	saved, err := player.ReadStateFile(filepath.Join(p1.dir, "state.json"))
	if err != nil || saved.Mode != proto.ModePlaylist || len(saved.Playlist.Items) != 2 {
		t.Errorf("saved %+v %v", saved, err)
	}

	// A plain push of a page (an edit the hub pushes without a switch)
	// reaches the screen.
	if _, err := la.svc.SetScope(t.Context(), "display:lobby-1", service.LayerIntervention,
		service.ScopeInput{Mode: proto.ModePage, PageURL: "https://news.example/"}); err != nil {
		t.Fatal(err)
	}
	la.live.Push("lobby-1")
	eventually(t, "the pushed page", func() bool {
		p1.mu.Lock()
		defer p1.mu.Unlock()
		n := len(p1.states)
		return n > 0 && p1.states[n-1].Mode == proto.ModePage && p1.states[n-1].Page.URL == "https://news.example/"
	})
}
