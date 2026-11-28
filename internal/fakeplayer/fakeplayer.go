// Package fakeplayer is a headless display: it speaks the player side of the
// protocol, logs every message as a JSON line, and keeps just enough state
// to report status. Tests drive it in-process; cmd/fakeplayer wraps it.
//
// It must build with CGO_ENABLED=0 and never import controller packages.
package fakeplayer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/the-maldridge/playout/internal/proto"
)

// Path is the controller's display WebSocket endpoint.
const Path = "/ws/display"

// Config configures a fake player.
type Config struct {
	Controller    string // base URL: http(s)://host:port or ws(s)://host:port
	DisplayID     string
	Token         string
	PlayerVersion string // sent in hello; default "fakeplayer"

	ReadyDelay time.Duration // wait this long before answering prepare
	Silent     bool          // never answer prepare

	// StatusInterval is how often status is sent: 0 means 5 s, negative
	// never.
	StatusInterval time.Duration
	// ClockSyncInterval is how often a clock-sync ping is sent after the
	// first one at connect: 0 means 30 s, negative never (not even the
	// first).
	ClockSyncInterval time.Duration

	Log        io.Writer             // JSON lines; nil discards
	OnMessage  func(m proto.Message) // every inbound message, in order
	HTTPClient *http.Client          // for the upgrade request
}

// Player is one fake display.
type Player struct {
	cfg   Config
	logMu sync.Mutex

	mu       sync.Mutex
	current  *proto.State
	prepared map[string]proto.State
	offsetMS int64 // server clock minus local clock
	started  time.Time
}

// New validates cfg and returns a player.
func New(cfg Config) (*Player, error) {
	if cfg.Controller == "" || cfg.DisplayID == "" || cfg.Token == "" {
		return nil, errors.New("fakeplayer: controller, display ID, and token are required")
	}
	if cfg.PlayerVersion == "" {
		cfg.PlayerVersion = "fakeplayer"
	}
	if cfg.StatusInterval == 0 {
		cfg.StatusInterval = 5 * time.Second
	}
	if cfg.ClockSyncInterval == 0 {
		cfg.ClockSyncInterval = 30 * time.Second
	}
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	return &Player{cfg: cfg, prepared: make(map[string]proto.State), started: time.Now()}, nil
}

// SocketURL turns a controller base URL into the display WebSocket URL.
func SocketURL(base string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("fakeplayer: controller URL scheme %q is not http, https, ws, or wss", u.Scheme)
	}
	u.Path = strings.TrimSuffix(u.Path, "/") + Path
	return u.String(), nil
}

// DialError reports a refused upgrade, such as a bad or revoked token.
type DialError struct {
	StatusCode int // the HTTP status, 0 if none was received
	Err        error
}

func (e *DialError) Error() string {
	if e.StatusCode != 0 {
		return fmt.Sprintf("fakeplayer: upgrade refused with HTTP %d", e.StatusCode)
	}
	return "fakeplayer: dial: " + e.Err.Error()
}

func (e *DialError) Unwrap() error { return e.Err }

// CloseCode returns the WebSocket close code in an error from Run, or -1.
func CloseCode(err error) int { return int(websocket.CloseStatus(err)) }

// State returns the state the player is showing, or nil before the first.
func (p *Player) State() *proto.State {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.current == nil {
		return nil
	}
	s := *p.current
	return &s
}

// Run connects once and serves the connection until it ends or ctx is
// done. A refused upgrade is a *DialError; a close by the controller
// carries its code (see CloseCode).
func (p *Player) Run(ctx context.Context) error {
	u, err := SocketURL(p.cfg.Controller)
	if err != nil {
		return err
	}
	h := http.Header{}
	h.Set("Authorization", "Bearer "+p.cfg.Token)
	ws, resp, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPHeader: h, HTTPClient: p.cfg.HTTPClient})
	if err != nil {
		de := &DialError{Err: err}
		if resp != nil {
			de.StatusCode = resp.StatusCode
		}
		p.event("dial_failed", map[string]any{"error": err.Error(), "http_status": de.StatusCode})
		return de
	}
	defer ws.CloseNow()
	ws.SetReadLimit(64 << 20) // states with large playlists
	p.event("connected", map[string]any{"url": u})

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var applied int64
	if s := p.State(); s != nil {
		applied = s.Version
	}
	if err := p.send(ctx, ws, proto.Hello{DisplayID: p.cfg.DisplayID, AppliedVersion: applied, PlayerVersion: p.cfg.PlayerVersion}); err != nil {
		return err
	}

	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	if p.cfg.StatusInterval > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.every(ctx, p.cfg.StatusInterval, false, func() { p.send(ctx, ws, p.status()) })
		}()
	}
	if p.cfg.ClockSyncInterval > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.every(ctx, p.cfg.ClockSyncInterval, true, func() { p.send(ctx, ws, proto.Ping{T: time.Now().UnixMilli()}) })
		}()
	}

	// Stopping sends a close frame. Reading with ctx itself would drop the
	// connection without one, since a cancelled read closes the socket.
	stopping := context.AfterFunc(ctx, func() { ws.Close(websocket.StatusGoingAway, "player stopping") })
	defer stopping()
	for {
		typ, data, err := ws.Read(context.Background())
		if err != nil {
			code := CloseCode(err)
			reason := ""
			var ce websocket.CloseError
			if errors.As(err, &ce) {
				reason = ce.Reason
			}
			p.event("closed", map[string]any{"code": code, "reason": reason, "error": err.Error()})
			return err
		}
		if typ != websocket.MessageText {
			continue
		}
		p.logLine("in", json.RawMessage(data))
		m, err := proto.Decode(data)
		if err != nil {
			p.event("bad_message", map[string]any{"error": err.Error()})
			continue
		}
		if p.cfg.OnMessage != nil {
			p.cfg.OnMessage(m)
		}
		p.handle(ctx, ws, &wg, m)
	}
}

func (p *Player) handle(ctx context.Context, ws *websocket.Conn, wg *sync.WaitGroup, m proto.Message) {
	switch m := m.(type) {
	case proto.StateMsg:
		p.apply(m.State, "state")
	case proto.Prepare:
		p.mu.Lock()
		p.prepared[m.ID] = m.State
		p.mu.Unlock()
		if p.cfg.Silent {
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if p.cfg.ReadyDelay > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(p.cfg.ReadyDelay):
				}
			}
			p.send(ctx, ws, proto.Ready{ID: m.ID})
		}()
	case proto.Commit:
		p.mu.Lock()
		st, ok := p.prepared[m.ID]
		delete(p.prepared, m.ID)
		offset := p.offsetMS
		p.mu.Unlock()
		if !ok {
			p.event("commit_unknown", map[string]any{"id": m.ID})
			return
		}
		delay := time.Duration(m.AtMS-(time.Now().UnixMilli()+offset)) * time.Millisecond
		wg.Add(1)
		go func() {
			defer wg.Done()
			if delay > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
			}
			p.apply(st, "commit")
		}()
	case proto.Pong:
		now := time.Now().UnixMilli()
		rtt := now - m.T
		offset := m.ServerMS - (m.T + rtt/2)
		p.mu.Lock()
		p.offsetMS = offset
		p.mu.Unlock()
		p.event("clock", map[string]any{"rtt_ms": rtt, "offset_ms": offset})
	}
}

// apply shows a state. Content equal to the current one is a no-op apart
// from adopting the new version, as the protocol requires.
func (p *Player) apply(st proto.State, via string) {
	p.mu.Lock()
	same := p.current != nil && proto.SameContent(*p.current, st)
	p.current = &st
	p.mu.Unlock()
	p.event("applied", map[string]any{"via": via, "version": st.Version, "mode": st.Mode, "unchanged": same})
}

func (p *Player) status() proto.Status {
	s := proto.Status{UptimeS: int64(time.Since(p.started) / time.Second), Errors: []string{}}
	if st := p.State(); st != nil {
		s.Mode, s.Version = st.Mode, st.Version
	}
	return s
}

func (p *Player) send(ctx context.Context, ws *websocket.Conn, m proto.Message) error {
	data, err := proto.Encode(m)
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := ws.Write(wctx, websocket.MessageText, data); err != nil {
		return err
	}
	p.logLine("out", json.RawMessage(data))
	return nil
}

func (p *Player) every(ctx context.Context, d time.Duration, now bool, fn func()) {
	if now {
		fn()
	}
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			fn()
		}
	}
}

func (p *Player) event(name string, fields map[string]any) {
	fields["event"] = name
	b, _ := json.Marshal(fields)
	p.logLine("event", json.RawMessage(b))
}

// logLine writes {"ts":...,"display":...,"dir":...,"msg":...}.
func (p *Player) logLine(dir string, msg json.RawMessage) {
	line, err := json.Marshal(struct {
		TS      string          `json:"ts"`
		Display string          `json:"display"`
		Dir     string          `json:"dir"`
		Msg     json.RawMessage `json:"msg"`
	}{time.Now().UTC().Format(time.RFC3339Nano), p.cfg.DisplayID, dir, msg})
	if err != nil {
		return
	}
	p.logMu.Lock()
	defer p.logMu.Unlock()
	p.cfg.Log.Write(append(line, '\n'))
}
