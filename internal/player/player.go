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

// Page is what the player drives: the window's page, through JavaScript.
type Page interface {
	Eval(js string)
}

// Player keeps the shell page showing the latest state. The shell may load
// (or reload) at any time; each time it says hello, the player sends it the
// clock offset and the latest state, so the page never needs to ask.
type Player struct {
	page Page
	log  *slog.Logger

	mu       sync.Mutex
	state    *proto.State
	offsetMS int64
	ready    bool                   // the shell has said hello since the last navigation
	prepared map[string]proto.State // by prepare ID, until committed

	// OnEvent, if set, also receives every shell event.
	OnEvent func(Event)
}

// New returns a player driving page. Wire its Hello and Event methods to
// the loopback server.
func New(page Page, log *slog.Logger) *Player {
	if log == nil {
		log = slog.Default()
	}
	return &Player{page: page, log: log, prepared: make(map[string]proto.State)}
}

// Hello is called when the shell has loaded: from now on, Eval reaches it.
func (p *Player) Hello(h Hello) {
	p.mu.Lock()
	p.ready = true
	st, off := p.state, p.offsetMS
	p.mu.Unlock()
	p.log.Info("shell loaded", "user_agent", h.UserAgent)
	p.page.Eval(fmt.Sprintf("window.__player.setClock(%d)", off))
	if st != nil {
		p.eval("apply", *st)
	}
}

// Navigating is called before the window leaves the shell, so state is
// queued until the next hello.
func (p *Player) Navigating() {
	p.mu.Lock()
	p.ready = false
	clear(p.prepared)
	p.mu.Unlock()
}

// Event is called with each shell event.
func (p *Player) Event(e Event) {
	switch e.Type {
	case "error":
		p.log.Warn("shell error", "message", e.Message)
	case "slide":
		p.log.Debug("slide", "idx", e.Idx, "at_ms", e.AtMS, "version", e.Version)
	case "shown":
		p.log.Info("shown", "mode", e.Mode, "version", e.Version, "at_ms", e.AtMS)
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
	p.state = &st
	clear(p.prepared)
	ready := p.ready
	p.mu.Unlock()
	if ready {
		p.eval("apply", st)
	}
}

// Prepare has the shell load st hidden; the shell answers with a "ready"
// event carrying id. It returns false, and does nothing, if the shell has
// not loaded: it could not answer in time.
func (p *Player) Prepare(id string, st proto.State) bool {
	p.mu.Lock()
	if !p.ready {
		p.mu.Unlock()
		return false
	}
	p.prepared[id] = st
	p.mu.Unlock()
	js, err := callJS("prepare", st)
	if err != nil {
		p.log.Error("cannot encode state", "error", err)
		return false
	}
	idLit, _ := json.Marshal(id)
	// window.__player.prepare("<id>", JSON.parse(...))
	p.page.Eval(strings.Replace(js, "prepare(", "prepare("+string(idLit)+", ", 1))
	return true
}

// Commit has the shell show the state prepared as id at server time atMS.
// That state becomes the latest one, which a reloaded shell is sent. It
// returns false for an unknown id (the shell reloaded since the prepare).
func (p *Player) Commit(id string, atMS int64) bool {
	p.mu.Lock()
	st, ok := p.prepared[id]
	delete(p.prepared, id)
	if ok {
		p.state = &st
	}
	p.mu.Unlock()
	if !ok {
		return false
	}
	idLit, _ := json.Marshal(id)
	p.page.Eval(fmt.Sprintf("window.__player.commit(%s, %d)", idLit, atMS))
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
