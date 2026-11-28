package player

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/the-maldridge/playout/internal/proto"
)

func TestClockKeepsLowestRTT(t *testing.T) {
	if s, ok := NewSample(1000, 6010, 1020); !ok || s.RTT != 20 || s.Offset != 5000 {
		t.Errorf("sample %+v %v", s, ok)
	}
	if _, ok := NewSample(1000, 6010, 990); ok {
		t.Error("a reply before its ping was accepted")
	}
	var c Clock
	if off, synced := c.Offset(); off != 0 || synced {
		t.Errorf("before a round: %d %v", off, synced)
	}
	c.Add(Sample{RTT: 1, Offset: 99}) // outside a round
	c.Begin()
	for _, s := range []Sample{{RTT: 40, Offset: 5030}, {RTT: 4, Offset: 5001}, {RTT: 90, Offset: 4950}} {
		c.Add(s)
	}
	if best, ok := c.End(); !ok || best.Offset != 5001 {
		t.Errorf("best %+v", best)
	}
	c.Begin()
	if _, ok := c.End(); ok {
		t.Error("an empty round produced a sample")
	}
	if off, synced := c.Offset(); off != 5001 || !synced {
		t.Errorf("offset after an empty round: %d %v", off, synced)
	}
}

// mediaServer serves assets like the controller's /media/<file>, with a
// hook to misbehave.
type mediaServer struct {
	*httptest.Server
	token string

	mu     sync.Mutex
	files  map[string][]byte                                    // by file name
	hook   func(name string, n int, w http.ResponseWriter) bool // n is the request count for name; true if handled
	counts map[string]int
	pre    func(w http.ResponseWriter, r *http.Request) bool // runs first; true if it handled the request
	active atomic.Int32
	peak   atomic.Int32
	delay  time.Duration
}

func newMediaServer(t *testing.T) *mediaServer {
	m := &mediaServer{token: "tok", files: map[string][]byte{}, counts: map[string]int{}}
	m.Server = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.Close)
	return m
}

func (m *mediaServer) serve(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	pre := m.pre
	m.mu.Unlock()
	if pre != nil && pre(w, r) {
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+m.token {
		http.Error(w, "no", http.StatusUnauthorized)
		return
	}
	name, ok := strings.CutPrefix(r.URL.Path, "/media/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	n := m.active.Add(1)
	defer m.active.Add(-1)
	for {
		p := m.peak.Load()
		if n <= p || m.peak.CompareAndSwap(p, n) {
			break
		}
	}
	m.mu.Lock()
	m.counts[name]++
	count, data, hook, delay := m.counts[name], m.files[name], m.hook, m.delay
	m.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}
	if hook != nil && hook(name, count, w) {
		return
	}
	if data == nil {
		http.NotFound(w, r)
		return
	}
	w.Write(data)
}

func (m *mediaServer) count(name string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.counts[name]
}

// add publishes data as an asset and returns it.
func (m *mediaServer) add(data []byte, ext string) proto.Asset {
	sum := sha256.Sum256(data)
	a := proto.Asset{ID: hex.EncodeToString(sum[:]), Kind: proto.KindImage, Ext: ext, Bytes: int64(len(data))}
	if ext == "mp4" {
		a.Kind = proto.KindVideo
	}
	m.mu.Lock()
	m.files[a.FileName()] = data
	m.mu.Unlock()
	return a
}

func hexSHA(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func newTestCache(t *testing.T, m *mediaServer) *Cache {
	t.Helper()
	c, err := NewCache(filepath.Join(t.TempDir(), "assets"), m.URL, m.token, nil, testLog(t))
	if err != nil {
		t.Fatal(err)
	}
	c.RetryWait = 10 * time.Millisecond
	t.Cleanup(c.Close)
	return c
}

func TestCacheDownloadsAndVerifies(t *testing.T) {
	m := newMediaServer(t)
	c := newTestCache(t, m)
	a := m.add([]byte("image one"), "jpg")
	b := m.add([]byte("video two"), "mp4")
	if err := c.Fetch(t.Context(), []proto.Asset{a, b, a}); err != nil {
		t.Fatal(err)
	}
	for _, x := range []proto.Asset{a, b} {
		got, err := os.ReadFile(filepath.Join(c.Dir(), x.FileName()))
		if err != nil || !c.Has(x) || m.count(x.FileName()) != 1 {
			t.Errorf("%s: %q %v, %d requests", x.FileName(), got, err, m.count(x.FileName()))
		}
	}
	// Cached: no more requests.
	if err := c.Fetch(t.Context(), []proto.Asset{a, b}); err != nil || m.count(a.FileName()) != 1 {
		t.Errorf("refetch: %v, %d requests", err, m.count(a.FileName()))
	}
	if parts, _ := filepath.Glob(filepath.Join(c.Dir(), "*.part")); len(parts) != 0 {
		t.Errorf("left %v", parts)
	}
}

// TestCacheRetriesCorruptDownload is the Phase 8 acceptance case: a
// download whose bytes do not hash to the asset is discarded and retried.
func TestCacheRetriesCorruptDownload(t *testing.T) {
	m := newMediaServer(t)
	c := newTestCache(t, m)
	a := m.add([]byte("the real bytes"), "png")
	m.hook = func(name string, n int, w http.ResponseWriter) bool {
		switch n {
		case 1: // right length, wrong bytes
			w.Write([]byte("the fake bytes"))
		case 2: // cut short
			w.Write([]byte("the real"))
		default:
			return false
		}
		return true
	}
	if err := c.Fetch(t.Context(), []proto.Asset{a}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(c.Dir(), a.FileName()))
	if string(got) != "the real bytes" || m.count(a.FileName()) != 3 {
		t.Errorf("got %q after %d requests", got, m.count(a.FileName()))
	}
}

func TestCacheGivesUp(t *testing.T) {
	m := newMediaServer(t)
	c := newTestCache(t, m)
	c.Attempts = 3
	a := m.add([]byte("good"), "jpg")
	m.mu.Lock()
	m.files[a.FileName()] = []byte("evil") // always wrong
	m.mu.Unlock()
	err := c.Fetch(t.Context(), []proto.Asset{a})
	if !errors.Is(err, errMismatch) || c.Has(a) || m.count(a.FileName()) != 3 {
		t.Errorf("err %v, has %v, %d requests", err, c.Has(a), m.count(a.FileName()))
	}
	missing := proto.Asset{ID: strings.Repeat("ab", 32), Kind: proto.KindImage, Ext: "jpg", Bytes: 3}
	if err := c.Fetch(t.Context(), []proto.Asset{missing}); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Errorf("missing: %v", err)
	}
	bad := proto.Asset{ID: "../../etc/passwd", Ext: "jpg"}
	if err := c.Fetch(t.Context(), []proto.Asset{bad}); err == nil {
		t.Error("a path in an asset ID was fetched")
	}
	c2, _ := NewCache(t.TempDir(), m.URL, "wrong", nil, testLog(t))
	c2.Attempts, c2.RetryWait = 1, time.Millisecond
	defer c2.Close()
	if err := c2.Fetch(t.Context(), []proto.Asset{a}); err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Errorf("wrong token: %v", err)
	}
}

func TestCacheTwoAtATime(t *testing.T) {
	m := newMediaServer(t)
	m.delay = 50 * time.Millisecond
	c := newTestCache(t, m)
	var as []proto.Asset
	for i := range 6 {
		as = append(as, m.add([]byte{byte(i), 'x'}, "jpg"))
	}
	// Two callers wanting overlapping sets share the downloads.
	var wg sync.WaitGroup
	for _, set := range [][]proto.Asset{as, as[2:]} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := c.Fetch(t.Context(), set); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if p := m.peak.Load(); p != 2 {
		t.Errorf("peak concurrency %d, want 2", p)
	}
	for _, a := range as {
		if n := m.count(a.FileName()); n != 1 {
			t.Errorf("%s fetched %d times", a.FileName(), n)
		}
	}
}

func TestCacheWaitIsCancellable(t *testing.T) {
	m := newMediaServer(t)
	m.delay = 300 * time.Millisecond
	c := newTestCache(t, m)
	a := m.add([]byte("slow"), "jpg")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := c.Fetch(ctx, []proto.Asset{a}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err %v", err)
	}
	if c.Pending() != 1 {
		t.Errorf("pending %d", c.Pending())
	}
	// The download carried on.
	if err := c.Fetch(t.Context(), []proto.Asset{a}); err != nil || m.count(a.FileName()) != 1 {
		t.Errorf("%v, %d requests", err, m.count(a.FileName()))
	}
}

func TestCacheCleanPartsAndGC(t *testing.T) {
	m := newMediaServer(t)
	c := newTestCache(t, m)
	os.WriteFile(filepath.Join(c.Dir(), strings.Repeat("0", 64)+".jpg.part"), []byte("half"), 0o600)
	os.WriteFile(filepath.Join(c.Dir(), "notes.txt"), []byte(strings.Repeat("n", 500)), 0o600)
	c.CleanParts()
	if parts, _ := filepath.Glob(filepath.Join(c.Dir(), "*.part")); len(parts) != 0 {
		t.Errorf("left %v", parts)
	}

	var as []proto.Asset
	for i := range 4 {
		as = append(as, m.add([]byte(strings.Repeat(string(rune('a'+i)), 100)), "jpg"))
	}
	if err := c.Fetch(t.Context(), as); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	for i, a := range as { // as[0] oldest
		ts := old.Add(time.Duration(i) * time.Minute)
		os.Chtimes(filepath.Join(c.Dir(), a.FileName()), ts, ts)
	}
	c.Limit = 400
	c.GC(nil) // within the limit: nothing goes
	for _, a := range as {
		if !c.Has(a) {
			t.Fatalf("removed %s within the limit", a.FileName())
		}
	}
	c.Limit = 250
	c.GC([]proto.Asset{as[0]}) // as[0] is in use; as[1] and as[2] are the oldest others
	want := []bool{true, false, false, true}
	for i, a := range as {
		if c.Has(a) != want[i] {
			t.Errorf("asset %d kept = %v, want %v", i, c.Has(a), want[i])
		}
	}
	if _, err := os.Stat(filepath.Join(c.Dir(), "notes.txt")); err != nil {
		t.Error("GC removed a file that is not an asset")
	}
}
