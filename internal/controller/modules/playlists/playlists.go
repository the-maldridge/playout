// Package playlists is the module for building playlists: create, rename,
// delete, and edit their items (add from ready assets, remove, reorder, set
// duration and fit). A change to a playlist that is playing is pushed to the
// displays playing it.
package playlists

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/the-maldridge/webapp"
	"github.com/the-maldridge/webapp/auth"

	"github.com/the-maldridge/playout/internal/controller/models"
	"github.com/the-maldridge/playout/internal/controller/modules/state"
	"github.com/the-maldridge/playout/internal/controller/perms"
	"github.com/the-maldridge/playout/internal/controller/service"
	"github.com/the-maldridge/playout/internal/proto"
)

// Name is the module name.
const Name = "playlists"

// liveModule owns the display connections (modules/ws). It is named, not
// imported, following the rule in AGENTS.md.
const liveModule = "ws"

// live is what this module needs from the connected displays.
type live interface {
	PushScope(ctx context.Context, key string) ([]string, error)
}

//go:embed templates
var templateFS embed.FS

// Module describes the playlists module.
func Module() webapp.ModuleInfo {
	return webapp.ModuleInfo{
		Name:         Name,
		Dependencies: []string{state.Name, liveModule},
		Permissions:  []auth.Perm{perms.Playlist},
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
			return &module{app: s.App(), svc: svc, live: l, log: slog.Default()}, nil
		},
	}
}

type module struct {
	app  *webapp.App
	svc  *service.Service
	live live
	log  *slog.Logger
}

var (
	_ webapp.RouteContributor = (*module)(nil)
	_ webapp.Templater        = (*module)(nil)
	_ webapp.Navigator        = (*module)(nil)
)

func (m *module) Templates() (string, fs.FS) {
	sub, err := fs.Sub(templateFS, "templates")
	if err != nil {
		panic("playlists: embedded templates missing: " + err.Error())
	}
	return Name, sub
}

func (m *module) Nav() []webapp.NavItem {
	return []webapp.NavItem{{Weight: 60, Label: "Playlists", Href: "/playlists/", Perm: perms.Playlist}}
}

func (m *module) Routes(r webapp.Router) {
	admin := func(h webapp.HandlerErr) http.HandlerFunc {
		return m.app.Guarded(perms.Playlist, m.app.WrapErr(h))
	}
	r.Route("/playlists", func(r webapp.Router) {
		r.Get("/", admin(m.list))
		r.Post("/new", admin(m.create))
		r.Get("/{id}", admin(m.edit))
		r.Post("/{id}/rename", admin(m.rename))
		r.Post("/{id}/delete", admin(m.destroy))
		r.Post("/{id}/items", admin(m.addItem))
		r.Post("/{id}/items/{item}/edit", admin(m.updateItem))
		r.Post("/{id}/items/{item}/move", admin(m.moveItem))
		r.Post("/{id}/items/{item}/remove", admin(m.removeItem))
	})
}

func notFound(err error) error {
	if errors.Is(err, service.ErrNotFound) {
		return webapp.ErrNotFound
	}
	return err
}

// --- list ---

func (m *module) listContext(ctx context.Context, newName string) (webapp.Context, error) {
	ps, err := m.svc.ListPlaylists(ctx)
	if err != nil {
		return nil, err
	}
	return webapp.Context{"playlists": ps, "newName": newName}, nil
}

func (m *module) list(w http.ResponseWriter, r *http.Request) error {
	c, err := m.listContext(r.Context(), "")
	if err != nil {
		return err
	}
	m.app.View(w, r, "@playlists/list.p2", c)
	return nil
}

func (m *module) create(w http.ResponseWriter, r *http.Request) error {
	name, err := webapp.FormString(r, "name")
	if err != nil {
		return err
	}
	p, err := m.svc.CreatePlaylist(r.Context(), name)
	if errors.Is(err, service.ErrInvalid) || errors.Is(err, service.ErrExists) {
		c, lerr := m.listContext(r.Context(), name)
		if lerr != nil {
			return lerr
		}
		return &webapp.Rejected{Template: "@playlists/list.p2", Values: c, Reasons: []string{err.Error()}}
	}
	if err != nil {
		return err
	}
	m.app.SeeOther(w, r, editURL(p.ID))
	return nil
}

func editURL(id uint) string { return "/playlists/" + strconv.FormatUint(uint64(id), 10) }

// --- edit page ---

// itemRow is one item on the edit page.
type itemRow struct {
	ID       uint
	Name     string
	Kind     string
	File     string // "<sha>.<ext>" when the asset is ready
	Seconds  string // on-screen time, for the input
	Fit      string
	Length   string // the video's own length, if a video
	First    bool
	Last     bool
	NotReady bool
}

// assetChoice is one entry of the add-item dropdown.
type assetChoice struct {
	ID    uint
	Label string
}

func (m *module) editContext(ctx context.Context, id uint, newName string) (webapp.Context, error) {
	p, err := m.svc.GetPlaylist(ctx, id)
	if err != nil {
		return nil, notFound(err)
	}
	var total int64
	items := make([]itemRow, 0, len(p.Items))
	for i, it := range p.Items {
		row := itemRow{
			ID: it.ID, Name: it.Asset.Name, Kind: it.Asset.Kind, Fit: it.Fit,
			Seconds: Seconds(it.DurMS), First: i == 0, Last: i == len(p.Items)-1,
			NotReady: !it.Asset.Ready(),
		}
		if it.Asset.Ready() {
			row.File = *it.Asset.SHA256 + "." + it.Asset.Ext
		}
		if it.Asset.Kind == proto.KindVideo && it.Asset.DurMS > 0 {
			row.Length = Seconds(it.Asset.DurMS) + " s"
		}
		total += it.DurMS
		items = append(items, row)
	}
	assets, err := m.svc.ListAssetsByStatus(ctx, models.AssetReady)
	if err != nil {
		return nil, err
	}
	choices := make([]assetChoice, 0, len(assets))
	for _, a := range assets {
		label := a.Name + " (" + a.Kind
		if a.Kind == proto.KindVideo {
			label += ", " + Seconds(a.DurMS) + " s"
		}
		choices = append(choices, assetChoice{ID: a.ID, Label: label + ")"})
	}
	scopes, err := m.svc.PlaylistScopes(ctx, id)
	if err != nil {
		return nil, err
	}
	if newName == "" {
		newName = p.Name
	}
	return webapp.Context{
		"playlist": p.Playlist, "items": items, "assets": choices, "total": Seconds(total),
		"name": newName, "playing": len(scopes), "base": editURL(id),
		"defaultImage": Seconds(service.DefaultImageDurMS),
	}, nil
}

func (m *module) edit(w http.ResponseWriter, r *http.Request) error {
	id, err := playlistID(r)
	if err != nil {
		return err
	}
	c, err := m.editContext(r.Context(), id, "")
	if err != nil {
		return err
	}
	m.app.View(w, r, "@playlists/edit.p2", c)
	return nil
}

// reject re-renders the edit page with reasons. Errors other than
// validation, existence, and in-use pass through.
func (m *module) reject(ctx context.Context, id uint, newName string, cause error) error {
	switch {
	case errors.Is(cause, service.ErrInvalid), errors.Is(cause, service.ErrExists),
		errors.Is(cause, service.ErrInUse), errors.As(cause, new(inputError)):
	default:
		return notFound(cause)
	}
	c, err := m.editContext(ctx, id, newName)
	if err != nil {
		return err
	}
	return &webapp.Rejected{Template: "@playlists/edit.p2", Values: c, Reasons: []string{cause.Error()}}
}

func playlistID(r *http.Request) (uint, error) {
	n, err := webapp.ParamUint(r, "id")
	return uint(n), err
}

// item reads {id} and {item} and checks the item belongs to the playlist,
// so a form for one playlist cannot edit another's items.
func (m *module) item(r *http.Request) (uint, uint, error) {
	id, err := playlistID(r)
	if err != nil {
		return 0, 0, err
	}
	n, err := webapp.ParamUint(r, "item")
	if err != nil {
		return 0, 0, err
	}
	p, err := m.svc.GetPlaylist(r.Context(), id)
	if err != nil {
		return 0, 0, notFound(err)
	}
	for _, it := range p.Items {
		if it.ID == uint(n) {
			return id, it.ID, nil
		}
	}
	return 0, 0, webapp.ErrNotFound
}

// changed pushes a playlist's new content to the displays playing it.
func (m *module) changed(ctx context.Context, id uint) {
	keys, err := m.svc.PlaylistScopes(ctx, id)
	if err != nil {
		m.log.Warn("cannot find scopes playing a playlist", "playlist", id, "error", err)
		return
	}
	for _, k := range keys {
		if _, err := m.live.PushScope(ctx, k); err != nil {
			m.log.Warn("cannot push playlist change", "playlist", id, "scope", k, "error", err)
		}
	}
}

func (m *module) back(w http.ResponseWriter, r *http.Request, id uint) error {
	m.app.SeeOther(w, r, editURL(id))
	return nil
}

func (m *module) rename(w http.ResponseWriter, r *http.Request) error {
	id, err := playlistID(r)
	if err != nil {
		return err
	}
	name, err := webapp.FormString(r, "name")
	if err != nil {
		return err
	}
	if err := m.svc.RenamePlaylist(r.Context(), id, name); err != nil {
		return m.reject(r.Context(), id, name, err)
	}
	return m.back(w, r, id)
}

func (m *module) destroy(w http.ResponseWriter, r *http.Request) error {
	id, err := playlistID(r)
	if err != nil {
		return err
	}
	if err := m.svc.DeletePlaylist(r.Context(), id); err != nil {
		return m.reject(r.Context(), id, "", err)
	}
	m.app.SeeOther(w, r, "/playlists/")
	return nil
}

// inputError is a form value that could not be read, shown to the operator
// like a validation error.
type inputError struct{ msg string }

func (e inputError) Error() string { return e.msg }

func badInput(format string, args ...any) error { return inputError{fmt.Sprintf(format, args...)} }

// readSeconds parses an on-screen time in seconds ("8", "7.5") as ms. An
// empty value is 0 when optional.
func readSeconds(r *http.Request, optional bool) (int64, error) {
	raw, _ := webapp.FormString(r, "seconds")
	raw = strings.TrimSpace(raw)
	if raw == "" && optional {
		return 0, nil
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 0, badInput("duration must be a number of seconds, such as 8 or 7.5")
	}
	return int64(math.Round(f * 1000)), nil
}

func readFit(r *http.Request) string {
	fit, _ := webapp.FormString(r, "fit")
	return fit
}

func (m *module) addItem(w http.ResponseWriter, r *http.Request) error {
	id, err := playlistID(r)
	if err != nil {
		return err
	}
	assetID, err := webapp.FormUint(r, "asset_id")
	if err != nil {
		return m.reject(r.Context(), id, "", badInput("choose a media file to add"))
	}
	ms, err := readSeconds(r, true)
	if err != nil {
		return m.reject(r.Context(), id, "", err)
	}
	if _, err := m.svc.AddItem(r.Context(), id, uint(assetID), ms, readFit(r)); err != nil {
		if errors.Is(err, service.ErrNotFound) {
			if _, perr := m.svc.GetPlaylist(r.Context(), id); perr != nil {
				return webapp.ErrNotFound
			}
			return m.reject(r.Context(), id, "", badInput("that media file no longer exists"))
		}
		return m.reject(r.Context(), id, "", err)
	}
	m.changed(r.Context(), id)
	return m.back(w, r, id)
}

func (m *module) updateItem(w http.ResponseWriter, r *http.Request) error {
	id, item, err := m.item(r)
	if err != nil {
		return err
	}
	ms, err := readSeconds(r, false)
	if err != nil {
		return m.reject(r.Context(), id, "", err)
	}
	if err := m.svc.UpdateItem(r.Context(), item, ms, readFit(r)); err != nil {
		return m.reject(r.Context(), id, "", err)
	}
	m.changed(r.Context(), id)
	return m.back(w, r, id)
}

func (m *module) moveItem(w http.ResponseWriter, r *http.Request) error {
	id, item, err := m.item(r)
	if err != nil {
		return err
	}
	dir, _ := webapp.FormString(r, "dir")
	delta := 0
	switch dir {
	case "up":
		delta = -1
	case "down":
		delta = 1
	default:
		return m.reject(r.Context(), id, "", badInput("move up or down"))
	}
	if err := m.svc.MoveItem(r.Context(), item, delta); err != nil {
		return m.reject(r.Context(), id, "", err)
	}
	m.changed(r.Context(), id)
	return m.back(w, r, id)
}

func (m *module) removeItem(w http.ResponseWriter, r *http.Request) error {
	id, item, err := m.item(r)
	if err != nil {
		return err
	}
	if err := m.svc.RemoveItem(r.Context(), item); err != nil {
		return m.reject(r.Context(), id, "", err)
	}
	m.changed(r.Context(), id)
	return m.back(w, r, id)
}

// Seconds renders milliseconds as seconds without trailing zeros: 8000 is
// "8", 7500 is "7.5".
func Seconds(ms int64) string {
	return strconv.FormatFloat(float64(ms)/1000, 'f', -1, 64)
}
