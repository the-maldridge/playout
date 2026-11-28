package controller

import (
	"net/http"
	"strings"
	"testing"

	"github.com/the-maldridge/webapp/webapptest"
)

func newTestApp(t *testing.T) *webapptest.App {
	t.Helper()
	a := webapptest.NewApp(t, WebOptions(Config{DataDir: t.TempDir()})...)
	a.InstallAuth()
	Routes(a.App)
	return a
}

func TestHomeRenders(t *testing.T) {
	a := newTestApp(t)

	resp := a.Get("/")
	body := webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / = %d, body: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, SiteTitle) {
		t.Errorf("GET / does not contain %q:\n%s", SiteTitle, body)
	}
	// The Bulma theme, not the builtin one, is rendering.
	if !strings.Contains(body, "bulma.min.css") {
		t.Errorf("GET / is not rendered with the bulma theme:\n%s", body)
	}
}

func TestLoginPageRenders(t *testing.T) {
	a := newTestApp(t)
	resp := a.Get("/login")
	if body := webapptest.Body(t, resp); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /login = %d, body: %s", resp.StatusCode, body)
	}
}

func TestConfigValidate(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		ok   bool
	}{
		{"defaults", Config{DataDir: "x"}, true},
		{"no data dir", Config{}, false},
		{"identity only", Config{DataDir: "x", BootstrapIdentity: "ada"}, false},
		{"password only", Config{DataDir: "x", BootstrapPassword: "pw"}, false},
		{"both", Config{DataDir: "x", BootstrapIdentity: "ada", BootstrapPassword: "pw"}, true},
	}
	for _, c := range cases {
		if err := c.cfg.Validate(); (err == nil) != c.ok {
			t.Errorf("%s: Validate() = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}
