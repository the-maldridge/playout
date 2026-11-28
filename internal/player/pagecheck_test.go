package player

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/the-maldridge/playout/internal/proto"
)

func TestCheckPage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != pageUserAgent {
			http.Error(w, "bots go away", http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/deny":
			w.Header().Set("X-Frame-Options", "DENY")
		case "/sameorigin":
			w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		case "/csp-none":
			w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'")
		case "/csp-self":
			w.Header().Set("Content-Security-Policy", "frame-ancestors 'self' https://intranet.example")
		case "/csp-any":
			w.Header().Set("Content-Security-Policy", "frame-ancestors *")
		case "/csp-loopback":
			w.Header().Set("Content-Security-Policy", "script-src 'self'; frame-ancestors http://127.0.0.1:*")
		case "/csp-other":
			w.Header().Set("Content-Security-Policy", "default-src 'self'")
		case "/login":
			http.Redirect(w, r, "/ok", http.StatusFound)
			return
		case "/missing":
			http.NotFound(w, r)
			return
		case "/broken":
			http.Error(w, "oops", http.StatusBadGateway)
			return
		case "/slow":
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}
		w.Write([]byte("<html>hello</html>"))
	}))
	defer srv.Close()
	hc := newPageClient()
	for _, tc := range []struct {
		path     string
		navigate bool
		want     string // "" for success, else a substring of the error
	}{
		{"/ok", false, ""},
		{"/login", false, ""},
		{"/deny", false, "refuses to be shown in a frame"},
		{"/sameorigin", false, "X-Frame-Options: SAMEORIGIN"},
		{"/csp-none", false, "frame-ancestors 'none'"},
		{"/csp-self", false, "frame-ancestors"},
		{"/csp-any", false, ""},
		{"/csp-loopback", false, ""},
		{"/csp-other", false, ""},
		{"/deny", true, ""},
		{"/csp-none", true, ""},
		{"/missing", false, "HTTP 404"},
		{"/broken", true, "HTTP 502"},
	} {
		err := CheckPage(t.Context(), hc, proto.Page{URL: srv.URL + tc.path, Navigate: tc.navigate})
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s (navigate %v): %v", tc.path, tc.navigate, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s (navigate %v): %v, want %q", tc.path, tc.navigate, err, tc.want)
		}
	}
	if err := CheckPage(t.Context(), hc, proto.Page{URL: srv.URL + "/deny"}); !errors.Is(err, errFramingRefused) {
		t.Errorf("deny: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := CheckPage(ctx, hc, proto.Page{URL: srv.URL + "/slow"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("slow: %v", err)
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	if err := CheckPage(t.Context(), hc, proto.Page{URL: closed.URL}); err == nil {
		t.Error("a closed server passed")
	}
}
