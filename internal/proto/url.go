package proto

import (
	"fmt"
	"net/url"
	"strings"
)

// SocketPath is the controller's display WebSocket endpoint.
const SocketPath = "/ws/display"

// SocketURL turns a controller base URL (http, https, ws, or wss, with an
// optional path prefix) into the display WebSocket URL.
func SocketURL(base string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("controller URL scheme %q is not http, https, ws, or wss", u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("controller URL %q has no host", base)
	}
	u.Path = strings.TrimSuffix(u.Path, "/") + SocketPath
	return u.String(), nil
}

// HTTPBase turns a controller base URL into its http(s) form, without a
// trailing slash: assets are fetched from HTTPBase + "/media/<file>".
func HTTPBase(base string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	case "http", "https":
	default:
		return "", fmt.Errorf("controller URL scheme %q is not http, https, ws, or wss", u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("controller URL %q has no host", base)
	}
	u.Path = strings.TrimSuffix(u.Path, "/")
	u.RawQuery, u.Fragment = "", ""
	return u.String(), nil
}
