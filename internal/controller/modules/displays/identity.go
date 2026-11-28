package displays

import (
	"errors"
	"net/http"
	"strings"

	"github.com/the-maldridge/webapp/auth"

	"github.com/the-maldridge/playout/internal/controller/service"
)

// IdentityPrefix starts every display's authentication identity.
const IdentityPrefix = "display-"

// PermPlay is held by every enabled display. Display-facing routes (the
// WebSocket, media downloads, whoami) are guarded on it.
var PermPlay = auth.P("displays", "play")

// TokenName labels the bearer token issued to a display's player.
const TokenName = "player"

// Identity returns the authentication identity of a display.
func Identity(displayID string) string { return IdentityPrefix + displayID }

// ErrNotDisplay reports a request that is not authenticated as a display.
var ErrNotDisplay = errors.New("request is not authenticated as a display")

// DisplayID returns the ID of the display a request is authenticated as.
//
// The identity must have arrived by bearer token and carry the display
// prefix. The route guard alone is not enough, because CORE:ADMIN satisfies
// every permission: without these checks an administrator's browser session
// would pass a display guard and be treated as a display with an odd name.
func DisplayID(svc *auth.Service, r *http.Request) (string, error) {
	if svc == nil {
		return "", ErrNotDisplay
	}
	info := svc.Info(r)
	if info.Via != auth.ViaToken {
		return "", ErrNotDisplay
	}
	id, ok := strings.CutPrefix(info.User.Identity, IdentityPrefix)
	if !ok {
		return "", ErrNotDisplay
	}
	id, err := service.NormalizeDisplayID(id)
	if err != nil {
		return "", ErrNotDisplay
	}
	return id, nil
}
