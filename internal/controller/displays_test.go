package controller

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/the-maldridge/webapp/webapptest"

	"github.com/the-maldridge/playout/internal/controller/modules/state"
	"github.com/the-maldridge/playout/internal/controller/service"
)

var tokenRE = regexp.MustCompile(`id="token" type="text" value="([^"]+)"`)

// stateService returns the application's domain service.
func stateService(t *testing.T, a *webapptest.App) *service.Service {
	t.Helper()
	v, ok := a.Module(state.Name)
	if !ok {
		t.Fatal("state module not loaded")
	}
	return v.(*service.Service)
}

// createGroup adds a group through the UI and returns its ID as the form
// value the display dropdown submits.
func createGroup(t *testing.T, a *webapptest.App, name string) string {
	t.Helper()
	resp := a.PostFormValues("/groups/new", url.Values{"name": {name}})
	if body := webapptest.Body(t, resp); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create group %s = %d: %s", name, resp.StatusCode, body)
	}
	groups, err := stateService(t, a).ListGroups(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range groups {
		if g.Name == name {
			return strconv.FormatUint(uint64(g.ID), 10)
		}
	}
	t.Fatalf("group %s not found after creating it", name)
	return ""
}

// createDisplay posts the add-display form and returns the token shown.
// groupIDs are the checked group boxes.
func createDisplay(t *testing.T, a *webapptest.App, id string, groupIDs ...string) string {
	t.Helper()
	resp := a.PostFormValues("/displays/new", url.Values{
		"id": {id}, "name": {"Display " + id}, "group_ids": groupIDs, "enabled": {"true"},
	})
	body := webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create %s = %d: %s", id, resp.StatusCode, body)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("token page Cache-Control = %q, want no-store", cc)
	}
	m := tokenRE.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no token on the created page:\n%s", body)
	}
	return m[1]
}

func whoami(t *testing.T, a *webapptest.App, token string) (int, string) {
	t.Helper()
	rec := bearer(a, http.MethodGet, "/api/whoami", token)
	if rec.Code != http.StatusOK {
		return rec.Code, ""
	}
	var out struct {
		DisplayID string `json:"display_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("whoami body %q: %v", rec.Body.String(), err)
	}
	return rec.Code, out.DisplayID
}

func TestAnonymousIsRefused(t *testing.T) {
	a := newTestApp(t)
	for _, path := range []string{"/displays/", "/displays/new", "/displays/x/edit"} {
		resp := a.Get(path)
		webapptest.Body(t, resp)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("anonymous GET %s = %d, want 401", path, resp.StatusCode)
		}
	}
	resp := a.PostFormNoCSRF("/displays/new", "id=sneaky&name=x&enabled=true")
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		t.Errorf("anonymous POST /displays/new = %d, want 401 or 403", resp.StatusCode)
	}
	if code, _ := whoami(t, a, ""); code != http.StatusUnauthorized {
		t.Errorf("anonymous whoami = %d, want 401", code)
	}
	if code, _ := whoami(t, a, "not-a-real-token"); code != http.StatusUnauthorized {
		t.Errorf("bogus token whoami = %d, want 401", code)
	}

	// A signed-in non-administrator is forbidden rather than unknown.
	a.SignIn("visitor")
	resp = a.Get("/displays/")
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("non-admin GET /displays/ = %d, want 403", resp.StatusCode)
	}
}

func TestDisplayTokenLifecycle(t *testing.T) {
	a := newTestApp(t)
	signInAdmin(t, a)

	lobby := createGroup(t, a, "Lobby")
	token := createDisplay(t, a, "Lobby-1", lobby)

	// The token authenticates as the display, normalized.
	if code, id := whoami(t, a, token); code != http.StatusOK || id != "lobby-1" {
		t.Fatalf("whoami = %d %q, want 200 lobby-1", code, id)
	}

	// The list shows the display and only a prefix of its token.
	resp := a.Get("/displays/")
	body := webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "lobby-1") {
		t.Fatalf("list = %d:\n%s", resp.StatusCode, body)
	}
	if strings.Contains(body, token) {
		t.Error("the list page shows the full token")
	}
	// Nor does the edit page.
	resp = a.Get("/displays/lobby-1/edit")
	if body := webapptest.Body(t, resp); resp.StatusCode != http.StatusOK || strings.Contains(body, token) {
		t.Errorf("edit page = %d, contains token: %v", resp.StatusCode, strings.Contains(body, token))
	}

	// The display token is not an administrator.
	for _, path := range []string{"/", "/displays/", "/displays/new"} {
		if rec := bearer(a, http.MethodGet, path, token); rec.Code != http.StatusForbidden {
			t.Errorf("display token GET %s = %d, want 403", path, rec.Code)
		}
	}
	// And an administrator's session is not a display.
	resp = a.Get("/api/whoami")
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("admin session whoami = %d, want 403", resp.StatusCode)
	}

	// Disabling rejects the token at once; enabling restores it.
	edit := func(enabled bool) {
		t.Helper()
		v := url.Values{"id": {"lobby-1"}, "name": {"Lobby"}, "group_ids": {lobby}}
		if enabled {
			v.Set("enabled", "true")
		}
		resp := a.PostFormValues("/displays/lobby-1/edit", v)
		if body := webapptest.Body(t, resp); resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("edit enabled=%v = %d: %s", enabled, resp.StatusCode, body)
		}
	}
	edit(false)
	if code, _ := whoami(t, a, token); code != http.StatusForbidden {
		t.Errorf("disabled display whoami = %d, want 403", code)
	}
	edit(true)
	if code, _ := whoami(t, a, token); code != http.StatusOK {
		t.Errorf("re-enabled display whoami = %d, want 200", code)
	}

	// Replacing the token revokes the old one.
	resp = a.PostForm("/displays/lobby-1/token", "")
	body = webapptest.Body(t, resp)
	m := tokenRE.FindStringSubmatch(body)
	if resp.StatusCode != http.StatusOK || m == nil {
		t.Fatalf("rotate = %d:\n%s", resp.StatusCode, body)
	}
	newToken := m[1]
	if newToken == token {
		t.Fatal("rotation returned the same token")
	}
	if code, _ := whoami(t, a, token); code != http.StatusUnauthorized {
		t.Errorf("old token after rotation = %d, want 401", code)
	}
	if code, id := whoami(t, a, newToken); code != http.StatusOK || id != "lobby-1" {
		t.Errorf("new token = %d %q", code, id)
	}

	// Deleting revokes everything.
	resp = a.PostForm("/displays/lobby-1/delete", "")
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("delete = %d", resp.StatusCode)
	}
	if code, _ := whoami(t, a, newToken); code != http.StatusUnauthorized {
		t.Errorf("token after delete = %d, want 401", code)
	}
	resp = a.Get("/displays/lobby-1/edit")
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("deleted display edit page = %d, want 404", resp.StatusCode)
	}

	// Recreating the same ID issues a fresh token; the old ones stay dead.
	again := createDisplay(t, a, "lobby-1")
	if code, _ := whoami(t, a, again); code != http.StatusOK {
		t.Errorf("recreated display token = %d", code)
	}
	if code, _ := whoami(t, a, newToken); code != http.StatusUnauthorized {
		t.Errorf("pre-delete token after recreation = %d, want 401", code)
	}
}

func TestDisplayFormsRequireCSRF(t *testing.T) {
	a := newTestApp(t)
	signInAdmin(t, a)
	createDisplay(t, a, "keep")

	posts := map[string]string{
		"/displays/new":         "id=forged&name=Forged&enabled=true",
		"/displays/keep/edit":   "id=keep&name=Changed",
		"/displays/keep/token":  "",
		"/displays/keep/delete": "",
	}
	for path, body := range posts {
		resp := a.PostFormNoCSRF(path, body)
		webapptest.Body(t, resp)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("POST %s without CSRF = %d, want 403", path, resp.StatusCode)
		}
	}
	// Nothing happened.
	resp := a.Get("/displays/")
	body := webapptest.Body(t, resp)
	if strings.Contains(body, "forged") || strings.Contains(body, "Changed") || !strings.Contains(body, "keep") {
		t.Errorf("a forged POST took effect:\n%s", body)
	}
}

func TestGroupsUI(t *testing.T) {
	a := newTestApp(t)

	resp := a.Get("/groups/")
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("anonymous GET /groups/ = %d, want 401", resp.StatusCode)
	}

	signInAdmin(t, a)
	lobby := createGroup(t, a, "Front lobby")
	cafe := createGroup(t, a, "Cafe")

	box := func(id string, checked bool) string {
		s := `name="group_ids" value="` + id + `"`
		if checked {
			return s + " checked>"
		}
		return s + ">"
	}

	// The add-display form offers every group as an unchecked box.
	body := webapptest.Body(t, a.Get("/displays/new"))
	for _, want := range []string{box(lobby, false), box(cafe, false), "Front lobby", "Cafe"} {
		if !strings.Contains(body, want) {
			t.Errorf("add form lacks %s:\n%s", want, body)
		}
	}

	// A display can be in several groups.
	createDisplay(t, a, "east", lobby, cafe)
	body = webapptest.Body(t, a.Get("/displays/east/edit"))
	if !strings.Contains(body, box(lobby, true)) || !strings.Contains(body, box(cafe, true)) {
		t.Errorf("edit form does not check both groups:\n%s", body)
	}
	body = webapptest.Body(t, a.Get("/displays/"))
	if !strings.Contains(body, ">Front lobby</a>") || !strings.Contains(body, ">Cafe</a>") {
		t.Errorf("list does not show both group names:\n%s", body)
	}

	// Unchecking a box leaves that group; the other stays.
	resp = a.PostFormValues("/displays/east/edit", url.Values{
		"id": {"east"}, "name": {"East"}, "group_ids": {lobby}, "enabled": {"true"},
	})
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("edit groups = %d", resp.StatusCode)
	}
	body = webapptest.Body(t, a.Get("/displays/east/edit"))
	if !strings.Contains(body, box(lobby, true)) || !strings.Contains(body, box(cafe, false)) {
		t.Errorf("after leaving Cafe:\n%s", body)
	}
	if body := webapptest.Body(t, a.Get("/groups/"+cafe+"/edit")); strings.Contains(body, "<code>east</code>") {
		t.Error("Cafe still lists east as a member")
	}

	// Duplicate names are refused, ignoring case.
	resp = a.PostFormValues("/groups/new", url.Values{"name": {"front LOBBY"}})
	body = webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "already exists") {
		t.Errorf("duplicate group = %d:\n%s", resp.StatusCode, body)
	}

	// Rename.
	resp = a.PostFormValues("/groups/"+lobby+"/edit", url.Values{"name": {"Lobby"}})
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("rename = %d", resp.StatusCode)
	}
	body = webapptest.Body(t, a.Get("/displays/east/edit"))
	if i := strings.Index(body, box(lobby, true)); i < 0 || !strings.Contains(body[i:], "Lobby") || strings.Contains(body, "Front lobby") {
		t.Errorf("renamed group not shown on the display:\n%s", body)
	}

	// A group with displays cannot be deleted; the page says why.
	resp = a.PostForm("/groups/"+lobby+"/delete", "")
	body = webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "remove them from it first") {
		t.Errorf("delete non-empty group = %d:\n%s", resp.StatusCode, body)
	}
	// An empty one can.
	resp = a.PostForm("/groups/"+cafe+"/delete", "")
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("delete empty group = %d", resp.StatusCode)
	}
	resp = a.Get("/groups/" + cafe + "/edit")
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("deleted group page = %d, want 404", resp.StatusCode)
	}
	resp = a.Get("/groups/not-a-number/edit")
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusNotFound {
		t.Errorf("malformed group id = %d, want 400 or 404", resp.StatusCode)
	}

	// Group forms require CSRF like every other form.
	for path, form := range map[string]string{
		"/groups/new":                  "name=Forged",
		"/groups/" + lobby + "/edit":   "name=Forged",
		"/groups/" + lobby + "/delete": "",
	} {
		resp := a.PostFormNoCSRF(path, form)
		webapptest.Body(t, resp)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("POST %s without CSRF = %d, want 403", path, resp.StatusCode)
		}
	}
	if body := webapptest.Body(t, a.Get("/groups/")); strings.Contains(body, "Forged") {
		t.Error("a forged group POST took effect")
	}
}

func TestDisplayFormValidation(t *testing.T) {
	a := newTestApp(t)
	signInAdmin(t, a)
	createDisplay(t, a, "taken")

	cases := []struct {
		name string
		form url.Values
		want string
	}{
		{"bad id", url.Values{"id": {"no spaces"}, "name": {"x"}}, "display id"},
		{"no name", url.Values{"id": {"fine"}, "name": {""}}, "needs a name"},
		{"unknown group", url.Values{"id": {"fine"}, "name": {"x"}, "group_ids": {"4242"}}, "does not exist"},
		{"garbage group", url.Values{"id": {"fine"}, "name": {"x"}, "group_ids": {"lobby"}}, "Choose groups"},
		{"duplicate", url.Values{"id": {"TAKEN"}, "name": {"x"}}, "already exists"},
	}
	for _, c := range cases {
		resp := a.PostFormValues("/displays/new", c.form)
		body := webapptest.Body(t, resp)
		if resp.StatusCode != http.StatusUnprocessableEntity {
			t.Errorf("%s: status %d, want 422", c.name, resp.StatusCode)
			continue
		}
		if !strings.Contains(body, c.want) || !strings.Contains(body, "not saved") {
			t.Errorf("%s: re-rendered form lacks %q:\n%s", c.name, c.want, body)
		}
		if tokenRE.MatchString(body) {
			t.Errorf("%s: a rejected form showed a token", c.name)
		}
	}
}
