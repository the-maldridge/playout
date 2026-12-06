package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/the-maldridge/webapp/webapptest"
)

// provision posts a provisioning request with only a bearer token, and
// returns the status and any display token.
func provision(t *testing.T, a *webapptest.App, token, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/provision", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	a.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return rec.Code, ""
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Token == "" {
		t.Fatalf("provision body %q: %v", rec.Body.String(), err)
	}
	return rec.Code, out.Token
}

func provisioningToken(t *testing.T, a *webapptest.App) string {
	t.Helper()
	resp := a.PostForm("/displays/provision-token", "")
	body := webapptest.Body(t, resp)
	m := tokenRE.FindStringSubmatch(body)
	if resp.StatusCode != http.StatusOK || m == nil {
		t.Fatalf("create provisioning token = %d:\n%s", resp.StatusCode, body)
	}
	return m[1]
}

func TestProvisioning(t *testing.T) {
	a := newTestApp(t)
	signInAdmin(t, a)
	key := provisioningToken(t, a)

	code, first := provision(t, a, key, `{"display_id":"CB-1","name":"Lobby"}`)
	if code != http.StatusOK {
		t.Fatalf("provision new = %d", code)
	}
	if code, id := whoami(t, a, first); code != http.StatusOK || id != "cb-1" {
		t.Fatalf("whoami = %d %q, want 200 cb-1", code, id)
	}

	// Never connected: a retried install gets a new token.
	code, second := provision(t, a, key, `{"display_id":"cb-1"}`)
	if code != http.StatusOK {
		t.Fatalf("provision never-connected = %d", code)
	}
	if code, _ := whoami(t, a, first); code != http.StatusUnauthorized {
		t.Errorf("replaced token = %d, want 401", code)
	}

	// Once it has connected, only with the operator's leave, and once.
	svc := stateService(t, a)
	if err := svc.TouchDisplay(t.Context(), "cb-1", time.Now()); err != nil {
		t.Fatal(err)
	}
	if code, _ := provision(t, a, key, `{"display_id":"cb-1"}`); code != http.StatusConflict {
		t.Errorf("provision connected = %d, want 409", code)
	}
	if code, _ := whoami(t, a, second); code != http.StatusOK {
		t.Errorf("token after refusal = %d, want 200", code)
	}
	edit := url.Values{"id": {"cb-1"}, "name": {"Lobby"}, "enabled": {"true"}, "allow_reprovision": {"true"}}
	resp := a.PostFormValues("/displays/cb-1/edit", edit)
	if body := webapptest.Body(t, resp); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("allow re-provisioning = %d: %s", resp.StatusCode, body)
	}
	if code, _ := provision(t, a, key, `{"display_id":"cb-1"}`); code != http.StatusOK {
		t.Errorf("provision allowed = %d, want 200", code)
	}
	if code, _ := provision(t, a, key, `{"display_id":"cb-1"}`); code != http.StatusConflict {
		t.Errorf("second provision = %d, want 409", code)
	}

	// A disabled display stays disabled.
	createDisplay(t, a, "off")
	resp = a.PostFormValues("/displays/off/edit", url.Values{"id": {"off"}, "name": {"Off"}})
	webapptest.Body(t, resp)
	if code, _ := provision(t, a, key, `{"display_id":"off"}`); code != http.StatusConflict {
		t.Errorf("provision disabled = %d, want 409", code)
	}

	for _, bad := range []string{`{"display_id":"no spaces"}`, `{}`, `nonsense`} {
		if code, _ := provision(t, a, key, bad); code != http.StatusBadRequest {
			t.Errorf("provision %s = %d, want 400", bad, code)
		}
	}

	// Nothing else may provision, and the token may do nothing else.
	req := `{"display_id":"cb-2"}`
	for name, tok := range map[string]string{"anonymous": "", "bogus": "nope"} {
		if code, _ := provision(t, a, tok, req); code != http.StatusUnauthorized {
			t.Errorf("%s provision = %d, want 401", name, code)
		}
	}
	if code, _ := provision(t, a, createDisplay(t, a, "other"), req); code != http.StatusForbidden {
		t.Errorf("display token provision = %d, want 403", code)
	}
	resp = a.PostForm("/api/provision", "")
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("admin session provision = %d, want 403", resp.StatusCode)
	}
	for _, path := range []string{"/", "/displays/", "/api/whoami"} {
		if rec := bearer(a, http.MethodGet, path, key); rec.Code != http.StatusForbidden {
			t.Errorf("provisioning token GET %s = %d, want 403", path, rec.Code)
		}
	}

	// Replacing and revoking end the old token.
	newKey := provisioningToken(t, a)
	if code, _ := provision(t, a, key, req); code != http.StatusUnauthorized {
		t.Errorf("replaced provisioning token = %d, want 401", code)
	}
	resp = a.PostForm("/displays/provision-token/revoke", "")
	webapptest.Body(t, resp)
	if code, _ := provision(t, a, newKey, req); code != http.StatusUnauthorized {
		t.Errorf("revoked provisioning token = %d, want 401", code)
	}
}
