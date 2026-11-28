// Package pages is the module for saved web pages: a name, a URL, and
// whether the page is shown in a frame or by full navigation. The control
// page shows them on targets as content or as an intervention. A change to
// a page that is showing is pushed to the displays showing it.
package pages

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/the-maldridge/webapp"
	"github.com/the-maldridge/webapp/auth"

	"github.com/the-maldridge/playout/internal/controller/modules/state"
	"github.com/the-maldridge/playout/internal/controller/perms"
	"github.com/the-maldridge/playout/internal/controller/service"
)

// Name is the module name.
const Name = "pages"

// liveModule owns the display connections (modules/ws). It is named, not
// imported, following the rule in AGENTS.md.
const liveModule = "ws"

// live is what this module needs from the connected displays.
type live interface {
	PushScope(ctx context.Context, key string) ([]string, error)
}

//go:embed templates
var templateFS embed.FS

// Module describes the pages module.
func Module() webapp.ModuleInfo {
	return webapp.ModuleInfo{
		Name:         Name,
		Dependencies: []string{state.Name, liveModule},
		Permissions:  []auth.Perm{perms.Page},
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
		panic("pages: embedded templates missing: " + err.Error())
	}
	return Name, sub
}

func (m *module) Nav() []webapp.NavItem {
	return []webapp.NavItem{{Weight: 55, Label: "Pages", Href: "/pages/", Perm: perms.Page}}
}

func (m *module) Routes(r webapp.Router) {
	admin := func(h webapp.HandlerErr) http.HandlerFunc {
		return m.app.Guarded(perms.Page, m.app.WrapErr(h))
	}
	r.Route("/pages", func(r webapp.Router) {
		r.Get("/", admin(m.list))
		r.Post("/new", admin(m.create))
		r.Get("/{id}", admin(m.edit))
		r.Post("/{id}", admin(m.update))
		r.Post("/{id}/delete", admin(m.destroy))
	})
}

func editURL(id uint) string { return "/pages/" + strconv.FormatUint(uint64(id), 10) }

func pageID(r *http.Request) (uint, error) {
	n, err := webapp.ParamUint(r, "id")
	return uint(n), err
}

// readInput reads the page form.
func readInput(r *http.Request) (service.PageInput, error) {
	vals, err := webapp.FormValues(r)
	if err != nil {
		return service.PageInput{}, err
	}
	return service.PageInput{
		Name: vals.Get("name"), URL: vals.Get("url"), Navigate: vals.Get("navigate") != "",
	}, nil
}

// operatorError reports whether err is the operator's to fix.
func operatorError(err error) bool {
	return errors.Is(err, service.ErrInvalid) || errors.Is(err, service.ErrExists) || errors.Is(err, service.ErrInUse)
}

// --- list and create ---

func (m *module) listContext(ctx context.Context, in service.PageInput) (webapp.Context, error) {
	ps, err := m.svc.ListPages(ctx)
	if err != nil {
		return nil, err
	}
	return webapp.Context{"pages": ps, "form": in}, nil
}

func (m *module) list(w http.ResponseWriter, r *http.Request) error {
	c, err := m.listContext(r.Context(), service.PageInput{})
	if err != nil {
		return err
	}
	m.app.View(w, r, "@pages/list.p2", c)
	return nil
}

func (m *module) create(w http.ResponseWriter, r *http.Request) error {
	in, err := readInput(r)
	if err != nil {
		return err
	}
	if _, err := m.svc.CreatePage(r.Context(), in); err != nil {
		if !operatorError(err) {
			return err
		}
		c, lerr := m.listContext(r.Context(), in)
		if lerr != nil {
			return lerr
		}
		return &webapp.Rejected{Template: "@pages/list.p2", Values: c, Reasons: []string{err.Error()}}
	}
	m.app.SeeOther(w, r, "/pages/")
	return nil
}

// --- edit, update, delete ---

func (m *module) editContext(ctx context.Context, id uint, in *service.PageInput) (webapp.Context, error) {
	p, err := m.svc.GetPage(ctx, id)
	if errors.Is(err, service.ErrNotFound) {
		return nil, webapp.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	scopes, err := m.svc.PageScopes(ctx, id)
	if err != nil {
		return nil, err
	}
	form := service.PageInput{Name: p.Name, URL: p.URL, Navigate: p.Navigate}
	if in != nil {
		form = *in
	}
	return webapp.Context{"page": p, "form": form, "showing": len(scopes), "base": editURL(id)}, nil
}

func (m *module) edit(w http.ResponseWriter, r *http.Request) error {
	id, err := pageID(r)
	if err != nil {
		return err
	}
	c, err := m.editContext(r.Context(), id, nil)
	if err != nil {
		return err
	}
	m.app.View(w, r, "@pages/edit.p2", c)
	return nil
}

// reject re-renders the edit page with the operator's input and reasons.
func (m *module) reject(ctx context.Context, id uint, in *service.PageInput, cause error) error {
	if errors.Is(cause, service.ErrNotFound) {
		return webapp.ErrNotFound
	}
	if !operatorError(cause) {
		return cause
	}
	c, err := m.editContext(ctx, id, in)
	if err != nil {
		return err
	}
	return &webapp.Rejected{Template: "@pages/edit.p2", Values: c, Reasons: []string{cause.Error()}}
}

func (m *module) update(w http.ResponseWriter, r *http.Request) error {
	id, err := pageID(r)
	if err != nil {
		return err
	}
	in, err := readInput(r)
	if err != nil {
		return err
	}
	if err := m.svc.UpdatePage(r.Context(), id, in); err != nil {
		return m.reject(r.Context(), id, &in, err)
	}
	m.changed(r.Context(), id)
	m.app.SeeOther(w, r, "/pages/")
	return nil
}

// changed pushes a page's new URL to the displays showing it.
func (m *module) changed(ctx context.Context, id uint) {
	keys, err := m.svc.PageScopes(ctx, id)
	if err != nil {
		m.log.Warn("cannot find scopes showing a page", "page", id, "error", err)
		return
	}
	for _, k := range keys {
		if _, err := m.live.PushScope(ctx, k); err != nil {
			m.log.Warn("cannot push page change", "page", id, "scope", k, "error", err)
		}
	}
}

func (m *module) destroy(w http.ResponseWriter, r *http.Request) error {
	id, err := pageID(r)
	if err != nil {
		return err
	}
	if err := m.svc.DeletePage(r.Context(), id); err != nil {
		return m.reject(r.Context(), id, nil, err)
	}
	m.app.SeeOther(w, r, "/pages/")
	return nil
}
