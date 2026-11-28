// Package ws is the module that owns the controller's one hub and serves
// the display WebSocket at /ws/display.
//
// Other modules reach the hub through the module value (webapp's
// Scope.MustDependency), asserted against an interface they declare
// themselves. They must not import this package: it imports the displays
// package for display authentication, and the displays module needs the
// hub to push state and to drop revoked displays.
package ws

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/the-maldridge/webapp"

	"github.com/the-maldridge/playout/internal/controller/hub"
	"github.com/the-maldridge/playout/internal/controller/modules/displays"
	"github.com/the-maldridge/playout/internal/controller/modules/state"
	"github.com/the-maldridge/playout/internal/controller/service"
	"github.com/the-maldridge/playout/internal/proto"
)

// Name is the module name.
const Name = "ws"

// Path is the display WebSocket endpoint.
const Path = proto.SocketPath

// Module describes the ws module.
func Module(opts ...hub.Option) webapp.ModuleInfo {
	return webapp.ModuleInfo{
		Name:         Name,
		Dependencies: []string{state.Name},
		Factory: func(s *webapp.Scope) (any, error) {
			svc, err := state.From(s)
			if err != nil {
				return nil, err
			}
			return New(s.App(), svc, opts...), nil
		},
	}
}

// Live is the module value: the hub, plus the operations other modules
// call on it.
type Live struct {
	app *webapp.App
	svc *service.Service
	hub *hub.Hub
	log *slog.Logger
}

var (
	_ webapp.RouteContributor = (*Live)(nil)
	_ webapp.Stopper          = (*Live)(nil)
)

// New builds the hub, resolving state through svc and recording last-seen
// times in the display table.
func New(app *webapp.App, svc *service.Service, opts ...hub.Option) *Live {
	l := &Live{app: app, svc: svc, log: slog.Default()}
	seen := func(id string, t time.Time) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := svc.TouchDisplay(ctx, id, t); err != nil && !errors.Is(err, service.ErrNotFound) {
			l.log.Warn("cannot record display last seen", "display", id, "error", err)
		}
	}
	base := []hub.Option{hub.WithLogger(l.log), hub.WithSeen(seen)}
	l.hub = hub.New(svc.Effective, append(base, opts...)...)
	return l
}

// Hub returns the hub.
func (l *Live) Hub() *hub.Hub { return l.hub }

// Online reports the connected displays.
func (l *Live) Online() []hub.DisplayStatus { return l.hub.Online() }

// Push sends the current state to whichever of ids are connected.
func (l *Live) Push(ids ...string) []string { return l.hub.Push(ids...) }

// PushScope sends the current state to every display the scope key covers,
// and returns the ones that were connected.
func (l *Live) PushScope(ctx context.Context, key string) ([]string, error) {
	ids, err := l.svc.Targets(ctx, key)
	if err != nil {
		return nil, err
	}
	return l.hub.Push(ids...), nil
}

// Revoke disconnects a display whose credentials were revoked (disabled,
// deleted, or its token replaced). The token was checked at upgrade; an
// open socket would otherwise outlive it.
func (l *Live) Revoke(id string) bool {
	return l.hub.Disconnect(id, proto.CloseRevoked, "display credentials revoked")
}

// Close disconnects every display and waits for their connections to end.
func (l *Live) Close() { l.hub.Close() }

// Stop is Close for webapp.Stopper. The server's shutdown does not wait for
// hijacked sockets, which write the display's last-seen time as they end, so
// the application closes them here, before the database.
func (l *Live) Stop(ctx context.Context) error {
	done := make(chan struct{})
	go func() { l.hub.Close(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Routes registers the endpoint, guarded on the display permission. The
// handler additionally requires a display bearer token: the guard alone
// admits administrators.
func (l *Live) Routes(r webapp.Router) {
	r.Get(Path, l.app.Guarded(displays.PermPlay, l.serve))
}

func (l *Live) serve(w http.ResponseWriter, r *http.Request) {
	id, err := displays.DisplayID(l.app.AuthService(), r)
	if err != nil {
		l.app.Fail(w, r, http.StatusForbidden, err)
		return
	}
	// The server's read and write timeouts do not apply past here:
	// net/http clears the connection's deadlines when it is hijacked
	// (conn.hijackLocked). The hub has its own keepalive and write
	// timeouts. TestPhase4Acceptance runs under 1 s server timeouts.
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		// Accept has already written the error response.
		l.log.Info("websocket upgrade failed", "display", id, "error", err)
		return
	}
	l.hub.Serve(r.Context(), id, r.RemoteAddr, c)
}
