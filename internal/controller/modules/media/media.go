// Package media is the module for the media library: uploads (stored with
// webapp/blob), the ingest worker (internal/controller/media), the status
// list, deletion, and serving finished assets to players and admin pages.
package media

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/the-maldridge/webapp"
	"github.com/the-maldridge/webapp/auth"
	"github.com/the-maldridge/webapp/blob"

	ingest "github.com/the-maldridge/playout/internal/controller/media"
	"github.com/the-maldridge/playout/internal/controller/models"
	"github.com/the-maldridge/playout/internal/controller/modules/displays"
	"github.com/the-maldridge/playout/internal/controller/modules/state"
	"github.com/the-maldridge/playout/internal/controller/perms"
	"github.com/the-maldridge/playout/internal/controller/service"
	"github.com/the-maldridge/playout/internal/proto"
)

// Name is the module name.
const Name = "media"

// liveModule owns the display connections (modules/ws). It is named, not
// imported, following the rule in AGENTS.md.
const liveModule = "ws"

// live is what this module needs from the connected displays: a resized
// image changes what every display showing it plays.
type live interface {
	PushScope(ctx context.Context, key string) ([]string, error)
}

// UploadPath is the upload form's target. The controller raises the
// request-body limit for this path only.
const UploadPath = "/media/upload"

// DefaultMaxUploadBytes bounds one upload request.
const DefaultMaxUploadBytes int64 = 1 << 30

// MaxFilesPerUpload bounds the files in one upload request.
const MaxFilesPerUpload = 10

//go:embed templates
var templateFS embed.FS

// Options configures the module.
type Options struct {
	Dir            string // blob store root
	WorkDir        string // transcoding scratch space, on a real disk
	FFmpeg         string
	FFprobe        string
	MaxUploadBytes int64 // per request; 0 means DefaultMaxUploadBytes
}

// Module describes the media module.
func Module(opts Options) webapp.ModuleInfo {
	return webapp.ModuleInfo{
		Name:         Name,
		Dependencies: []string{state.Name, liveModule},
		Permissions:  []auth.Perm{perms.Media},
		Factory: func(s *webapp.Scope) (any, error) {
			svc, err := state.From(s)
			if err != nil {
				return nil, err
			}
			v, err := s.MustDependency(liveModule)
			if err != nil {
				return nil, err
			}
			l, ok := v.(live)
			if !ok {
				return nil, fmt.Errorf("%s: module %q is %T, which cannot push", Name, liveModule, v)
			}
			return New(s.App(), svc, opts, l)
		},
	}
}

// Library is the module value.
type Library struct {
	app   *webapp.App
	svc   *service.Service
	store *blob.FS
	up    *blob.Service
	serve http.Handler
	work  *ingest.Worker
	proc  *ingest.Processor
	log   *slog.Logger
	max   int64 // upload request limit

	stop      context.CancelFunc
	stopped   sync.WaitGroup
	closeOnce sync.Once
}

var (
	_ webapp.RouteContributor = (*Library)(nil)
	_ webapp.Templater        = (*Library)(nil)
	_ webapp.Navigator        = (*Library)(nil)
)

// New opens the store, starts the ingest worker, and re-queues uploads that
// were still processing when the controller last stopped, then images not
// measured yet (uploaded before images were resized). Displays are pushed
// through lv when a stored image is replaced; lv may be nil.
func New(app *webapp.App, svc *service.Service, opts Options, lv live) (*Library, error) {
	if opts.Dir == "" || opts.WorkDir == "" {
		return nil, errors.New("media: Dir and WorkDir are required")
	}
	if opts.MaxUploadBytes <= 0 {
		opts.MaxUploadBytes = DefaultMaxUploadBytes
	}
	store, err := blob.NewFS(opts.Dir)
	if err != nil {
		return nil, fmt.Errorf("media: store: %w", err)
	}
	l := &Library{app: app, svc: svc, store: store, log: slog.Default(), max: opts.MaxUploadBytes}

	l.up, err = blob.NewService(store,
		blob.WithKeyPrefix(ingest.UploadKeyPrefix),
		blob.WithMaxFileBytes(opts.MaxUploadBytes),
		blob.WithMaxFiles(MaxFilesPerUpload),
		blob.WithDone(l.uploaded),
	)
	if err != nil {
		store.Close()
		return nil, err
	}
	srv, err := blob.NewService(store,
		blob.WithInlineTypes("image/jpeg", "image/png", "image/webp", "video/mp4"),
		blob.WithServeKey(func(r *http.Request) string {
			return ingest.AssetKeyPrefix + webapp.URLParam(r, "file")
		}),
	)
	if err != nil {
		store.Close()
		return nil, err
	}
	l.serve = srv.ServeHandler()

	proc, err := ingest.NewProcessor(ingest.Config{
		FFmpeg: opts.FFmpeg, FFprobe: opts.FFprobe, WorkDir: opts.WorkDir, Logger: l.log,
	}, blobAdapter{store}, sink{svc: svc, live: lv, log: l.log})
	if err != nil {
		store.Close()
		return nil, err
	}
	l.work = ingest.NewWorker(proc)

	pending, err := svc.ListAssetsByStatus(context.Background(), models.AssetProcessing)
	if err != nil {
		store.Close()
		return nil, err
	}
	for i := len(pending) - 1; i >= 0; i-- { // oldest first
		l.work.Enqueue(ingest.Job{AssetID: pending[i].ID, UploadKey: pending[i].UploadKey})
	}
	if len(pending) > 0 {
		l.log.Info("re-queued uploads left processing", "count", len(pending))
	}
	l.proc = proc
	if _, err := l.QueueUnmeasured(context.Background()); err != nil {
		store.Close()
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	l.stop = cancel
	l.stopped.Add(1)
	go func() { defer l.stopped.Done(); l.work.Run(ctx) }()
	return l, nil
}

// Close stops the worker (an interrupted job stays processing and is
// re-queued on the next start) and closes the store. Only the first call
// does anything.
func (l *Library) Close() {
	l.closeOnce.Do(func() {
		l.stop()
		l.stopped.Wait()
		l.store.Close()
	})
}

var _ webapp.Stopper = (*Library)(nil)

// Stop is Close for webapp.Stopper: the application stops the worker when
// it closes, before the database the worker writes asset status to.
func (l *Library) Stop(ctx context.Context) error { return stopWithin(ctx, l.Close) }

// stopWithin runs stop, giving up waiting when ctx ends.
func stopWithin(ctx context.Context, stop func()) error {
	done := make(chan struct{})
	go func() { stop(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// QueueUnmeasured queues every ready image with no recorded size (stored
// before images were resized) to be measured, and resized if it is too
// large; New calls it. Without ffmpeg it does nothing: images then stay as
// uploaded. It returns how many it queued.
func (l *Library) QueueUnmeasured(ctx context.Context) (int, error) {
	if !l.proc.CanFit() {
		return 0, nil
	}
	ready, err := l.svc.ListAssetsByStatus(ctx, models.AssetReady)
	if err != nil {
		return 0, err
	}
	n := 0
	for i := len(ready) - 1; i >= 0; i-- { // oldest first
		a := ready[i]
		if a.Kind == proto.KindImage && a.Width == 0 && a.Ready() {
			l.work.Enqueue(ingest.Job{AssetID: a.ID, Refit: &ingest.Stored{SHA256: *a.SHA256, Ext: a.Ext}})
			n++
		}
	}
	if n > 0 {
		l.log.Info("measuring images stored before resizing; large ones are resized", "count", n)
	}
	return n, nil
}

// Wait blocks until every queued upload has been processed. For tests.
func (l *Library) Wait() { l.work.Wait() }

// Templates mounts the module's templates as @media/.
func (l *Library) Templates() (string, fs.FS) {
	sub, err := fs.Sub(templateFS, "templates")
	if err != nil {
		panic("media: embedded templates missing: " + err.Error())
	}
	return Name, sub
}

// Nav places Media in the navigation for PLAYOUT:MEDIA.
func (l *Library) Nav() []webapp.NavItem {
	return []webapp.NavItem{{Weight: 70, Label: "Media", Href: "/media/", Perm: perms.Media}}
}

// Routes registers the library pages, the upload, and asset serving.
func (l *Library) Routes(r webapp.Router) {
	admin := func(h webapp.HandlerErr) http.HandlerFunc {
		return l.app.Guarded(perms.Media, l.app.WrapErr(h))
	}
	r.Route("/media", func(r webapp.Router) {
		r.Get("/", admin(l.list))
		r.Post("/upload", l.app.Guarded(perms.Media, l.up.PutHandler().ServeHTTP))
		r.Post("/{id}/delete", admin(l.delete))
		// Players and admin pages both fetch assets: DISPLAYS:PLAY admits
		// display tokens, and any operator grant admits a session (the
		// media, playlist, and control pages all show thumbnails).
		r.Get("/{file}", perms.AnyOf(l.app, l.file, append([]auth.Perm{displays.PermPlay}, perms.Operator...)...))
	})
}

// assetFile matches a finished asset's file name: "<sha256>.<ext>".
var assetFile = regexp.MustCompile(`^([0-9a-f]{64})\.(jpg|png|webp|mp4)$`)

// file serves a ready asset, with Range support from the blob handler. Only
// names of ready assets are served: a file left behind by a deleted asset,
// and anything that is not a finished asset, is 404.
func (l *Library) file(w http.ResponseWriter, r *http.Request) {
	m := assetFile.FindStringSubmatch(webapp.URLParam(r, "file"))
	if m == nil {
		l.app.Fail(w, r, http.StatusNotFound, webapp.ErrNotFound)
		return
	}
	a, err := l.svc.GetAssetBySHA(r.Context(), m[1])
	if err != nil || !a.Ready() || a.Ext != m[2] {
		l.app.Fail(w, r, http.StatusNotFound, webapp.ErrNotFound)
		return
	}
	// The name is the content hash, so the bytes behind it never change.
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	l.serve.ServeHTTP(w, r)
}

// uploaded runs after every file of an upload is stored: it records each
// as a processing asset and queues it.
func (l *Library) uploaded(w http.ResponseWriter, r *http.Request, results []*blob.Result) {
	n := 0
	for _, res := range results {
		a, err := l.svc.CreateAsset(r.Context(), displayName(res.Filename), res.Key)
		if err != nil {
			l.log.Error("could not record upload", "key", res.Key, "error", err)
			l.store.Delete(r.Context(), res.Key)
			continue
		}
		l.work.Enqueue(ingest.Job{AssetID: a.ID, UploadKey: res.Key})
		n++
	}
	if n == 0 {
		l.app.Fail(w, r, http.StatusInternalServerError, errors.New("media: no upload could be recorded"))
		return
	}
	l.app.SeeOther(w, r, "/media/?uploaded="+strconv.Itoa(n))
}

// displayName makes an asset name from an upload's file name.
func displayName(filename string) string {
	name := strings.TrimSpace(path.Base(strings.ReplaceAll(filename, "\\", "/")))
	if name == "" || name == "." || name == "/" {
		name = "upload"
	}
	if len(name) > 255 {
		name = name[:255]
	}
	return name
}

// assetRow is one asset on the list page.
type assetRow struct {
	models.Asset
	File     string // "<sha>.<ext>" when ready
	Size     string
	Duration string
	Added    string
}

func rows(assets []models.Asset) ([]assetRow, bool) {
	out := make([]assetRow, 0, len(assets))
	processing := false
	for _, a := range assets {
		row := assetRow{Asset: a, Added: a.CreatedAt.Local().Format("2006-01-02 15:04")}
		if a.Ready() {
			row.File = *a.SHA256 + "." + a.Ext
			row.Size = humanBytes(a.Bytes)
		}
		if a.DurMS > 0 {
			row.Duration = FormatDuration(a.DurMS)
		}
		if a.Status == models.AssetProcessing {
			processing = true
		}
		out = append(out, row)
	}
	return out, processing
}

func (l *Library) listContext(ctx context.Context, r *http.Request) (webapp.Context, error) {
	assets, err := l.svc.ListAssets(ctx)
	if err != nil {
		return nil, err
	}
	list, processing := rows(assets)
	c := webapp.Context{
		"assets": list, "processing": processing,
		"maxUpload": humanBytes(l.maxUpload()), "maxImage": humanBytes(ingest.MaxImageBytes),
		"maxFiles": MaxFilesPerUpload,
	}
	// Only a number is read from the URL, never free text.
	if r != nil {
		if n, err := strconv.Atoi(r.URL.Query().Get("uploaded")); err == nil && n > 0 {
			c["uploaded"] = n
		}
	}
	return c, nil
}

func (l *Library) maxUpload() int64 { return l.max }

func (l *Library) list(w http.ResponseWriter, r *http.Request) error {
	c, err := l.listContext(r.Context(), r)
	if err != nil {
		return err
	}
	l.app.View(w, r, "@media/list.p2", c)
	return nil
}

func (l *Library) delete(w http.ResponseWriter, r *http.Request) error {
	id, err := webapp.ParamUint(r, "id")
	if err != nil {
		return err
	}
	a, err := l.svc.DeleteAsset(r.Context(), uint(id))
	if errors.Is(err, service.ErrInUse) {
		c, lerr := l.listContext(r.Context(), nil)
		if lerr != nil {
			return lerr
		}
		return &webapp.Rejected{Template: "@media/list.p2", Values: c, Reasons: []string{err.Error()}}
	}
	if errors.Is(err, service.ErrNotFound) {
		return webapp.ErrNotFound
	}
	if err != nil {
		return err
	}
	if a.Ready() {
		if err := l.store.Delete(r.Context(), ingest.AssetKey(*a.SHA256, a.Ext)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			l.log.Warn("could not remove asset file", "asset", a.ID, "error", err)
		}
	}
	if a.UploadKey != "" {
		l.store.Delete(r.Context(), a.UploadKey)
	}
	l.app.SeeOther(w, r, "/media/")
	return nil
}

// FormatDuration renders milliseconds as m:ss, or h:mm:ss.
func FormatDuration(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	h, m, s := int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	default:
		return fmt.Sprintf("%d KB", (n+1023)/1024)
	}
}

// blobAdapter gives the ingest worker the store.
type blobAdapter struct{ s blob.Store }

func info(i blob.Info) ingest.BlobInfo {
	return ingest.BlobInfo{Key: i.Key, SHA256: i.SHA256, ContentType: i.ContentType, Size: i.Size}
}

func (b blobAdapter) Stat(ctx context.Context, key string) (ingest.BlobInfo, error) {
	i, err := b.s.Stat(ctx, key)
	return info(i), err
}

func (b blobAdapter) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	o, err := b.s.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	return o, nil
}

func (b blobAdapter) Put(ctx context.Context, key string, r io.Reader, ct string) (ingest.BlobInfo, error) {
	i, err := b.s.Put(ctx, key, r, blob.PutOptions{ContentType: ct})
	return info(i), err
}

func (b blobAdapter) Delete(ctx context.Context, key string) error { return b.s.Delete(ctx, key) }

// sink records ingest outcomes through the service.
type sink struct {
	svc  *service.Service
	live live // may be nil
	log  *slog.Logger
}

func (s sink) Duplicate(ctx context.Context, id uint, src string) (bool, error) {
	_, dup, err := s.svc.AdoptDuplicateSource(ctx, id, src)
	return dup, err
}

func (s sink) Finish(ctx context.Context, id uint, r ingest.Result) error {
	_, _, err := s.svc.FinishAsset(ctx, id, service.FinishedAsset{
		SHA256: r.SHA256, SourceSHA256: r.SourceSHA256, Kind: r.Kind, Ext: r.Ext, Bytes: r.Bytes, DurMS: r.DurMS,
		Width: r.Width, Height: r.Height,
	})
	return err
}

// Refit records a stored image's size or new file, and pushes every
// display if the file changed: any of them may be showing it, in a
// playlist, a blank, or as the fallback.
func (s sink) Refit(ctx context.Context, id uint, r ingest.Result) error {
	changed, err := s.svc.RefitAsset(ctx, id, service.FinishedAsset{
		SHA256: r.SHA256, Kind: r.Kind, Ext: r.Ext, Bytes: r.Bytes, Width: r.Width, Height: r.Height,
	})
	if errors.Is(err, service.ErrContentExists) {
		return ingest.ErrContentExists
	}
	if err != nil || !changed || s.live == nil {
		return err
	}
	if _, err := s.live.PushScope(ctx, service.ScopeAll); err != nil {
		s.log.Warn("could not push displays after resizing an image", "asset", id, "error", err)
	}
	return nil
}

func (s sink) Fail(ctx context.Context, id uint, msg string) error {
	return s.svc.FailAsset(ctx, id, msg)
}
