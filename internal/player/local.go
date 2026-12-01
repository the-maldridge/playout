// Package player is the display side of playout: a full-screen glaze
// WebView showing the embedded shell page, a loopback HTTP server the page
// loads from and reports to, and (from Phase 8) the controller connection.
//
// It must build with CGO_ENABLED=0 and never import the controller's
// packages; shared types come from internal/proto.
package player

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/the-maldridge/playout/internal/player/shell"
)

// Event is a message from the shell page: POST /t/<token>/event.
type Event struct {
	Type    string `json:"type"` // "ready", "slide", "shown", "fade", "failed", "error", "selftest"
	AtMS    int64  `json:"at_ms"`
	ID      string `json:"id,omitempty"`      // ready: the prepare it answers
	Idx     int    `json:"idx,omitempty"`     // slide: the playlist index now showing
	Version int64  `json:"version,omitempty"` // slide, shown
	Mode    string `json:"mode,omitempty"`    // shown
	Layer   string `json:"layer,omitempty"`   // shown, failed
	Message string `json:"message,omitempty"` // error, failed, fade

	// selftest
	Pass   bool     `json:"pass,omitempty"`
	Total  int      `json:"total,omitempty"`
	Failed []string `json:"failed,omitempty"`
}

// Hello is the shell's POST /t/<token>/hello, sent once the page has loaded.
type Hello struct {
	UserAgent string `json:"user_agent"`
}

// shellCSP keeps the shell to its own files: scripts and styles from the
// loopback server only, media from the loopback cache, and pages in frames
// from anywhere on the web (http and https only).
const shellCSP = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; " +
	"media-src 'self'; connect-src 'self'; frame-src http: https:; base-uri 'none'; form-action 'none'"

// mediaName is a cached asset's file name: its sha256 and extension.
var mediaName = regexp.MustCompile(`^[0-9a-f]{64}\.(jpg|png|webp|mp4)$`)

// mediaTypes are fixed rather than taken from the system's MIME tables,
// which vary between machines.
var mediaTypes = map[string]string{
	".jpg": "image/jpeg", ".png": "image/png", ".webp": "image/webp", ".mp4": "video/mp4",
}

// maxEventBytes bounds a hello or event body.
const maxEventBytes = 64 << 10

// Local is the loopback server the shell page is loaded from. Every route
// is under /t/<token>/, with a token chosen per run, so another local
// process or a page on the web cannot drive or read the player without it.
//
//	GET  shell/         the shell page and its files
//	GET  media/<file>   a cached asset, with Range support
//	POST hello          the shell has loaded
//	POST event          a shell event
type Local struct {
	// OnHello and OnEvent receive the shell's messages. Set them before
	// Serve. They run on the server's goroutines.
	OnHello func(Hello)
	OnEvent func(Event)

	assets string // directory of <sha256>.<ext> files
	token  string
	host   string // "127.0.0.1:<port>", the only Host accepted
	ln     net.Listener
	srv    *http.Server
	log    *slog.Logger
	shell  http.Handler
}

// NewLocal listens on a random loopback port. assetDir holds the cached
// assets the shell may show.
func NewLocal(assetDir string, log *slog.Logger) (*Local, error) {
	if log == nil {
		log = slog.Default()
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	l := &Local{
		assets: assetDir,
		token:  hex.EncodeToString(b),
		host:   ln.Addr().String(),
		ln:     ln,
		log:    log,
		shell:  http.FileServerFS(shell.FS),
	}
	l.srv = &http.Server{
		Handler:           l,
		ReadHeaderTimeout: 5 * time.Second,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelDebug),
	}
	return l, nil
}

// Serve serves until Close.
func (l *Local) Serve() error {
	err := l.srv.Serve(l.ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Close stops the server.
func (l *Local) Close() error { return l.srv.Close() }

// Base is the root of the player's routes: http://127.0.0.1:<port>/t/<token>/.
func (l *Local) Base() string { return "http://" + l.host + "/t/" + l.token + "/" }

// ShellURL is the shell page.
func (l *Local) ShellURL() string { return l.Base() + "shell/" }

// SelftestURL is the position.js self-test page.
func (l *Local) SelftestURL() string { return l.Base() + "shell/selftest.html" }

func (l *Local) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// A page on the web that resolves its own name to 127.0.0.1 (DNS
	// rebinding) sends its own name as the Host.
	if r.Host != l.host {
		http.Error(w, "wrong host", http.StatusMisdirectedRequest)
		return
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/t/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	tok, rest, _ := strings.Cut(rest, "/")
	if subtle.ConstantTimeCompare([]byte(tok), []byte(l.token)) != 1 {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	switch {
	case rest == "hello" || rest == "event":
		l.message(w, r, rest)
	case strings.HasPrefix(rest, "shell/"):
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.Set("Content-Security-Policy", shellCSP)
		h.Set("Cache-Control", "no-store")
		name := strings.TrimPrefix(rest, "shell/")
		if name == "" {
			name = "index.html"
		}
		if strings.Contains(name, "/") {
			http.NotFound(w, r)
			return
		}
		// FileServerFS redirects a request for index.html to the
		// directory, so serve that one directly.
		if name == "index.html" {
			l.serveShellFile(w, r, "index.html")
			return
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/" + name
		l.shell.ServeHTTP(w, r2)
	case strings.HasPrefix(rest, "media/"):
		l.media(w, r, strings.TrimPrefix(rest, "media/"))
	default:
		http.NotFound(w, r)
	}
}

func (l *Local) serveShellFile(w http.ResponseWriter, r *http.Request, name string) {
	data, err := fs.ReadFile(shell.FS, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(data)
}

func (l *Local) media(w http.ResponseWriter, r *http.Request, name string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !mediaName.MatchString(name) {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(filepath.Join(l.assets, name))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", mediaTypes[filepath.Ext(name)])
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, name, st.ModTime(), f)
}

func (l *Local) message(w http.ResponseWriter, r *http.Request, kind string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// A cross-origin page cannot send application/json without a
	// preflight, which this server never answers.
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		http.Error(w, "want application/json", http.StatusUnsupportedMediaType)
		return
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxEventBytes))
	switch kind {
	case "hello":
		var h Hello
		if err := dec.Decode(&h); err != nil {
			http.Error(w, "bad hello", http.StatusBadRequest)
			return
		}
		if l.OnHello != nil {
			l.OnHello(h)
		}
	case "event":
		var e Event
		if err := dec.Decode(&e); err != nil || e.Type == "" {
			http.Error(w, "bad event", http.StatusBadRequest)
			return
		}
		if l.OnEvent != nil {
			l.OnEvent(e)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
