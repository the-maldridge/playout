// Package displays is the module for administering displays and their
// credentials. Each display authenticates as the identity "display-<id>"
// with a bearer token from the framework's token store, and holds the
// DISPLAYS:PLAY group while it is enabled.
package displays

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/the-maldridge/webapp"
	"github.com/the-maldridge/webapp/auth"

	"github.com/the-maldridge/playout/internal/controller/hub"
	"github.com/the-maldridge/playout/internal/controller/models"
	"github.com/the-maldridge/playout/internal/controller/modules/state"
	"github.com/the-maldridge/playout/internal/controller/perms"
	"github.com/the-maldridge/playout/internal/controller/service"
)

// Name is the module name.
const Name = "displays"

//go:embed templates
var templateFS embed.FS

// Module describes the displays module.
func Module() webapp.ModuleInfo {
	return webapp.ModuleInfo{
		Name:         Name,
		Dependencies: []string{state.Name, liveModule},
		Permissions:  []auth.Perm{PermPlay, PermProvision, perms.Displays},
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
				return nil, fmt.Errorf("%s: module %q is %T, which cannot push or revoke", Name, liveModule, v)
			}
			return &module{app: s.App(), svc: svc, live: l}, nil
		},
	}
}

// liveModule is the name of the module that owns the display connections
// (modules/ws). It is named rather than imported because that package
// imports this one for display authentication.
const liveModule = "ws"

// live is what this module needs from the connected displays.
type live interface {
	// Push sends the current state to whichever of ids are connected.
	Push(ids ...string) []string
	// Revoke disconnects a display whose credentials were revoked.
	Revoke(id string) bool
	// Online reports the connected displays and their last status.
	Online() []hub.DisplayStatus
}

type module struct {
	app  *webapp.App
	svc  *service.Service
	live live
}

var (
	_ webapp.RouteContributor = (*module)(nil)
	_ webapp.Templater        = (*module)(nil)
	_ webapp.Navigator        = (*module)(nil)
)

// Templates mounts the module's templates as @displays/.
func (m *module) Templates() (string, fs.FS) {
	sub, err := fs.Sub(templateFS, "templates")
	if err != nil {
		panic("displays: embedded templates missing: " + err.Error())
	}
	return Name, sub
}

// Nav places Displays and Groups in the navigation for PLAYOUT:DISPLAYS.
func (m *module) Nav() []webapp.NavItem {
	return []webapp.NavItem{
		{Weight: 80, Label: "Displays", Href: "/displays/", Perm: perms.Displays},
		{Weight: 79, Label: "Groups", Href: "/groups/", Perm: perms.Displays},
	}
}

// Routes registers the admin pages and the display diagnostic endpoint.
func (m *module) Routes(r webapp.Router) {
	admin := func(h webapp.HandlerErr) http.HandlerFunc {
		return m.app.Guarded(perms.Displays, m.app.WrapErr(h))
	}
	r.Route("/displays", func(r webapp.Router) {
		r.Get("/", admin(m.list))
		r.Get("/new", admin(m.newForm))
		r.Post("/new", admin(m.create))
		r.Post("/provision-token", admin(m.provisionCreate))
		r.Post("/provision-token/revoke", admin(m.provisionRevoke))
		r.Get("/{id}/edit", admin(m.editForm))
		r.Post("/{id}/edit", admin(m.update))
		r.Post("/{id}/token", admin(m.rotate))
		r.Post("/{id}/delete", admin(m.destroy))
	})
	r.Route("/groups", func(r webapp.Router) {
		r.Get("/", admin(m.groupList))
		r.Post("/new", admin(m.groupCreate))
		r.Get("/{id}/edit", admin(m.groupEditForm))
		r.Post("/{id}/edit", admin(m.groupRename))
		r.Post("/{id}/delete", admin(m.groupDelete))
	})
	r.Post("/api/provision", m.app.Guarded(PermProvision, m.app.WrapErr(m.provision)))
	r.Get("/api/whoami", m.app.Guarded(PermPlay, m.app.WrapErr(m.whoami)))
}

func (m *module) auth() (*auth.Service, error) {
	a := m.app.AuthService()
	if a == nil {
		return nil, errors.New("displays: authentication is not installed")
	}
	return a, nil
}

// row is one line of the list page.
type row struct {
	models.Display
	Groups    []models.Group // the groups the display is in, by name
	Token     *auth.APIToken // the live player token, nil if none
	Seen      *time.Time     // when the display was last connected; nil for never
	TokenUsed *time.Time     // the token's last use, to the minute; nil for never

	// From the live connection. Online is connected and reporting
	// (hub.StatusStale); Silent is connected but not reporting.
	Online      bool
	Silent      bool
	Downloading int    // assets the player is still fetching
	Showing     string // what the display shows: mode and layer
	Failed      string // why it is not showing what it was sent
	LastError   string
	LastErrorAt time.Time
}

func (m *module) list(w http.ResponseWriter, r *http.Request) error {
	a, err := m.auth()
	if err != nil {
		return err
	}
	ds, err := m.svc.ListDisplays(r.Context())
	if err != nil {
		return err
	}
	groups, err := m.svc.ListGroups(r.Context())
	if err != nil {
		return err
	}
	members, err := m.svc.Memberships(r.Context())
	if err != nil {
		return err
	}
	online := map[string]hub.DisplayStatus{}
	for _, s := range m.live.Online() {
		online[s.ID] = s
	}
	now := time.Now()
	rows := make([]row, 0, len(ds))
	for _, d := range ds {
		rw := row{Display: d, Seen: d.LastSeen}
		if s, ok := online[d.ID]; ok {
			rw.Online, rw.Silent = s.Reporting(now), !s.Reporting(now)
			rw.Seen = &s.LastSeen
			if st := s.Status; st != nil {
				rw.Showing = st.Mode
				if st.Layer != "" {
					rw.Showing += " (" + st.Layer + ")"
				}
				rw.Failed = st.Failed
				rw.Downloading = st.CachePending
			}
			rw.LastError = s.LastError
			rw.LastErrorAt = s.LastErrorAt
		}
		// groups is ordered by name, so the tags are too.
		for _, g := range groups {
			if slices.Contains(members[d.ID], g.ID) {
				rw.Groups = append(rw.Groups, g.Group)
			}
		}
		toks, err := a.ListTokens(r.Context(), Identity(d.ID))
		if err != nil {
			return err
		}
		for i := range toks {
			if !toks[i].Disabled {
				rw.Token = &toks[i]
				rw.TokenUsed = toks[i].LastUsedAt
			}
		}
		rows = append(rows, rw)
	}
	provisioning, err := provisionToken(r.Context(), a)
	if err != nil {
		return err
	}
	m.app.View(w, r, "@displays/list.p2", webapp.Context{"displays": rows, "provisioning": provisioning})
	return nil
}

// formValues reads the display form.
type formValues struct {
	ID       string
	Name     string
	GroupIDs []uint
	Enabled  bool

	AllowReprovision bool
}

func (v formValues) input() service.DisplayInput {
	return service.DisplayInput{
		Name: v.Name, GroupIDs: v.GroupIDs, Enabled: v.Enabled,
		AllowReprovision: v.AllowReprovision,
	}
}

func readForm(r *http.Request) (formValues, []string) {
	var v formValues
	var reasons []string
	var err error
	if v.ID, err = webapp.FormString(r, "id"); err != nil {
		return v, []string{"The form could not be read."}
	}
	v.Name, _ = webapp.FormString(r, "name")
	all, err := webapp.FormValues(r)
	if err != nil {
		return v, []string{"The form could not be read."}
	}
	for _, raw := range all["group_ids"] {
		g, err := strconv.ParseUint(raw, 10, 32)
		if err != nil || g == 0 {
			reasons = append(reasons, "Choose groups from the list.")
			continue
		}
		v.GroupIDs = append(v.GroupIDs, uint(g))
	}
	if v.Enabled, err = webapp.FormBool(r, "enabled"); err != nil {
		reasons = append(reasons, "Enabled must be a yes or no.")
	}
	if v.AllowReprovision, err = webapp.FormBool(r, "allow_reprovision"); err != nil {
		reasons = append(reasons, "Allow re-provisioning must be a yes or no.")
	}
	return v, reasons
}

// groupChoice is one checkbox in the display form's group list.
type groupChoice struct {
	ID      uint
	Name    string
	Checked bool
}

// formContext is what the display form renders with, including a checkbox
// per group with the display's groups checked.
func (m *module) formContext(ctx context.Context, v formValues, existed bool) (webapp.Context, error) {
	groups, err := m.svc.ListGroups(ctx)
	if err != nil {
		return nil, err
	}
	choices := make([]groupChoice, 0, len(groups))
	for _, g := range groups {
		choices = append(choices, groupChoice{ID: g.ID, Name: g.Name, Checked: slices.Contains(v.GroupIDs, g.ID)})
	}
	action := "/displays/new"
	if existed {
		action = "/displays/" + v.ID + "/edit"
	}
	return webapp.Context{"display": v, "groups": choices, "existed": existed, "action": action}, nil
}

func (m *module) form(w http.ResponseWriter, r *http.Request, v formValues, existed bool) error {
	ctx, err := m.formContext(r.Context(), v, existed)
	if err != nil {
		return err
	}
	m.app.View(w, r, "@displays/form.p2", ctx)
	return nil
}

// reject re-renders the form with reasons.
func (m *module) reject(ctx context.Context, v formValues, existed bool, reasons ...string) error {
	values, err := m.formContext(ctx, v, existed)
	if err != nil {
		return err
	}
	return &webapp.Rejected{Template: "@displays/form.p2", Values: values, Reasons: reasons}
}

// rejected turns a service validation error into a re-rendered form, and
// passes anything else through.
func (m *module) rejected(ctx context.Context, err error, v formValues, existed bool) error {
	if errors.Is(err, service.ErrInvalid) || errors.Is(err, service.ErrExists) {
		return m.reject(ctx, v, existed, err.Error())
	}
	return notFound(err)
}

// notFound maps the service's missing-row error to the framework's 404.
func notFound(err error) error {
	if errors.Is(err, service.ErrNotFound) {
		return webapp.ErrNotFound
	}
	return err
}

func (m *module) newForm(w http.ResponseWriter, r *http.Request) error {
	return m.form(w, r, formValues{Enabled: true}, false)
}

func (m *module) create(w http.ResponseWriter, r *http.Request) error {
	a, err := m.auth()
	if err != nil {
		return err
	}
	v, reasons := readForm(r)
	if len(reasons) > 0 {
		return m.reject(r.Context(), v, false, reasons...)
	}
	d, err := m.svc.CreateDisplay(r.Context(), v.ID, v.input())
	if err != nil {
		return m.rejected(r.Context(), err, v, false)
	}
	if err := setEnabled(r.Context(), a, d.ID, d.Enabled); err != nil {
		return m.undoCreate(r.Context(), d.ID, err)
	}
	token, err := issueToken(r.Context(), a, d.ID)
	if err != nil {
		return m.undoCreate(r.Context(), d.ID, err)
	}
	m.showToken(w, r, d, token, true)
	return nil
}

// undoCreate removes a display whose credentials could not be set up, so a
// half-provisioned display is not left behind.
func (m *module) undoCreate(ctx context.Context, id string, cause error) error {
	if a, err := m.auth(); err == nil {
		_ = revokeAll(ctx, a, id)
	}
	if err := m.svc.DeleteDisplay(ctx, id); err != nil {
		return fmt.Errorf("%w (and removing the display failed: %v)", cause, err)
	}
	return cause
}

func (m *module) editForm(w http.ResponseWriter, r *http.Request) error {
	d, err := m.svc.GetDisplay(r.Context(), webapp.URLParam(r, "id"))
	if err != nil {
		return notFound(err)
	}
	groups, err := m.svc.DisplayGroupIDs(r.Context(), d.ID)
	if err != nil {
		return err
	}
	return m.form(w, r, formValues{
		ID: d.ID, Name: d.Name, GroupIDs: groups, Enabled: d.Enabled,
		AllowReprovision: d.AllowReprovision,
	}, true)
}

func (m *module) update(w http.ResponseWriter, r *http.Request) error {
	a, err := m.auth()
	if err != nil {
		return err
	}
	v, reasons := readForm(r)
	v.ID = webapp.URLParam(r, "id") // the path names the display, not the form
	if len(reasons) > 0 {
		return m.reject(r.Context(), v, true, reasons...)
	}
	d, err := m.svc.UpdateDisplay(r.Context(), v.ID, v.input())
	if err != nil {
		return m.rejected(r.Context(), err, v, true)
	}
	if err := setEnabled(r.Context(), a, d.ID, d.Enabled); err != nil {
		return err
	}
	if d.Enabled {
		// Its groups may have changed, and with them its state.
		m.live.Push(d.ID)
	} else {
		m.live.Revoke(d.ID)
	}
	m.app.SeeOther(w, r, "/displays/")
	return nil
}

func (m *module) rotate(w http.ResponseWriter, r *http.Request) error {
	a, err := m.auth()
	if err != nil {
		return err
	}
	d, err := m.svc.GetDisplay(r.Context(), webapp.URLParam(r, "id"))
	if err != nil {
		return notFound(err)
	}
	if err := revokeTokens(r.Context(), a, d.ID); err != nil {
		return err
	}
	m.live.Revoke(d.ID)
	token, err := issueToken(r.Context(), a, d.ID)
	if err != nil {
		return err
	}
	m.showToken(w, r, d, token, false)
	return nil
}

func (m *module) destroy(w http.ResponseWriter, r *http.Request) error {
	a, err := m.auth()
	if err != nil {
		return err
	}
	id := webapp.URLParam(r, "id")
	if _, err := m.svc.GetDisplay(r.Context(), id); err != nil {
		return notFound(err)
	}
	// Credentials go first: if removing the row then fails, the display
	// is left unable to authenticate rather than authenticated and
	// unlisted.
	if err := revokeAll(r.Context(), a, id); err != nil {
		return err
	}
	if err := m.svc.DeleteDisplay(r.Context(), id); err != nil {
		return notFound(err)
	}
	m.live.Revoke(id)
	m.app.SeeOther(w, r, "/displays/")
	return nil
}

// showToken renders the one and only view of a token's plaintext.
func (m *module) showToken(w http.ResponseWriter, r *http.Request, d *models.Display, token string, created bool) {
	// The page holds a credential: no cache may keep it.
	w.Header().Set("Cache-Control", "no-store")
	m.app.View(w, r, "@displays/token.p2", webapp.Context{
		"display": d,
		"token":   token,
		"created": created,
	})
}

func (m *module) whoami(w http.ResponseWriter, r *http.Request) error {
	a, err := m.auth()
	if err != nil {
		return err
	}
	id, err := DisplayID(a, r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return nil
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	return json.NewEncoder(w).Encode(map[string]string{"display_id": id})
}

// setEnabled grants or revokes the display's play permission. Token groups
// are read per request, so this takes effect on the display's next request.
func setEnabled(ctx context.Context, a *auth.Service, id string, enabled bool) error {
	if enabled {
		return a.Grant(ctx, Identity(id), PermPlay.String())
	}
	return a.Revoke(ctx, Identity(id), PermPlay.String())
}

// issueToken creates a never-expiring player token and returns its
// plaintext. Displays are long-lived appliances; revocation, not expiry, is
// how a token ends.
func issueToken(ctx context.Context, a *auth.Service, id string) (string, error) {
	res, err := a.NewToken(ctx, Identity(id), TokenName, 0)
	if err != nil {
		return "", fmt.Errorf("issue token for display %s: %w", id, err)
	}
	return res.Token, nil
}

// revokeTokens disables every live token of a display.
func revokeTokens(ctx context.Context, a *auth.Service, id string) error {
	toks, err := a.ListTokens(ctx, Identity(id))
	if err != nil {
		return err
	}
	for _, t := range toks {
		if t.Disabled {
			continue
		}
		if err := a.RevokeToken(ctx, t.ID); err != nil {
			return fmt.Errorf("revoke token %d of display %s: %w", t.ID, id, err)
		}
	}
	return nil
}

// revokeAll removes every credential a display has.
func revokeAll(ctx context.Context, a *auth.Service, id string) error {
	if err := revokeTokens(ctx, a, id); err != nil {
		return err
	}
	return setEnabled(ctx, a, id, false)
}
