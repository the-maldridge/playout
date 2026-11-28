package player

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/the-maldridge/playout/internal/proto"
)

type fakePage struct {
	mu    sync.Mutex
	evals []string
}

func (f *fakePage) Eval(js string) {
	f.mu.Lock()
	f.evals = append(f.evals, js)
	f.mu.Unlock()
}

func (f *fakePage) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.evals
	f.evals = nil
	return out
}

func page(url string) proto.State {
	return proto.State{Version: 1, Mode: proto.ModePage, Layer: proto.LayerContent, Page: &proto.Page{URL: url}}
}

var applyRE = regexp.MustCompile(`^window\.__player\.apply\(JSON\.parse\((".*")\)\)$`)

// decodeApply recovers the state from an apply call the way the page does:
// the argument is a JS string literal holding JSON.
func decodeApply(t *testing.T, js string) proto.State {
	t.Helper()
	m := applyRE.FindStringSubmatch(js)
	if m == nil {
		t.Fatalf("not an apply call: %s", js)
	}
	var lit string
	if err := json.Unmarshal([]byte(m[1]), &lit); err != nil {
		t.Fatalf("literal: %v", err)
	}
	var st proto.State
	if err := json.Unmarshal([]byte(lit), &st); err != nil {
		t.Fatalf("state: %v", err)
	}
	return st
}

func TestStateWaitsForHello(t *testing.T) {
	fp := &fakePage{}
	p := New(fp, nil)
	p.SetClock(25)
	p.SetState(page("https://a.example/"))
	if got := fp.take(); len(got) != 0 {
		t.Fatalf("eval before hello: %v", got)
	}
	p.Hello(Hello{})
	got := fp.take()
	if len(got) != 2 || got[0] != "window.__player.setClock(25)" || decodeApply(t, got[1]).Page.URL != "https://a.example/" {
		t.Fatalf("after hello: %v", got)
	}
	p.SetState(page("https://b.example/"))
	if got := fp.take(); len(got) != 1 || decodeApply(t, got[0]).Page.URL != "https://b.example/" {
		t.Errorf("after hello, set: %v", got)
	}
	// Leaving the shell queues again; a new hello re-applies the latest.
	p.Navigating()
	p.SetState(page("https://c.example/"))
	if got := fp.take(); len(got) != 0 {
		t.Errorf("eval while away: %v", got)
	}
	p.Hello(Hello{})
	if got := fp.take(); len(got) != 2 || decodeApply(t, got[1]).Page.URL != "https://c.example/" {
		t.Errorf("after the second hello: %v", got)
	}
}

// TestStateIsDataNotCode: a URL built to break out of the string literal
// arrives intact, as data.
func TestStateIsDataNotCode(t *testing.T) {
	nasty := `https://x.example/?q="));alert(1);//</script><script>alert(2)</script>` + "\u2028\u2029'`${1}\\"
	js, err := callJS("apply", page(nasty))
	if err != nil {
		t.Fatal(err)
	}
	// decodeApply below proves the argument is one complete string literal;
	// these must not appear raw in it either.
	for _, bad := range []string{"</script>", "\u2028", "\u2029"} {
		if strings.Contains(js, bad) {
			t.Errorf("call contains %q raw: %s", bad, js)
		}
	}
	if got := decodeApply(t, js); got.Page.URL != nasty {
		t.Errorf("round trip: %q", got.Page.URL)
	}
}

func TestReadStateFile(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(body), 0o644)
		return p
	}
	good := write("good.json", `{"version":1,"mode":"blank","layer":"intervention","fade_ms":600}`)
	if st, err := ReadStateFile(good); err != nil || st.Mode != proto.ModeBlank {
		t.Errorf("good: %+v %v", st, err)
	}
	for name, body := range map[string]string{
		"typo field":  `{"version":1,"mode":"blank","layer":"intervention","fade":600}`,
		"invalid":     `{"version":1,"mode":"page","layer":"content","page":{"url":"javascript:alert(1)"}}`,
		"not json":    `mode: blank`,
		"blank conte": `{"mode":"blank","layer":"content"}`,
	} {
		if _, err := ReadStateFile(write(name+".json", body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := ReadStateFile(filepath.Join(dir, "missing.json")); err == nil {
		t.Error("missing file accepted")
	}
}

// TestTestdataStates checks the sample state files in the repository's
// testdata directory are valid.
func TestTestdataStates(t *testing.T) {
	files, _ := filepath.Glob("../../testdata/state-*.json")
	if len(files) < 3 {
		t.Fatalf("sample states: %v", files)
	}
	for _, f := range files {
		if _, err := ReadStateFile(f); err != nil {
			t.Errorf("%v", err)
		}
	}
}

func TestWatchStateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	write := func(mode string) {
		body := `{"version":1,"mode":"blank","layer":"intervention"}`
		if mode == "page" {
			body = `{"version":1,"mode":"page","layer":"content","page":{"url":"https://x.example/"}}`
		}
		if mode == "bad" {
			body = `{"mode":`
		}
		os.WriteFile(path, []byte(body), 0o644)
	}
	write("blank")
	got := make(chan proto.State, 10)
	stop := make(chan struct{})
	defer close(stop)
	go WatchStateFile(path, 20*time.Millisecond, stop, func(st proto.State) { got <- st }, testLog(t))

	next := func() proto.State {
		t.Helper()
		select {
		case st := <-got:
			return st
		case <-time.After(2 * time.Second):
			t.Fatal("no state")
		}
		return proto.State{}
	}
	if st := next(); st.Mode != proto.ModeBlank {
		t.Fatalf("first %+v", st)
	}
	write("bad") // skipped
	time.Sleep(100 * time.Millisecond)
	write("page")
	if st := next(); st.Mode != proto.ModePage {
		t.Errorf("after change %+v", st)
	}
	select {
	case st := <-got:
		t.Errorf("unchanged file re-applied: %+v", st)
	case <-time.After(100 * time.Millisecond):
	}
}

func testLog(t *testing.T) *slog.Logger {
	return slog.New(slog.NewTextHandler(testWriter{t}, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(b []byte) (int, error) {
	w.t.Log(strings.TrimSpace(string(b)))
	return len(b), nil
}
