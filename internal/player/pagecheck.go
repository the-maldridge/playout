package player

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/the-maldridge/playout/internal/proto"
)

// pageUserAgent is sent by the page check. Some sites answer clients that
// do not look like a browser differently, so it reads like the WebView.
const pageUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/605.1.15 (KHTML, like Gecko) playout-player"

// errFramingRefused is a page that will not show in a frame.
var errFramingRefused = errors.New("the page refuses to be shown in a frame; use full navigation")

// CheckPage reports whether a page can be shown, from the display's own
// network, before the shell is asked to. The shell cannot tell: a frame's
// load event fires for an error page and for a page that refused framing
// alike, and a cross-origin frame cannot be inspected.
//
// It fails for a network error, a final HTTP status of 400 or more, and,
// for a framed page (not Navigate), an X-Frame-Options header or a CSP
// frame-ancestors directive that does not admit the player's loopback
// origin. A page behind a login is fine: it redirects to a login page that
// loads.
func CheckPage(ctx context.Context, hc *http.Client, p proto.Page) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.URL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", pageUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,*/*;q=0.8")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 400 {
		return fmt.Errorf("the page answered HTTP %d", resp.StatusCode)
	}
	if p.Navigate {
		return nil
	}
	if xfo := strings.TrimSpace(resp.Header.Get("X-Frame-Options")); xfo != "" {
		return fmt.Errorf("%w (X-Frame-Options: %s)", errFramingRefused, xfo)
	}
	for _, csp := range resp.Header.Values("Content-Security-Policy") {
		if src, ok := frameAncestors(csp); ok && !admitsLoopback(src) {
			return fmt.Errorf("%w (frame-ancestors %s)", errFramingRefused, strings.Join(src, " "))
		}
	}
	return nil
}

// frameAncestors returns the sources of a policy's frame-ancestors
// directive, and whether it has one.
func frameAncestors(policy string) ([]string, bool) {
	for _, d := range strings.Split(policy, ";") {
		f := strings.Fields(d)
		if len(f) > 0 && strings.EqualFold(f[0], "frame-ancestors") {
			return f[1:], true
		}
	}
	return nil, false
}

// admitsLoopback reports whether frame-ancestors sources admit the shell's
// origin, http://127.0.0.1:<port>.
func admitsLoopback(sources []string) bool {
	for _, s := range sources {
		s = strings.ToLower(strings.Trim(s, "'"))
		switch {
		case s == "*", s == "http:":
			return true
		case strings.HasPrefix(s, "http://127.0.0.1"), strings.HasPrefix(s, "127.0.0.1"):
			return true
		}
	}
	return false
}

// newPageClient is the page check's HTTP client: no cookies, the usual
// redirect limit, and a timeout per check set by the caller's context.
func newPageClient() *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ResponseHeaderTimeout: 10 * time.Second,
		IdleConnTimeout:       30 * time.Second,
	}}
}
