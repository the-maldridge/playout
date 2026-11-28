package player

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// startLocal starts a server; configure, if given, sets its hooks before
// it serves.
func startLocal(t *testing.T, configure ...func(*Local)) (*Local, string) {
	t.Helper()
	dir := t.TempDir()
	l, err := NewLocal(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range configure {
		f(l)
	}
	go l.Serve()
	t.Cleanup(func() { l.Close() })
	return l, dir
}

func do(t *testing.T, req *http.Request) (*http.Response, string) {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func get(t *testing.T, url string, hdr ...string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	return do(t, req)
}

func TestLocalShell(t *testing.T) {
	l, _ := startLocal(t)
	resp, body := get(t, l.ShellURL())
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `<script src="shell.js">`) {
		t.Fatalf("shell = %d:\n%s", resp.StatusCode, body)
	}
	for k, want := range map[string]string{
		"Content-Security-Policy": shellCSP,
		"Referrer-Policy":         "no-referrer",
		"Cache-Control":           "no-store",
		"X-Content-Type-Options":  "nosniff",
	} {
		if got := resp.Header.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	for _, f := range []string{"shell.js", "position.js", "shell.css", "selftest.html", "position_vectors.json"} {
		if resp, _ := get(t, l.ShellURL()+f); resp.StatusCode != http.StatusOK {
			t.Errorf("%s = %d", f, resp.StatusCode)
		}
	}
	if resp, _ := get(t, l.ShellURL()+"embed.go"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("the Go source is served: %d", resp.StatusCode)
	}
}

func TestLocalRefusesStrangers(t *testing.T) {
	l, dir := startLocal(t)
	data := []byte("not really a jpeg")
	sum := sha256.Sum256(data)
	name := hex.EncodeToString(sum[:]) + ".jpg"
	os.WriteFile(filepath.Join(dir, name), data, 0o644)
	os.WriteFile(filepath.Join(filepath.Dir(dir), "secret.txt"), []byte("secret"), 0o644)

	root := strings.TrimSuffix(l.Base(), "/t/"+l.token+"/")
	for name, url := range map[string]string{
		"no token":         root + "/shell/",
		"wrong token":      root + "/t/" + strings.Repeat("0", 32) + "/shell/",
		"token prefix":     root + "/t/" + l.token[:8] + "/shell/",
		"media traversal":  l.Base() + "media/..%2Fsecret.txt",
		"media non-hash":   l.Base() + "media/secret.txt",
		"media wrong ext":  l.Base() + "media/" + strings.TrimSuffix(name, ".jpg") + ".png",
		"shell subdir":     l.ShellURL() + "x/index.html",
		"shell traversal":  l.ShellURL() + "..%2Fmedia%2F" + name,
		"unknown route":    l.Base() + "admin",
		"root":             root + "/",
		"media upper case": l.Base() + "media/" + strings.ToUpper(name),
	} {
		if resp, _ := get(t, url); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %s = %d, want 404", name, url, resp.StatusCode)
		}
	}

	// DNS rebinding: a page whose own name resolves to 127.0.0.1.
	req, _ := http.NewRequest(http.MethodGet, l.ShellURL(), nil)
	req.Host = "evil.example:" + strings.Split(l.host, ":")[1]
	if resp, _ := do(t, req); resp.StatusCode != http.StatusMisdirectedRequest {
		t.Errorf("foreign Host = %d", resp.StatusCode)
	}

	// The cached file itself, with a Range.
	resp, body := get(t, l.Base()+"media/"+name, "Range", "bytes=4-9")
	if resp.StatusCode != http.StatusPartialContent || body != "really" || resp.Header.Get("Content-Type") != "image/jpeg" {
		t.Errorf("media range = %d %q %q", resp.StatusCode, body, resp.Header.Get("Content-Type"))
	}
}

func TestLocalMessages(t *testing.T) {
	var mu sync.Mutex
	var hellos []Hello
	var events []Event
	l, _ := startLocal(t, func(l *Local) {
		l.OnHello = func(h Hello) { mu.Lock(); hellos = append(hellos, h); mu.Unlock() }
		l.OnEvent = func(e Event) { mu.Lock(); events = append(events, e); mu.Unlock() }
	})

	post := func(path, ctype, body string) int {
		req, _ := http.NewRequest(http.MethodPost, l.Base()+path, strings.NewReader(body))
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		resp, _ := do(t, req)
		return resp.StatusCode
	}
	if c := post("hello", "application/json", `{"user_agent":"test"}`); c != http.StatusNoContent {
		t.Errorf("hello = %d", c)
	}
	if c := post("event", "application/json; charset=utf-8", `{"type":"ready","id":"s1","at_ms":5}`); c != http.StatusNoContent {
		t.Errorf("event = %d", c)
	}
	for name, tc := range map[string]struct {
		path, ctype, body string
		want              int
	}{
		// A cross-origin page can only send "simple" content types
		// without a preflight; those are refused.
		"form post":   {"event", "application/x-www-form-urlencoded", `{"type":"ready","id":"x"}`, http.StatusUnsupportedMediaType},
		"text/plain":  {"event", "text/plain", `{"type":"ready","id":"x"}`, http.StatusUnsupportedMediaType},
		"no type":     {"event", "", `{"type":"ready","id":"x"}`, http.StatusUnsupportedMediaType},
		"no event":    {"event", "application/json", `{}`, http.StatusBadRequest},
		"bad json":    {"event", "application/json", `{`, http.StatusBadRequest},
		"too big":     {"event", "application/json", `{"type":"error","message":"` + strings.Repeat("x", maxEventBytes) + `"}`, http.StatusBadRequest},
		"bad hello":   {"hello", "application/json", `[`, http.StatusBadRequest},
		"wrong place": {"shell/", "application/json", `{}`, http.StatusMethodNotAllowed},
	} {
		if c := post(tc.path, tc.ctype, tc.body); c != tc.want {
			t.Errorf("%s = %d, want %d", name, c, tc.want)
		}
	}
	if resp, _ := get(t, l.Base()+"event"); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET event = %d", resp.StatusCode)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(hellos) != 1 || hellos[0].UserAgent != "test" || len(events) != 1 || events[0].ID != "s1" || events[0].AtMS != 5 {
		t.Errorf("hellos %+v events %+v", hellos, events)
	}
}

// TestSelftestInChromium runs position.js against the shared vectors in
// headless Chromium, a second engine besides the player's WebKit (which
// `player -selftest` covers).
func TestSelftestInChromium(t *testing.T) {
	var bin string
	for _, b := range []string{"chromium", "chromium-browser", "google-chrome"} {
		if p, err := exec.LookPath(b); err == nil {
			bin = p
			break
		}
	}
	if bin == "" {
		t.Skip("SKIP: no chromium on PATH; `player -selftest` checks position.js in WebKit")
	}
	done := make(chan Event, 1)
	l, _ := startLocal(t, func(l *Local) {
		l.OnEvent = func(e Event) {
			if e.Type == "selftest" {
				select {
				case done <- e:
				default:
				}
			}
		}
	})
	cmd := exec.CommandContext(t.Context(), bin, "--headless=new", "--disable-gpu", "--no-first-run",
		"--user-data-dir="+t.TempDir(), "--virtual-time-budget=5000", "--dump-dom", l.SelftestURL())
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("chromium: %v", err)
	}
	if !strings.Contains(string(out), "<title>PASS</title>") {
		t.Errorf("selftest page did not pass:\n%s", out)
	}
	select {
	case e := <-done:
		if !e.Pass || e.Total < 15 {
			t.Errorf("selftest event %+v", e)
		}
	case <-time.After(5 * time.Second):
		t.Error("no selftest event")
	}
}
