package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/the-maldridge/webapp"
	"github.com/the-maldridge/webapp/auth"
	"github.com/the-maldridge/webapp/webapptest"

	mediamod "github.com/the-maldridge/playout/internal/controller/modules/media"
)

func newTestApp(t *testing.T) *webapptest.App {
	t.Helper()
	return newTestAppWith(t, Config{DataDir: t.TempDir()})
}

// newTestAppWith builds the controller for a test with cfg, plus extra
// webapp options.
func newTestAppWith(t *testing.T, cfg Config, extra ...webapp.Option) *webapptest.App {
	t.Helper()
	a := webapptest.NewApp(t, append(WebOptions(cfg), extra...)...)
	a.InstallAuth()
	Routes(a.App)
	stopMedia(t, a)
	return a
}

// stopMedia stops the ingest worker when the test ends, before the
// database it writes to is closed.
func stopMedia(t *testing.T, a *webapptest.App) {
	t.Helper()
	if v, ok := a.Module(mediamod.Name); ok {
		t.Cleanup(v.(*mediamod.Library).Close)
	}
}

// signInAdmin gives the test client an administrator session and a CSRF
// token bound to it. The token must be minted after signing in, because it
// is bound to the identity it was minted for.
func signInAdmin(t *testing.T, a *webapptest.App) {
	t.Helper()
	a.SignIn("admin", auth.CoreAdmin().String())
	if resp := a.Get("/login"); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /login to mint a CSRF token = %d", resp.StatusCode)
	}
}

// bearer issues a request with only a bearer token: no cookies, so the
// client's own session cannot take precedence over the token.
func bearer(a *webapptest.App, method, path, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	a.Handler.ServeHTTP(rec, req)
	return rec
}

func TestHomeRequiresAdmin(t *testing.T) {
	a := newTestApp(t)

	resp := a.Get("/")
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Fatalf("anonymous GET / = %d to %q, want 303 to /login", resp.StatusCode, resp.Header.Get("Location"))
	}

	a.SignIn("visitor")
	resp = a.Get("/")
	if body := webapptest.Body(t, resp); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin GET / = %d, want 403: %s", resp.StatusCode, body)
	}

	a.SignOut()
	signInAdmin(t, a)
	resp = a.Get("/")
	body := webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin GET / = %d, body: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, SiteTitle) {
		t.Errorf("GET / does not contain %q:\n%s", SiteTitle, body)
	}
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

func TestBootstrapLogin(t *testing.T) {
	// The production path: the bootstrap account signs in through the real
	// login form and reaches the admin pages.
	a := newTestApp(t)
	cfg := Config{DataDir: t.TempDir(), BootstrapIdentity: "Ada", BootstrapPassword: "correct horse battery"}
	if err := bootstrap(t.Context(), a.Auth, cfg); err != nil {
		t.Fatal(err)
	}
	// Idempotent on a second boot.
	if err := bootstrap(t.Context(), a.Auth, cfg); err != nil {
		t.Fatalf("second bootstrap: %v", err)
	}
	a.Get("/login")
	resp := a.PostForm("/login", "username=ada&password=correct+horse+battery")
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login = %d, want 303", resp.StatusCode)
	}
	resp = a.Get("/displays/")
	if body := webapptest.Body(t, resp); resp.StatusCode != http.StatusOK {
		t.Fatalf("bootstrap admin GET /displays/ = %d: %s", resp.StatusCode, body)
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
