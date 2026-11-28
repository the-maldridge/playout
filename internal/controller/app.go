package controller

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/the-maldridge/playout/internal/controller/hub"
	"github.com/the-maldridge/playout/internal/controller/models"
	"github.com/the-maldridge/playout/internal/controller/modules/control"
	"github.com/the-maldridge/playout/internal/controller/modules/displays"
	mediamod "github.com/the-maldridge/playout/internal/controller/modules/media"
	"github.com/the-maldridge/playout/internal/controller/modules/pages"
	"github.com/the-maldridge/playout/internal/controller/modules/playlists"
	"github.com/the-maldridge/playout/internal/controller/modules/state"
	"github.com/the-maldridge/playout/internal/controller/modules/ws"
	"github.com/the-maldridge/playout/internal/controller/service"
	"github.com/the-maldridge/webapp"
	"github.com/the-maldridge/webapp/auth"
	"github.com/the-maldridge/webapp/db"

	// The Bulma theme registers itself as "bulma" in init; WithTheme
	// below selects it.
	_ "github.com/the-maldridge/webapp-bulma"
)

// TemplateNamespace is the namespace the controller's own templates are
// mounted under, so pages render as "@playout/home.p2".
const TemplateNamespace = "playout"

// ThemeName is the theme every admin page renders with.
const ThemeName = "bulma"

//go:embed templates
var templateFS embed.FS

// Templates returns the controller's templates rooted at the templates
// directory.
func Templates() fs.FS {
	sub, err := fs.Sub(templateFS, "templates")
	if err != nil {
		// Unreachable: the embed directive names the directory literally.
		panic("controller: embedded templates missing: " + err.Error())
	}
	return sub
}

// WebOptions are the construction options shared by the real controller and
// its tests. The database is deliberately not among them: production picks a
// file under DataDir, tests get webapptest's temporary database.
func WebOptions(cfg Config) []webapp.Option {
	return []webapp.Option{
		webapp.WithEnvPrefix(EnvPrefix),
		webapp.WithSiteTitle(SiteTitle),
		webapp.WithTheme(ThemeName),
		webapp.WithTemplates(TemplateNamespace, Templates()),
		webapp.WithComponent(models.All()...),
		webapp.WithDBOptions(db.WithMigrations(models.Migrations()...)),
		// The framework's body limit is global. It is raised to the upload
		// limit here, and limitBodies (installed by Routes) puts every route
		// except the upload back at the framework default.
		webapp.WithMaxBodyBytes(uploadBodyLimit(cfg.UploadLimit())),
		webapp.WithModule(
			siteModuleInfo(),
			state.Module(),
			ws.Module(),
			displays.Module(),
			mediamod.Module(mediamod.Options{
				Dir: cfg.MediaDir(), WorkDir: filepath.Join(cfg.WorkDir(), "ingest"),
				FFmpeg: cfg.FFmpeg, FFprobe: cfg.FFprobe, MaxUploadBytes: cfg.UploadLimit(),
			}),
			playlists.Module(),
			pages.Module(),
			control.Module(control.Options{}),
		),
	}
}

// New builds the production controller: the application, its database
// under DataDir, authentication, the bootstrap account, and routes.
func New(cfg Config, extra ...webapp.Option) (*webapp.App, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return nil, fmt.Errorf("data directory: %w", err)
	}

	opts := WebOptions(cfg)
	if !dbConfigured() {
		opts = append(opts, webapp.WithDBOptions(db.WithPath(cfg.DBPath())))
	}
	opts = append(opts, extra...)

	a, err := webapp.New(opts...)
	if err != nil {
		return nil, err
	}

	svc, err := auth.New(a.DB, auth.WithLogger(slog.Default()))
	if err != nil {
		a.Close()
		return nil, fmt.Errorf("authentication: %w", err)
	}
	if err := a.RegisterComponent(svc); err != nil {
		a.Close()
		return nil, fmt.Errorf("authentication schema: %w", err)
	}
	if err := a.InstallAuth(svc); err != nil {
		a.Close()
		return nil, fmt.Errorf("authentication: %w", err)
	}
	if err := bootstrap(context.Background(), svc, cfg); err != nil {
		a.Close()
		return nil, err
	}

	Routes(a)
	return a, nil
}

// AdminGroups are the memberships the bootstrap account receives.
//
// CORE:ADMIN is the framework's superuser grant. Per-user permissions are out
// of scope for v1, so the one operator role is the superuser.
var AdminGroups = []string{auth.CoreAdmin().String()}

// bootstrap makes sure the configured first administrator exists. It is
// idempotent and never overwrites a password changed after the first boot.
func bootstrap(ctx context.Context, svc *auth.Service, cfg Config) error {
	if cfg.BootstrapIdentity == "" {
		return nil
	}
	if _, err := svc.Account(ctx, cfg.BootstrapIdentity); err != nil {
		if _, err := svc.CreateAccount(ctx, cfg.BootstrapIdentity, cfg.BootstrapPassword); err != nil {
			return fmt.Errorf("bootstrap account %s: %w", cfg.BootstrapIdentity, err)
		}
		slog.Info("bootstrap account created", "identity", cfg.BootstrapIdentity)
	}
	for _, g := range AdminGroups {
		if err := svc.Grant(ctx, cfg.BootstrapIdentity, g); err != nil {
			return fmt.Errorf("grant %s to %s: %w", g, cfg.BootstrapIdentity, err)
		}
	}
	return nil
}

// Routes registers the application-level routes, the home page, sign in
// and out, and the site icon, and installs the per-route body limits.
// Feature routes belong to modules.
//
// Call it once, after authentication is installed.
func Routes(a *webapp.App) {
	if v, ok := a.Module(mediamod.Name); ok {
		a.Handler = limitBodies(a.Handler, mediamod.UploadPath, uploadBodyLimit(v.(*mediamod.Library).MaxUploadBytes()))
	} else {
		a.Handler = limitBodies(a.Handler, "", 0)
	}
	shareFavicon(a)
	a.Route("/", func(r webapp.Router) {
		r.Get("/", r.Public(home(a)))
		r.Get("/favicon.ico", r.Public(faviconHandler()))
		r.Get("/login", r.Public(loginPage(a)))
		r.Post("/login", r.Public(signIn(a)))
		r.Post("/logout", r.RequireLogin(logout(a)))
	})
}

// home is the dashboard. An anonymous visitor is sent to sign in, since this
// is the address an operator types; anyone else must be an administrator.
func home(a *webapp.App) http.HandlerFunc {
	page := a.Guarded(auth.CoreAdmin(), a.WrapErr(func(w http.ResponseWriter, r *http.Request) error {
		rows, online, err := dashboard(r.Context(), a)
		if err != nil {
			return err
		}
		a.View(w, r, "@playout/home.p2", webapp.Context{"rows": rows, "online": online})
		return nil
	}))
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := auth.UserFrom(r); !ok {
			a.SeeOther(w, r, "/login")
			return
		}
		page(w, r)
	}
}

func loginPage(a *webapp.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a.View(w, r, "@core/login.p2", webapp.Context{
			"action": "/login",
			"next":   r.URL.Query().Get(auth.NextField),
		})
	}
}

func signIn(a *webapp.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		svc := a.AuthService()
		if svc == nil {
			a.Fail(w, r, http.StatusInternalServerError, errors.New("authentication is not installed"))
			return
		}
		svc.LoginHandler(auth.LoginOptions{
			Fallback: "/",
			OnFailure: func(w http.ResponseWriter, r *http.Request, next string, err error) {
				a.View(w, r, "@core/login.p2", webapp.Context{
					"action":     "/login",
					"next":       next,
					"username":   r.FormValue(auth.UsernameField),
					"loginError": "That username and password did not match.",
				})
			},
		})(w, r)
	}
}

func logout(a *webapp.App) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		svc := a.AuthService()
		if svc == nil {
			a.Fail(w, r, http.StatusInternalServerError, errors.New("authentication is not installed"))
			return
		}
		svc.LogoutHandler("/login")(w, r)
	}
}

// statusRow is one display on the dashboard.
type statusRow struct {
	ID, Name      string
	Enabled       bool
	Online        bool
	Mode          string
	Version       int64
	LastSeen      string // formatted; empty for never
	PlayerVersion string
}

// TimeLayout is how admin pages show timestamps. Times are formatted in Go
// because pongo2's date filter rejects *time.Time.
const TimeLayout = "2006-01-02 15:04:05"

func formatTime(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.Local().Format(TimeLayout)
}

// dashboard joins the display table with the hub's live status.
func dashboard(ctx context.Context, a *webapp.App) ([]statusRow, int, error) {
	sv, ok := a.Module(state.Name)
	if !ok {
		return nil, 0, errors.New("state module not loaded")
	}
	svc := sv.(*service.Service)
	ds, err := svc.ListDisplays(ctx)
	if err != nil {
		return nil, 0, err
	}
	live := map[string]hub.DisplayStatus{}
	if lv, ok := a.Module(ws.Name); ok {
		for _, s := range lv.(*ws.Live).Online() {
			live[s.ID] = s
		}
	}
	rows := make([]statusRow, 0, len(ds))
	online := 0
	for _, d := range ds {
		row := statusRow{ID: d.ID, Name: d.Name, Enabled: d.Enabled, LastSeen: formatTime(d.LastSeen)}
		if s, ok := live[d.ID]; ok {
			online++
			row.Online = true
			row.Version = s.AppliedVersion
			row.PlayerVersion = s.PlayerVersion
			row.LastSeen = formatTime(&s.LastSeen)
			if s.Status != nil {
				row.Mode = s.Status.Mode
			}
		}
		rows = append(rows, row)
	}
	return rows, online, nil
}

// uploadBodyLimit is the request limit for an upload of maxFile bytes: the
// file plus room for the multipart framing and the CSRF field.
func uploadBodyLimit(maxFile int64) int64 { return maxFile + 1<<20 }

// limitBodies bounds request bodies per route. The framework's own limit is
// global and has been raised to the upload limit, so without this every
// form would accept an upload-sized body. That matters before
// authentication: the CSRF check parses the body of any POST that carries a
// CSRF cookie, and a URL-encoded body is read into memory whole.
//
// Only POSTs to uploadPath get uploadLimit; every other state-changing
// request gets the framework's default.
func limitBodies(next http.Handler, uploadPath string, uploadLimit int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch:
			limit := webapp.DefaultMaxBodyBytes
			if uploadPath != "" && r.Method == http.MethodPost && r.URL.Path == uploadPath {
				limit = uploadLimit
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}

// Run serves a until SIGINT or SIGTERM, then shuts down in order:
//
//  1. stop accepting requests and let those in flight finish;
//  2. close the display sockets and stop the ingest worker, both of which
//     write to the database (last seen, asset status);
//  3. close the database.
//
// webapp's own Run closes the database right after step 1, but hijacked
// WebSockets are not part of the HTTP server's shutdown, so their last
// writes would fail (NOTES, finding 12).
func Run(a *webapp.App) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() { errCh <- a.Serve(a.Config.Addr) }()

	var serveErr error
	select {
	case serveErr = <-errCh:
		// A listen failure, or the server died: nothing to wait for.
	case <-ctx.Done():
		slog.Info("controller: shutting down", "timeout", a.Config.Timeouts.ShutdownTimeout)
		sctx, cancel := context.WithTimeout(context.Background(), a.Config.Timeouts.ShutdownTimeout)
		defer cancel()
		if err := a.Shutdown(sctx); err != nil {
			if !errors.Is(err, context.DeadlineExceeded) {
				serveErr = err
			}
			slog.Error("controller: shutdown did not finish cleanly", "error", err)
		}
	}
	stopBackground(a)
	if err := a.Close(); err != nil && serveErr == nil {
		return err
	}
	return serveErr
}

// stopBackground closes the display sockets and stops the ingest worker.
// Each waits for its goroutines, so nothing writes to the database after.
func stopBackground(a *webapp.App) {
	if v, ok := a.Module(ws.Name); ok {
		v.(*ws.Live).Close()
	}
	if v, ok := a.Module(mediamod.Name); ok {
		v.(*mediamod.Library).Close()
	}
}
