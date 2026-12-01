package player

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/the-maldridge/playout/internal/proto"
)

// Page is what the player drives: the window, through JavaScript and
// navigation.
type Page interface {
	Eval(js string)
	Navigate(url string)
}

// DefaultNavTimeout bounds a full navigation (DESIGN 6.5): a page that has
// neither loaded nor failed by then counts as failed.
const DefaultNavTimeout = 15 * time.Second

// Player keeps the window showing the latest state. The shell may load (or
// reload) at any time; each time it says hello, the player sends it the
// clock offset and the latest state, so the page never needs to ask.
//
// A page state with Navigate set is shown by navigating the window itself
// to the page, away from the shell (DESIGN 6.5): the shell first fades in
// a black cover, and the window navigates once it is up. Any other state
// brings the window back to the shell, whose hello applies it. A
// navigation that fails, or has not loaded within NavTimeout, also returns
// to the shell, and is reported as a "failed" event.
type Player struct {
	page     Page
	shellURL string
	log      *slog.Logger

	// NavTimeout bounds a full navigation; set before use.
	NavTimeout time.Duration

	mu       sync.Mutex
	state    *proto.State
	offsetMS int64
	ready    bool                   // the shell has said hello since the window last navigated
	prepared map[string]proto.State // by prepare ID, until committed
	gen      int                    // counts state changes, so stale timers do nothing
	away     string                 // the page the window was sent to; "" on the shell
	awayDone bool                   // that navigation has finished

	// OnEvent, if set, also receives every shell event, and the "failed"
	// events of full navigations.
	OnEvent func(Event)
}

// New returns a player driving page, whose shell is at shellURL. Wire its
// Hello and Event methods to the loopback server, and Navigation to the
// window's navigation events.
func New(page Page, shellURL string, log *slog.Logger) *Player {
	if log == nil {
		log = slog.Default()
	}
	return &Player{page: page, shellURL: shellURL, log: log, NavTimeout: DefaultNavTimeout,
		prepared: make(map[string]proto.State)}
}

// navigates reports whether st is shown by navigating the window.
func navigates(st proto.State) bool {
	return st.Mode == proto.ModePage && st.Page != nil && st.Page.Navigate
}

// cover is the shell state shown before a full navigation: black, fading
// in like st would.
func cover(st proto.State) proto.State {
	return proto.State{Version: st.Version, Mode: proto.ModeBlank, Layer: st.Layer, FadeMS: st.FadeMS}
}

// Hello is called when the shell has loaded: from now on, Eval reaches it.
func (p *Player) Hello(h Hello) {
	p.log.Info("shell loaded", "user_agent", h.UserAgent)
	p.mu.Lock()
	if p.away != "" {
		// A hello from a shell the window has since left; ignore it.
		p.mu.Unlock()
		return
	}
	p.ready = true
	off := p.offsetMS
	var act func()
	if p.state != nil {
		act = p.showLocked(*p.state)
	}
	p.mu.Unlock()
	p.page.Eval(fmt.Sprintf("window.__player.setClock(%d)", off))
	if act != nil {
		act()
	}
}

// Navigating is called before the window leaves the shell other than
// through the player, so state is queued until the next hello.
func (p *Player) Navigating() {
	p.mu.Lock()
	p.ready = false
	clear(p.prepared)
	p.mu.Unlock()
}

// Navigation takes the window's main-frame navigation events. Only those
// of a full navigation matter: a failure returns to the shell.
func (p *Player) Navigation(failed bool, url string, err error) {
	p.mu.Lock()
	if p.away == "" || p.awayDone {
		p.mu.Unlock()
		return
	}
	if !failed {
		p.awayDone = true
		p.mu.Unlock()
		p.log.Info("page loaded", "url", url)
		return
	}
	msg := "navigation failed"
	if err != nil {
		msg = "navigation failed: " + err.Error()
	}
	gen := p.gen
	p.mu.Unlock()
	p.navFailed(gen, msg)
}

// navFailed returns from a failed full navigation and reports it, if gen
// is still the current state.
func (p *Player) navFailed(gen int, msg string) {
	p.mu.Lock()
	if p.gen != gen || p.away == "" {
		p.mu.Unlock()
		return
	}
	st := *p.state
	p.away, p.ready = "", false
	p.mu.Unlock()
	p.log.Warn("full navigation failed; back to the shell", "url", st.Page.URL, "reason", msg)
	p.page.Navigate(p.shellURL)
	if p.OnEvent != nil {
		p.OnEvent(Event{Type: "failed", Version: st.Version, Layer: st.Layer, Message: msg})
	}
}

// goAwayLocked navigates the window to st's page. c.mu is held; the
// returned func does the navigation.
func (p *Player) goAwayLocked(st proto.State) func() {
	url := st.Page.URL
	p.away, p.awayDone, p.ready = url, false, false
	clear(p.prepared)
	gen := p.gen
	timeout := p.NavTimeout
	return func() {
		p.log.Info("full navigation", "url", url)
		p.page.Navigate(url)
		time.AfterFunc(timeout, func() {
			p.mu.Lock()
			stuck := p.gen == gen && p.away == url && !p.awayDone
			p.mu.Unlock()
			if stuck {
				p.navFailed(gen, fmt.Sprintf("the page did not load within %v", timeout))
			}
		})
	}
}

// showLocked works out how to bring the window to st now. p.mu is held;
// the returned func does it, outside the lock.
func (p *Player) showLocked(st proto.State) func() {
	switch {
	case p.away != "" && navigates(st) && p.away == st.Page.URL:
		return func() {} // already there
	case p.away != "" && navigates(st):
		return p.goAwayLocked(st)
	case p.away != "":
		// Back to the shell; its hello applies st.
		p.away, p.ready = "", false
		return func() { p.page.Navigate(p.shellURL) }
	case !p.ready:
		return func() {} // the hello will
	case navigates(st):
		js, err := callJS("apply", cover(st))
		gen := p.gen
		wait := time.Duration(st.Fade()+100) * time.Millisecond
		return func() {
			if err == nil {
				p.page.Eval(js)
			}
			time.AfterFunc(wait, func() { p.awayIfCurrent(gen, st) })
		}
	default:
		js, err := callJS("apply", st)
		return func() {
			if err != nil {
				p.log.Error("cannot encode state", "error", err)
				return
			}
			p.page.Eval(js)
		}
	}
}

// awayIfCurrent starts the full navigation for st, if it is still the
// current state.
func (p *Player) awayIfCurrent(gen int, st proto.State) {
	p.mu.Lock()
	if p.gen != gen {
		p.mu.Unlock()
		return
	}
	act := p.goAwayLocked(st)
	p.mu.Unlock()
	act()
}

// Event is called with each shell event.
func (p *Player) Event(e Event) {
	switch e.Type {
	case "error":
		p.log.Warn("shell error", "message", e.Message)
	case "failed":
		p.log.Warn("shell could not show", "version", e.Version, "layer", e.Layer, "message", e.Message)
	case "slide":
		p.log.Debug("slide", "idx", e.Idx, "at_ms", e.AtMS, "version", e.Version)
	case "shown":
		p.log.Info("shown", "mode", e.Mode, "version", e.Version, "at_ms", e.AtMS)
	case "fade":
		// The frames a fade got (shell.js watchFade), to find where a slow
		// display loses them.
		p.log.Info("fade", "report", e.Message)
	default:
		p.log.Debug("shell event", "type", e.Type, "id", e.ID)
	}
	if p.OnEvent != nil {
		p.OnEvent(e)
	}
}

// SetState makes st the state to show: now if the shell has loaded,
// otherwise when it does. The shell ignores a state it is already showing.
// It supersedes any prepared state.
func (p *Player) SetState(st proto.State) {
	p.mu.Lock()
	p.gen++
	p.state = &st
	clear(p.prepared)
	act := p.showLocked(st)
	p.mu.Unlock()
	act()
}

// Prepare has the shell load st hidden; the shell answers with a "ready"
// event carrying id. For a full navigation the shell prepares the black
// cover. Away from the shell there is nothing to load, so the player
// answers ready itself. It returns false, and does nothing, if the shell
// is loading: it could not answer in time.
func (p *Player) Prepare(id string, st proto.State) bool {
	p.mu.Lock()
	if p.away != "" {
		p.prepared[id] = st
		p.mu.Unlock()
		if p.OnEvent != nil {
			go p.OnEvent(Event{Type: "ready", ID: id})
		}
		return true
	}
	if !p.ready {
		p.mu.Unlock()
		return false
	}
	p.prepared[id] = st
	p.mu.Unlock()
	shown := st
	if navigates(st) {
		shown = cover(st)
	}
	js, err := callJS("prepare", shown)
	if err != nil {
		p.log.Error("cannot encode state", "error", err)
		return false
	}
	idLit, _ := json.Marshal(id)
	// window.__player.prepare("<id>", JSON.parse(...))
	p.page.Eval(strings.Replace(js, "prepare(", "prepare("+string(idLit)+", ", 1))
	return true
}

// Commit shows the state prepared as id at server time atMS. That state
// becomes the latest one, which a reloaded shell is sent. It returns false
// for an unknown id (the shell reloaded since the prepare).
func (p *Player) Commit(id string, atMS int64) bool {
	p.mu.Lock()
	st, ok := p.prepared[id]
	delete(p.prepared, id)
	if !ok {
		p.mu.Unlock()
		return false
	}
	p.gen++
	gen := p.gen
	p.state = &st
	away, off := p.away != "", p.offsetMS
	p.mu.Unlock()

	// The commit time on the local clock.
	untilAt := time.Duration(atMS-off-time.Now().UnixMilli()) * time.Millisecond
	if away {
		// Leave the page at the commit time, for the shell or another page.
		time.AfterFunc(max(untilAt, 0), func() {
			p.mu.Lock()
			if p.gen != gen {
				p.mu.Unlock()
				return
			}
			act := p.showLocked(st)
			p.mu.Unlock()
			act()
		})
		return true
	}
	idLit, _ := json.Marshal(id)
	p.page.Eval(fmt.Sprintf("window.__player.commit(%s, %d)", idLit, atMS))
	if navigates(st) {
		// Navigate once the cover has faded in.
		wait := max(untilAt, 0) + time.Duration(st.Fade()+100)*time.Millisecond
		time.AfterFunc(wait, func() { p.awayIfCurrent(gen, st) })
	}
	return true
}

// SetClock sets the offset from local to server time, in ms.
func (p *Player) SetClock(offsetMS int64) {
	p.mu.Lock()
	p.offsetMS = offsetMS
	ready := p.ready
	p.mu.Unlock()
	if ready {
		p.page.Eval(fmt.Sprintf("window.__player.setClock(%d)", offsetMS))
	}
}

// State returns the latest state, or nil.
func (p *Player) State() *proto.State {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.state == nil {
		return nil
	}
	st := *p.state
	return &st
}

// eval calls a __player function with a state. The state goes in as a JSON
// string literal parsed by the page, never as code.
func (p *Player) eval(fn string, st proto.State) {
	js, err := callJS(fn, st)
	if err != nil {
		p.log.Error("cannot encode state", "error", err)
		return
	}
	p.page.Eval(js)
}

// callJS renders window.__player.<fn>(JSON.parse("<state>")).
func callJS(fn string, st proto.State) (string, error) {
	data, err := json.Marshal(st)
	if err != nil {
		return "", err
	}
	// A JSON string is a JS string literal; json.Marshal also escapes <,
	// >, &, U+2028, and U+2029.
	lit, err := json.Marshal(string(data))
	if err != nil {
		return "", err
	}
	return "window.__player." + fn + "(JSON.parse(" + string(lit) + "))", nil
}

// ReadStateFile reads and validates a state from a JSON file.
func ReadStateFile(path string) (proto.State, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return proto.State{}, err
	}
	st, err := decodeState(data)
	if err != nil {
		return st, fmt.Errorf("%s: %w", path, err)
	}
	return st, nil
}

// decodeState parses and validates a state, refusing unknown fields so a
// typo in a hand-written file is reported rather than ignored.
func decodeState(data []byte) (proto.State, error) {
	var st proto.State
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&st); err != nil {
		return st, err
	}
	return st, st.Validate()
}

// WatchStateFile polls path every interval and calls apply when the file
// holds a new valid state, until stop is closed. A file is applied only once
// two polls in a row read the same bytes, so one caught half written is not
// mistaken for a change, and only when the state differs from the last one
// applied. An invalid file is logged once per change and skipped.
func WatchStateFile(path string, interval time.Duration, stop <-chan struct{}, apply func(proto.State), log *slog.Logger) {
	var prev, rejected []byte
	var applied *proto.State
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		stable := bytes.Equal(data, prev)
		prev = data
		if !stable || bytes.Equal(data, rejected) {
			continue
		}
		st, err := decodeState(data)
		if err != nil {
			rejected = data
			log.Warn("state file not applied", "path", path, "error", err)
			continue
		}
		if applied != nil && reflect.DeepEqual(*applied, st) {
			continue
		}
		applied = &st
		log.Info("state file applied", "path", path, "mode", st.Mode, "version", st.Version)
		apply(st)
	}
}
