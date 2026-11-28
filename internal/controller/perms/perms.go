// Package perms names the operator grants of the controller and checks a
// request against several of them.
//
// Every grant is in the PLAYOUT module, so PLAYOUT:ADMIN holds them all
// (the framework's module-administrator rule) and CORE:ADMIN holds
// everything. Each grant is declared by the module whose pages it guards.
//
//   - PLAYOUT:MEDIA uploads and deletes media.
//   - PLAYOUT:PLAYLIST builds playlists.
//   - PLAYOUT:PAGE saves web pages.
//   - PLAYOUT:CONTROL sets a target's content and the fallback graphic.
//   - PLAYOUT:OVERRIDE sets and clears interventions, blank included.
//   - PLAYOUT:DISPLAYS manages displays, groups, and display tokens.
//
// Accounts and their grants are CORE:ADMIN's (the Users page).
package perms

import (
	"errors"
	"net/http"

	"github.com/the-maldridge/webapp"
	"github.com/the-maldridge/webapp/auth"
)

// Module is the permission module of every operator grant.
const Module = "playout"

// The operator grants.
var (
	Media    = auth.P(Module, "media")
	Playlist = auth.P(Module, "playlist")
	Page     = auth.P(Module, "page")
	Control  = auth.P(Module, "control")
	Override = auth.P(Module, "override")
	Displays = auth.P(Module, "displays")

	// Admin holds every operator grant, though not account management.
	Admin = auth.P(Module, auth.GrantAdmin)
)

// Operator is every operator grant: holding any of them is what makes an
// account an operator (the dashboard, viewing media).
var Operator = []auth.Perm{Media, Playlist, Page, Control, Override, Displays}

// ErrForbidden is the refusal of AnyOf.
var ErrForbidden = errors.New("you do not have permission to do that")

// Any reports whether the request's principal holds at least one of ps.
func Any(r *http.Request, ps ...auth.Perm) bool {
	for _, p := range ps {
		if auth.HasPerm(r, p) {
			return true
		}
	}
	return false
}

// AnyOf guards h on any one of ps, for pages shared by several grants
// (Guarded takes one). An anonymous request is sent to sign in, like a
// guard's; a signed-in one holding none of ps is refused with 403.
func AnyOf(a *webapp.App, h http.HandlerFunc, ps ...auth.Perm) http.HandlerFunc {
	return a.RequireLogin()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !Any(r, ps...) {
			a.Fail(w, r, http.StatusForbidden, ErrForbidden)
			return
		}
		h(w, r)
	})).ServeHTTP
}
