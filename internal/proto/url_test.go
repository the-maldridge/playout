package proto

import "testing"

func TestControllerURLs(t *testing.T) {
	for _, tc := range []struct{ in, ws, http string }{
		{"http://ctl:8080", "ws://ctl:8080/ws/display", "http://ctl:8080"},
		{"https://ctl.example/", "wss://ctl.example/ws/display", "https://ctl.example"},
		{"wss://ctl.example/playout/", "wss://ctl.example/playout/ws/display", "https://ctl.example/playout"},
		{"ws://10.0.0.5:80?x=1", "ws://10.0.0.5:80/ws/display?x=1", "http://10.0.0.5:80"},
	} {
		if got, err := SocketURL(tc.in); err != nil || got != tc.ws {
			t.Errorf("SocketURL(%q) = %q, %v; want %q", tc.in, got, err, tc.ws)
		}
		if got, err := HTTPBase(tc.in); err != nil || got != tc.http {
			t.Errorf("HTTPBase(%q) = %q, %v; want %q", tc.in, got, err, tc.http)
		}
	}
	for _, bad := range []string{"ftp://ctl", "ctl:8080", "http://", "://x"} {
		if _, err := SocketURL(bad); err == nil {
			t.Errorf("SocketURL(%q) accepted", bad)
		}
		if _, err := HTTPBase(bad); err == nil {
			t.Errorf("HTTPBase(%q) accepted", bad)
		}
	}
}
