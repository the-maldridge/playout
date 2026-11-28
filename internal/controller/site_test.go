package controller

import (
	"bytes"
	"io/fs"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/the-maldridge/webapp/webapptest"
)

// iconLink finds the theme's icon link in a page.
var iconLink = regexp.MustCompile(`<link rel="icon" href="([^"]+)">`)

// TestFavicon checks that every kind of page links the icon, and that the
// linked SVG and /favicon.ico are served to anyone.
func TestFavicon(t *testing.T) {
	a := newTestApp(t)

	login := webapptest.Body(t, a.Get("/login"))
	m := iconLink.FindStringSubmatch(login)
	if m == nil {
		t.Fatalf("the sign-in page links no icon:\n%s", login)
	}
	href := strings.ReplaceAll(m[1], "&amp;", "&")
	if !strings.HasPrefix(href, "/static/"+StaticNamespace+"/"+faviconSVG) {
		t.Errorf("icon href %q", href)
	}

	resp := a.Get(href)
	body := webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "image/svg+xml") ||
		!strings.Contains(body, "<svg") {
		t.Errorf("GET %s = %d %q", href, resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	resp = a.Get("/favicon.ico")
	body = webapptest.Body(t, resp)
	want, err := fs.ReadFile(staticFiles(), faviconICO)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/x-icon" || !bytes.Equal([]byte(body), want) {
		t.Errorf("GET /favicon.ico = %d %q, %d bytes", resp.StatusCode, resp.Header.Get("Content-Type"), len(body))
	}

	// An admin page and an error page link it too.
	signInAdmin(t, a)
	if !iconLink.MatchString(webapptest.Body(t, a.Get("/displays/"))) {
		t.Error("an admin page links no icon")
	}
	resp = a.Get("/no-such-page")
	if body := webapptest.Body(t, resp); resp.StatusCode != http.StatusNotFound || !iconLink.MatchString(body) {
		t.Errorf("the not-found page (%d) links no icon", resp.StatusCode)
	}
}
