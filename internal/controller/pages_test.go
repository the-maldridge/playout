package controller

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/the-maldridge/webapp/webapptest"

	"github.com/the-maldridge/playout/internal/controller/modules/control"
	"github.com/the-maldridge/playout/internal/controller/service"
)

// TestPagesUI saves a page through the forms, shows it from the control
// page, edits it (which reaches the player showing it), and deletes it once
// it is no longer showing.
func TestPagesUI(t *testing.T) {
	la := newLiveApp(t)
	signInAdmin(t, la.App)

	resp := la.PostFormValues("/pages/new", url.Values{"name": {"Sales"}, "url": {"https://sales.example/"}, "navigate": {"1"}})
	if body := webapptest.Body(t, resp); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create = %d:\n%s", resp.StatusCode, body)
	}
	ps, err := la.svc.ListPages(t.Context())
	if err != nil || len(ps) != 1 || ps[0].Name != "Sales" || !ps[0].Navigate {
		t.Fatalf("pages %+v %v", ps, err)
	}
	id := strconv.FormatUint(uint64(ps[0].ID), 10)
	body := webapptest.Body(t, la.Get("/pages/"))
	for _, want := range []string{"Sales", "https://sales.example/", "full navigation", `href="/pages/` + id + `"`} {
		if !strings.Contains(body, want) {
			t.Errorf("list lacks %q", want)
		}
	}

	// Rejected input re-renders with what was entered.
	for name, tc := range map[string]struct {
		v    url.Values
		want string
	}{
		"javascript url": {url.Values{"name": {"X"}, "url": {"javascript:alert(1)"}}, "http"},
		"file url":       {url.Values{"name": {"X"}, "url": {"file:///etc/passwd"}}, "http"},
		"no name":        {url.Values{"url": {"https://x.example/"}}, "needs a name"},
		"same name":      {url.Values{"name": {"Sales"}, "url": {"https://x.example/"}}, "already exists"},
	} {
		resp := la.PostFormValues("/pages/new", tc.v)
		body := webapptest.Body(t, resp)
		if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, tc.want) {
			t.Errorf("%s: %d, want 422 with %q", name, resp.StatusCode, tc.want)
		}
		if u := tc.v.Get("url"); !strings.Contains(body, `value="`+u+`"`) {
			t.Errorf("%s: the URL was not kept", name)
		}
	}

	// Shown on a display from the control page.
	token := createDisplay(t, la.App, "east")
	f := la.start(t, "east", token, nil)
	f.state(t)
	resp = la.PostFormValues(control.Path, url.Values{"target": {"display:east"}, "layer": {"content"}, "action": {"page"}, "page_id": {id}})
	if body := webapptest.Body(t, resp); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("control = %d:\n%s", resp.StatusCode, body)
	}
	if st, _ := f.switched(t); pageOf(st) != "https://sales.example/" || !st.Page.Navigate {
		t.Fatalf("shown %+v", st)
	}
	body = webapptest.Body(t, la.Get(control.Path))
	if !strings.Contains(body, "Sales (https://sales.example/, full navigation)") {
		t.Error("control page does not list the page as set")
	}

	// An edit reaches the player.
	resp = la.PostFormValues("/pages/"+id, url.Values{"name": {"Sales"}, "url": {"https://sales.example/v2"}})
	if body := webapptest.Body(t, resp); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("edit = %d:\n%s", resp.StatusCode, body)
	}
	if st := f.state(t); pageOf(st) != "https://sales.example/v2" || st.Page.Navigate {
		t.Errorf("after the edit %+v", st)
	}
	resp = la.PostFormValues("/pages/"+id, url.Values{"name": {"Sales"}, "url": {"ftp://x/"}})
	if body := webapptest.Body(t, resp); resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, `value="ftp://x/"`) {
		t.Errorf("bad edit = %d", resp.StatusCode)
	}

	// Delete is refused while it shows, then works.
	resp = la.PostFormValues("/pages/"+id+"/delete", url.Values{})
	if body := webapptest.Body(t, resp); resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "in use") {
		t.Errorf("delete while showing = %d", resp.StatusCode)
	}
	if _, _, err := la.svc.ClearScope(t.Context(), "display:east", service.LayerContent); err != nil {
		t.Fatal(err)
	}
	resp = la.PostFormValues("/pages/"+id+"/delete", url.Values{})
	if body := webapptest.Body(t, resp); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("delete = %d:\n%s", resp.StatusCode, body)
	}
	resp = la.Get("/pages/" + id)
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("deleted page = %d", resp.StatusCode)
	}

	// Admin only, with CSRF.
	resp = la.PostFormNoCSRF("/pages/new", "name=Y&url=https%3A%2F%2Fy.example%2F")
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("without CSRF = %d", resp.StatusCode)
	}
	if rec := bearer(la.App, http.MethodGet, "/pages/", token); rec.Code != http.StatusForbidden {
		t.Errorf("display token on /pages/ = %d", rec.Code)
	}
}
