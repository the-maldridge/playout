package controller

import (
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/the-maldridge/webapp/auth"
	"github.com/the-maldridge/webapp/webapptest"

	"github.com/the-maldridge/playout/internal/controller/modules/control"
	"github.com/the-maldridge/playout/internal/controller/modules/users"
	"github.com/the-maldridge/playout/internal/controller/perms"
	"github.com/the-maldridge/playout/internal/controller/service"
)

// signInAs gives the client a session holding groups, and a CSRF token
// bound to it.
func signInAs(t *testing.T, a *webapptest.App, identity string, groups ...string) {
	t.Helper()
	a.SignOut()
	a.SignIn(identity, groups...)
	if resp := a.Get("/login"); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /login to mint a CSRF token = %d", resp.StatusCode)
	}
}

// TestPermissionMatrix checks which pages each grant opens, and that the
// navigation links exactly those.
func TestPermissionMatrix(t *testing.T) {
	a := newTestApp(t)
	pages := map[string]string{ // path → nav label
		"/": "", "/media/": "Media", "/playlists/": "Playlists", "/pages/": "Pages",
		control.Path: "Control", control.OverridePath: "Override",
		"/displays/": "Displays", "/groups/": "Groups", users.Path: "Users",
	}
	every := []string{"/", "/media/", "/playlists/", "/pages/", control.Path, control.OverridePath, "/displays/", "/groups/"}
	for _, c := range []struct {
		group string
		open  []string
	}{
		{"", nil},
		{perms.Media.String(), []string{"/", "/media/"}},
		{perms.Playlist.String(), []string{"/", "/playlists/"}},
		{perms.Page.String(), []string{"/", "/pages/"}},
		{perms.Control.String(), []string{"/", control.Path}},
		{perms.Override.String(), []string{"/", control.OverridePath}},
		{perms.Displays.String(), []string{"/", "/displays/", "/groups/"}},
		{perms.Admin.String(), every},
		{auth.CoreAdmin().String(), append(slices.Clone(every), users.Path)},
	} {
		t.Run(cmpLabel(c.group), func(t *testing.T) {
			var groups []string
			if c.group != "" {
				groups = []string{c.group}
			}
			signInAs(t, a, "someone", groups...)
			var nav string
			for path := range pages {
				resp := a.Get(path)
				body := webapptest.Body(t, resp)
				want := http.StatusForbidden
				if slices.Contains(c.open, path) {
					want = http.StatusOK
				}
				if resp.StatusCode != want {
					t.Errorf("GET %s = %d, want %d", path, resp.StatusCode, want)
				}
				if path == "/" && resp.StatusCode == http.StatusOK {
					nav = body
				}
			}
			for path, label := range pages {
				if label == "" || nav == "" {
					continue
				}
				link := regexp.MustCompile(`class="navbar-item[^"]*"\s+href="` + regexp.QuoteMeta(path) + `"[^>]*>\s*` + label + `\s*</a>`)
				if shown, want := link.MatchString(nav), slices.Contains(c.open, path); shown != want {
					t.Errorf("nav link %s shown = %t, want %t", label, shown, want)
				}
			}
		})
	}
}

func cmpLabel(group string) string {
	if group == "" {
		return "none"
	}
	return group
}

// TestControlAndOverrideLayers checks that the page, not the form, decides
// the layer: Control sets content and the fallback, Override sets
// interventions, and a forged layer field changes neither.
func TestControlAndOverrideLayers(t *testing.T) {
	a := newTestApp(t)
	svc := stateService(t, a)
	pg, err := svc.CreatePage(t.Context(), service.PageInput{Name: "Board", URL: "https://example.com/"})
	if err != nil {
		t.Fatal(err)
	}
	pageID := strconv.FormatUint(uint64(pg.ID), 10)
	post := func(path, action string) int {
		t.Helper()
		v := url.Values{"target": {service.ScopeAll}, "action": {action}, "page_id": {pageID}}
		// A forged field: the page must ignore it.
		if path == control.Path {
			v.Set("layer", service.LayerIntervention)
		} else {
			v.Set("layer", service.LayerContent)
		}
		resp := a.PostFormValues(path, v)
		webapptest.Body(t, resp)
		return resp.StatusCode
	}
	layers := func() []string {
		t.Helper()
		scopes, err := svc.ListScopes(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, sc := range scopes {
			out = append(out, sc.Layer)
		}
		slices.Sort(out)
		return out
	}

	signInAs(t, a, "ops", perms.Control.String())
	if got := post(control.Path, control.ActionPage); got != http.StatusSeeOther {
		t.Fatalf("CONTROL show page = %d", got)
	}
	if got := post(control.Path, control.ActionFallback); got != http.StatusSeeOther {
		t.Errorf("CONTROL fallback = %d", got)
	}
	if got := post(control.OverridePath, control.ActionBlank); got != http.StatusForbidden {
		t.Errorf("CONTROL on /override = %d, want 403", got)
	}
	if got := layers(); !slices.Equal(got, []string{service.LayerContent}) {
		t.Fatalf("layers after CONTROL = %v, want content only", got)
	}

	signInAs(t, a, "duty", perms.Override.String())
	body := webapptest.Body(t, a.Get(control.OverridePath))
	if strings.Contains(body, `<form method="post" action="/override">`) {
		t.Error("the override page offers to clear the content row")
	}
	if got := post(control.OverridePath, control.ActionBlank); got != http.StatusSeeOther {
		t.Errorf("OVERRIDE blank = %d", got)
	}
	if got := layers(); !slices.Equal(got, []string{service.LayerContent, service.LayerIntervention}) {
		t.Errorf("layers after OVERRIDE = %v, want content and intervention", got)
	}
	body = webapptest.Body(t, a.Get(control.OverridePath))
	if !strings.Contains(body, `<form method="post" action="/override">`) {
		t.Error("the override page does not offer to clear the intervention")
	}
	if got := post(control.OverridePath, control.ActionClear); got != http.StatusSeeOther {
		t.Errorf("OVERRIDE clear = %d", got)
	}
	if got := post(control.Path, control.ActionClear); got != http.StatusForbidden {
		t.Errorf("OVERRIDE on /control = %d, want 403", got)
	}
	if got := layers(); !slices.Equal(got, []string{service.LayerContent}) {
		t.Errorf("layers at the end = %v, want content only", got)
	}
}

// TestMediaFilesForOperators checks that any operator grant can load an
// asset (pages show thumbnails), and that a principal with none cannot.
func TestMediaFilesForOperators(t *testing.T) {
	a := newTestApp(t)
	signInAs(t, a, "uploader", perms.Media.String())
	img := testJPEG(t, 20, 20, 7)
	webapptest.Body(t, uploadFiles(t, a, upload{"p.jpg", img}))
	library(t, a).Wait()
	path := "/media/" + hexSum(img) + ".jpg"

	for _, g := range perms.Operator {
		signInAs(t, a, "op", g.String())
		if resp := a.Get(path); webapptest.Body(t, resp) != string(img) || resp.StatusCode != http.StatusOK {
			t.Errorf("%s GET asset = %d", g, resp.StatusCode)
		}
	}
	signInAs(t, a, "nobody")
	if resp := a.Get(path); webapptest.Body(t, resp) == string(img) || resp.StatusCode != http.StatusForbidden {
		t.Errorf("GET asset with no grant = %d, want 403", resp.StatusCode)
	}
}

// TestUsersPage creates an account, grants it a permission, signs in as it,
// and checks that an administrator cannot lock themselves out.
func TestUsersPage(t *testing.T) {
	a := newTestApp(t)
	a.Account("root", "correct horse battery", auth.CoreAdmin().String())
	signInAs(t, a, "root", auth.CoreAdmin().String())

	for _, id := range []string{"display-lobby", "two words", ""} {
		resp := a.PostFormValues("/users/new", url.Values{"identity": {id}, "password": {"long enough password"}})
		if body := webapptest.Body(t, resp); resp.StatusCode != http.StatusUnprocessableEntity && resp.StatusCode != http.StatusBadRequest {
			t.Errorf("create %q = %d:\n%s", id, resp.StatusCode, body)
		}
	}
	resp := a.PostFormValues("/users/new", url.Values{"identity": {" Ops "}, "password": {"short"}})
	if body := webapptest.Body(t, resp); !strings.Contains(body, "the password must be at least") {
		t.Errorf("a short password was not explained (%d):\n%s", resp.StatusCode, body)
	}
	resp = a.PostFormValues("/users/new", url.Values{"identity": {" Ops "}, "password": {"ops password 1"}})
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != users.AccountPath+"?identity=ops" {
		t.Fatalf("create ops = %d to %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if page := webapptest.Body(t, a.Follow(resp)); !strings.Contains(page, `value="PLAYOUT:OVERRIDE"`) {
		t.Fatalf("the account page does not offer PLAYOUT:OVERRIDE:\n%s", page)
	}

	save := func(identity string, extra url.Values) {
		t.Helper()
		v := url.Values{"identity": {identity}, "action": {users.ActionSave}}
		for k, vs := range extra {
			v[k] = vs
		}
		resp := a.PostFormValues(users.AccountPath, v)
		if body := webapptest.Body(t, resp); resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("save %s = %d:\n%s", identity, resp.StatusCode, body)
		}
	}
	save("ops", url.Values{"role": {perms.Override.String(), "CORE:BOGUS"}})
	groups, err := a.Auth.Groups(t.Context(), "ops")
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 {
		t.Errorf("ops holds %v, want only PLAYOUT:OVERRIDE", groups)
	}
	if _, ok := groups[perms.Override.String()]; !ok {
		t.Errorf("ops holds %v, want PLAYOUT:OVERRIDE", groups)
	}

	// Unticking everything and ticking Disabled for oneself changes nothing.
	save("root", url.Values{"disabled": {"1"}})
	if ok, _ := a.Auth.HasPerm(t.Context(), "root", auth.CoreAdmin()); !ok {
		t.Error("root removed its own CORE:ADMIN")
	}
	if acct, _ := a.Auth.Account(t.Context(), "root"); acct.Disabled {
		t.Error("root disabled itself")
	}

	// The new account signs in with what it was given.
	a.SignOut()
	resp = a.PostFormValues("/login", url.Values{auth.UsernameField: {"ops"}, "password": {"ops password 1"}})
	if webapptest.Body(t, resp); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("ops sign in = %d", resp.StatusCode)
	}
	for path, want := range map[string]int{"/": http.StatusOK, control.OverridePath: http.StatusOK, control.Path: http.StatusForbidden, "/media/": http.StatusForbidden, users.Path: http.StatusForbidden} {
		resp := a.Get(path)
		if webapptest.Body(t, resp); resp.StatusCode != want {
			t.Errorf("ops GET %s = %d, want %d", path, resp.StatusCode, want)
		}
	}

	// Disabled, it cannot sign in again.
	signInAs(t, a, "root", auth.CoreAdmin().String())
	save("ops", url.Values{"role": {perms.Override.String()}, "disabled": {"1"}})
	a.SignOut()
	resp = a.PostFormValues("/login", url.Values{auth.UsernameField: {"ops"}, "password": {"ops password 1"}})
	if webapptest.Body(t, resp); resp.StatusCode == http.StatusSeeOther {
		t.Error("a disabled account signed in")
	}
}
