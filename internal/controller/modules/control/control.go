// Package control is the operator's two pages for what displays show. A
// target (every display, a group, or one display) has two layers:
//
//   - content, what its displays normally show: a playlist or a saved web
//     page (a dashboard, say);
//   - an intervention over the content until cleared: a playlist, a saved
//     web page, or blank.
//
// Any intervention that applies to a display beats any content. Control
// (PLAYOUT:CONTROL) sets content; Override (PLAYOUT:OVERRIDE) sets and
// clears interventions. Each action stores the layer through the service,
// switches the displays whose state changed with the hub's prepare/commit,
// and reports how it went. Control also sets the organization's fallback
// graphic, shown when nothing is set, when content fails, and by a blank
// that names no image.
package control

import (
	"cmp"
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/the-maldridge/webapp"
	"github.com/the-maldridge/webapp/auth"

	"github.com/the-maldridge/playout/internal/controller/hub"
	"github.com/the-maldridge/playout/internal/controller/models"
	"github.com/the-maldridge/playout/internal/controller/modules/state"
	"github.com/the-maldridge/playout/internal/controller/perms"
	"github.com/the-maldridge/playout/internal/controller/service"
	"github.com/the-maldridge/playout/internal/proto"
)

// Name is the module name.
const Name = "control"

// Path is the control page: content and the fallback graphic.
const Path = "/control"

// OverridePath is the override page: interventions.
const OverridePath = "/override"

// DefaultLead is how far after the last ready the displays switch: long
// enough for the commit to reach every display before its time comes.
const DefaultLead = time.Second

// liveModule owns the display connections (modules/ws). It is named, not
// imported, following the rule in AGENTS.md.
const liveModule = "ws"

// live is what this module needs from the connected displays.
type live interface {
	Hub() *hub.Hub
}

// Actions, as posted in the form's "action" field.
const (
	ActionPage     = "page"
	ActionPlaylist = "playlist"
	ActionBlank    = "blank"
	ActionClear    = "clear"
	ActionFallback = "fallback"
)

// BlankBlack is the blank_asset_id value that means black rather than the
// fallback graphic (which is the empty value).
const BlankBlack = "black"

//go:embed templates
var templateFS embed.FS

// Options configures the module.
type Options struct {
	// Lead is the time between the switch's decision and the displays'
	// shared commit time. Zero means DefaultLead.
	Lead time.Duration
}

// Module describes the control module.
func Module(opts Options) webapp.ModuleInfo {
	if opts.Lead <= 0 {
		opts.Lead = DefaultLead
	}
	return webapp.ModuleInfo{
		Name:         Name,
		Dependencies: []string{state.Name, liveModule},
		Permissions:  []auth.Perm{perms.Control, perms.Override},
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
				return nil, fmt.Errorf("%s: module %q is %T, which has no hub", Name, liveModule, v)
			}
			return &module{app: s.App(), svc: svc, live: l, lead: opts.Lead}, nil
		},
	}
}

type module struct {
	app  *webapp.App
	svc  *service.Service
	live live
	lead time.Duration
}

var (
	_ webapp.RouteContributor = (*module)(nil)
	_ webapp.Templater        = (*module)(nil)
	_ webapp.Navigator        = (*module)(nil)
)

func (m *module) Templates() (string, fs.FS) {
	sub, err := fs.Sub(templateFS, "templates")
	if err != nil {
		panic("control: embedded templates missing: " + err.Error())
	}
	return Name, sub
}

func (m *module) Nav() []webapp.NavItem {
	return []webapp.NavItem{
		{Weight: 90, Label: "Control", Href: Path, Perm: perms.Control},
		{Weight: 89, Label: "Override", Href: OverridePath, Perm: perms.Override},
	}
}

// Routes registers the two pages, each guarded by its own grant. The layer
// an action changes is the page's, never a form field, so the guard is the
// whole permission check.
func (m *module) Routes(r webapp.Router) {
	for _, s := range []surface{controlSurface, overrideSurface} {
		r.Get(s.Path, m.app.Guarded(s.Perm, m.app.WrapErr(m.page(s))))
		r.Post(s.Path, m.app.Guarded(s.Perm, m.app.WrapErr(m.act(s))))
	}
}

// surface is one of the two pages: Control sets the layer a target
// normally shows, and the fallback graphic; Override sets the layer over it.
type surface struct {
	Path  string
	Layer string
	Title string
	Perm  auth.Perm
}

var (
	controlSurface  = surface{Path: Path, Layer: service.LayerContent, Title: "Control", Perm: perms.Control}
	overrideSurface = surface{Path: OverridePath, Layer: service.LayerIntervention, Title: "Override", Perm: perms.Override}
)

// Override reports whether this is the intervention page.
func (s surface) Override() bool { return s.Layer == service.LayerIntervention }

// --- the page ---

// choice is an option of a select.
type choice struct {
	Value    string
	Label    string
	Selected bool
}

// form holds what the operator entered, so a rejected post re-renders it.
type form struct {
	Target   string
	Layer    string
	Action   string
	Page     string // a saved page's ID
	Playlist string
	Blank    string // "" for the fallback graphic, BlankBlack, or an asset ID
	Fallback string // "" for black, or an asset ID
}

// scopeRow is one set scope layer in the "currently set" table.
type scopeRow struct {
	Key     string
	Target  string
	Layer   string
	Mode    string
	Detail  string
	Updated string
}

func (m *module) page(s surface) webapp.HandlerErr {
	return func(w http.ResponseWriter, r *http.Request) error {
		f := form{Target: service.ScopeAll, Layer: s.Layer}
		if t := r.URL.Query().Get("target"); t != "" {
			f.Target = t
		}
		c, err := m.context(r.Context(), f, s)
		if err != nil {
			return err
		}
		m.app.View(w, r, "@control/control.p2", c)
		return nil
	}
}

// targets lists the scopes an action can target, as choices with selected
// marked, and the label of each scope key.
func (m *module) targets(ctx context.Context, selected string) (labels map[string]string, all choice, gs, ds []choice, err error) {
	groups, err := m.svc.ListGroups(ctx)
	if err != nil {
		return nil, choice{}, nil, nil, err
	}
	displays, err := m.svc.ListDisplays(ctx)
	if err != nil {
		return nil, choice{}, nil, nil, err
	}
	labels = map[string]string{service.ScopeAll: "All displays"}
	all = choice{Value: service.ScopeAll, Label: labels[service.ScopeAll], Selected: selected == service.ScopeAll}
	for _, g := range groups {
		key := service.GroupScope(g.ID)
		labels[key] = "Group " + g.Name
		gs = append(gs, choice{Value: key, Label: fmt.Sprintf("%s (%d)", g.Name, g.Displays), Selected: selected == key})
	}
	for _, d := range displays {
		key := service.DisplayScope(d.ID)
		label := d.ID
		if d.Name != "" && d.Name != d.ID {
			label = d.Name + " (" + d.ID + ")"
		}
		if !d.Enabled {
			label += ", disabled"
		}
		labels[key] = "Display " + label
		ds = append(ds, choice{Value: key, Label: label, Selected: selected == key})
	}
	return labels, all, gs, ds, nil
}

func (m *module) context(ctx context.Context, f form, s surface) (webapp.Context, error) {
	labels, all, gs, ds, err := m.targets(ctx, f.Target)
	if err != nil {
		return nil, err
	}

	pls, err := m.svc.ListPlaylists(ctx)
	if err != nil {
		return nil, err
	}
	plNames := map[uint]string{}
	var plChoices []choice
	for _, p := range pls {
		plNames[p.ID] = p.Name
		v := strconv.FormatUint(uint64(p.ID), 10)
		plChoices = append(plChoices, choice{Value: v, Label: p.Name, Selected: f.Playlist == v})
	}

	pages, err := m.svc.ListPages(ctx)
	if err != nil {
		return nil, err
	}
	pageNames := map[uint]string{}
	var pageChoices []choice
	for _, p := range pages {
		detail := p.Name + " (" + p.URL + ")"
		if p.Navigate {
			detail = p.Name + " (" + p.URL + ", full navigation)"
		}
		pageNames[p.ID] = detail
		v := strconv.FormatUint(uint64(p.ID), 10)
		pageChoices = append(pageChoices, choice{Value: v, Label: p.Name, Selected: f.Page == v})
	}

	assets, err := m.svc.ListAssets(ctx)
	if err != nil {
		return nil, err
	}
	fallback, err := m.svc.Fallback(ctx)
	if err != nil {
		return nil, err
	}
	fallbackName := "black"
	if fallback != nil {
		fallbackName = fallback.Name
	}
	if f.Action != ActionFallback && fallback != nil {
		f.Fallback = strconv.FormatUint(uint64(fallback.ID), 10)
	}
	assetNames := map[uint]string{}
	var blanks, fallbacks []choice
	for _, a := range assets {
		assetNames[a.ID] = a.Name
		if a.Ready() && a.Kind == proto.KindImage {
			v := strconv.FormatUint(uint64(a.ID), 10)
			blanks = append(blanks, choice{Value: v, Label: a.Name, Selected: f.Blank == v})
			fallbacks = append(fallbacks, choice{Value: v, Label: a.Name, Selected: f.Fallback == v})
		}
	}

	scopes, err := m.svc.ListScopes(ctx)
	if err != nil {
		return nil, err
	}
	rows := make([]scopeRow, 0, len(scopes))
	for _, sc := range scopes {
		rows = append(rows, describe(sc, labels, plNames, pageNames, assetNames))
	}
	sortScopes(rows)

	return webapp.Context{
		"form": f, "all": all, "groups": gs, "displays": ds,
		"playlists": plChoices, "pages": pageChoices, "blanks": blanks, "fallbacks": fallbacks,
		"fallbackName": fallbackName, "scopes": rows, "targetLabels": labels,
		"blankBlack": BlankBlack, "surface": s,
	}, nil
}

func describe(sc models.Scope, labels map[string]string, plNames, pageNames, assetNames map[uint]string) scopeRow {
	row := scopeRow{
		Key: sc.Key, Target: labels[sc.Key], Layer: sc.Layer, Mode: sc.Mode,
		Updated: sc.UpdatedAt.Local().Format("2006-01-02 15:04:05"),
	}
	if row.Target == "" {
		row.Target = sc.Key // a display or group that no longer exists
	}
	switch sc.Mode {
	case proto.ModePlaylist:
		if sc.PlaylistID != nil {
			row.Detail = plNames[*sc.PlaylistID]
		}
	case proto.ModePage:
		if sc.PageID != nil {
			row.Detail = pageNames[*sc.PageID]
		}
	case proto.ModeBlank:
		switch {
		case sc.BlankAssetID != nil:
			row.Detail = assetNames[*sc.BlankAssetID]
		case sc.BlankBlack:
			row.Detail = "black"
		default:
			row.Detail = "fallback graphic"
		}
	}
	return row
}

// sortScopes orders rows widest first (all, groups, displays, as they
// override), then by target, content before intervention.
func sortScopes(rows []scopeRow) {
	rank := func(key string) int {
		kind, _, _ := service.ParseScopeKey(key)
		return int(kind)
	}
	slices.SortStableFunc(rows, func(a, b scopeRow) int {
		return cmp.Or(cmp.Compare(rank(a.Key), rank(b.Key)), strings.Compare(a.Target, b.Target), strings.Compare(a.Layer, b.Layer))
	})
}

// --- the actions ---

// inputError is a problem with the form, shown to the operator.
type inputError string

func (e inputError) Error() string { return string(e) }

func (m *module) act(s surface) webapp.HandlerErr {
	return func(w http.ResponseWriter, r *http.Request) error {
		return m.actOn(w, r, s)
	}
}

func (m *module) actOn(w http.ResponseWriter, r *http.Request, s surface) error {
	vals, err := webapp.FormValues(r)
	if err != nil {
		return err
	}
	get := func(k string) string { return strings.TrimSpace(vals.Get(k)) }
	f := form{
		Target: get("target"), Layer: s.Layer, Action: get("action"),
		Page: get("page_id"), Playlist: get("playlist_id"),
		Blank: get("blank_asset_id"), Fallback: get("fallback_asset_id"),
	}

	var res result
	switch {
	case f.Action == ActionFallback && s.Override():
		err = inputError("the fallback graphic is set on the Control page")
	case f.Action == ActionFallback:
		res, err = m.setFallback(r.Context(), f)
	default:
		res, err = m.apply(r.Context(), f)
	}
	if err != nil {
		if !isOperatorError(err) {
			return err
		}
		if f.Target == "" {
			f.Target = service.ScopeAll
		}
		c, cerr := m.context(r.Context(), f, s)
		if cerr != nil {
			return cerr
		}
		return &webapp.Rejected{Template: "@control/control.p2", Values: c, Reasons: []string{err.Error()}}
	}
	// The summary travels as a flash; the query keeps the target selected
	// on the page the redirect lands on.
	labels, _, _, _, err := m.targets(r.Context(), f.Target)
	if err != nil {
		return err
	}
	v := res.view(labels)
	kind := auth.FlashSuccess
	if v.Warn {
		kind = auth.FlashWarning
	}
	if err := m.app.Flash(w, kind, v.Title+": "+v.Summary); err != nil {
		return err
	}
	next := s.Path
	if f.Action != ActionFallback {
		next += "?" + url.Values{"target": {f.Target}}.Encode()
	}
	m.app.SeeOther(w, r, next)
	return nil
}

func isOperatorError(err error) bool {
	return errors.Is(err, service.ErrInvalid) || errors.Is(err, service.ErrNotFound) ||
		errors.As(err, new(inputError))
}

// apply performs one action on one layer of a target and switches the
// displays whose state it changed.
func (m *module) apply(ctx context.Context, f form) (result, error) {
	res := result{Action: f.Action, Layer: f.Layer, Target: f.Target}
	if _, _, err := service.ParseScopeKey(f.Target); err != nil {
		return res, inputError("choose a target")
	}
	if f.Layer != service.LayerContent && f.Layer != service.LayerIntervention {
		return res, inputError("choose whether this is the target's content or an intervention")
	}
	var in service.ScopeInput
	switch f.Action {
	case ActionPage:
		id, err := strconv.ParseUint(f.Page, 10, 32)
		if err != nil || id == 0 {
			return res, inputError("choose a page to show")
		}
		in = service.ScopeInput{Mode: proto.ModePage, PageID: uint(id)}
	case ActionPlaylist:
		id, err := strconv.ParseUint(f.Playlist, 10, 32)
		if err != nil || id == 0 {
			return res, inputError("choose a playlist to play")
		}
		in = service.ScopeInput{Mode: proto.ModePlaylist, PlaylistID: uint(id)}
	case ActionBlank:
		in = service.ScopeInput{Mode: proto.ModeBlank}
		switch f.Blank {
		case "":
		case BlankBlack:
			in.BlankBlack = true
		default:
			id, err := strconv.ParseUint(f.Blank, 10, 32)
			if err != nil || id == 0 {
				return res, inputError("choose the fallback graphic, black, or an image")
			}
			in.BlankAssetID = uint(id)
		}
	case ActionClear:
	default:
		return res, inputError("choose an action")
	}

	ids, err := m.svc.Targets(ctx, f.Target)
	if err != nil {
		return res, err
	}
	before := m.effective(ctx, ids)

	if f.Action == ActionClear {
		_, cleared, err := m.svc.ClearScope(ctx, f.Target, f.Layer)
		if err != nil {
			return res, err
		}
		if !cleared {
			res.NoOp = true
			return res, nil
		}
	} else if _, err := m.svc.SetScope(ctx, f.Target, f.Layer, in); err != nil {
		return res, err
	}

	// Switch only the displays whose state changed. One an intervention or
	// a narrower scope covers keeps playing undisturbed.
	var changed []string
	after := m.effective(ctx, ids)
	for _, id := range ids {
		b, okb := before[id]
		a, oka := after[id]
		if okb && oka && proto.SameContent(a, b) {
			res.Unchanged++
			continue
		}
		changed = append(changed, id)
	}
	if len(changed) > 0 {
		sw := m.live.Hub().Switch(ctx, changed, m.lead)
		res.Committed, res.FellBack, res.Offline = len(sw.Committed), len(sw.FellBack), len(sw.Offline)
	}
	return res, nil
}

// effective resolves each display's state; one that cannot be resolved is
// left out, which counts as changed.
func (m *module) effective(ctx context.Context, ids []string) map[string]proto.State {
	out := make(map[string]proto.State, len(ids))
	for _, id := range ids {
		if st, err := m.svc.Effective(ctx, id); err == nil {
			out[id] = st
		}
	}
	return out
}

// setFallback changes the fallback graphic and pushes every display: each
// state carries it, and it shows on those with nothing set. No switch is
// needed, so it is a plain push.
func (m *module) setFallback(ctx context.Context, f form) (result, error) {
	res := result{Action: ActionFallback}
	var id uint64
	if f.Fallback != "" {
		var err error
		if id, err = strconv.ParseUint(f.Fallback, 10, 32); err != nil || id == 0 {
			return res, inputError("choose an image, or black")
		}
	}
	if _, err := m.svc.SetFallback(ctx, uint(id)); err != nil {
		return res, err
	}
	ids, err := m.svc.Targets(ctx, service.ScopeAll)
	if err != nil {
		return res, err
	}
	res.Committed = len(m.live.Hub().Push(ids...))
	return res, nil
}

// --- the result, as a flash ---

// result is the summary of the last action.
type result struct {
	Action    string
	Layer     string
	Target    string
	Committed int // for the fallback: the displays it was pushed to
	FellBack  int
	Offline   int
	Unchanged int
	NoOp      bool
}

// resultView is the summary as the page shows it.
type resultView struct {
	Title   string
	Summary string
	Warn    bool
}

// titles name each layer's actions; %s is the target.
var titles = map[string]map[string]string{
	service.LayerContent: {
		ActionPage:     "Set the content of %s to a web page",
		ActionPlaylist: "Set the content of %s to a playlist",
		ActionClear:    "Cleared the content of %s",
	},
	service.LayerIntervention: {
		ActionPage:     "Took over %s with a web page",
		ActionPlaylist: "Took over %s with a playlist",
		ActionBlank:    "Blanked %s",
		ActionClear:    "Ended the intervention on %s",
	},
}

// view words the summary, naming the target by its label.
func (r result) view(labels map[string]string) resultView {
	if r.Action == ActionFallback {
		return resultView{
			Title:   "Changed the fallback graphic",
			Summary: fmt.Sprintf("sent to %d connected display(s); the rest get it when they connect.", r.Committed),
		}
	}
	target, ok := labels[r.Target]
	if !ok {
		target = r.Target
	}
	if r.NoOp {
		what := map[string]string{service.LayerContent: "content", service.LayerIntervention: "intervention"}[r.Layer]
		return resultView{Title: fmt.Sprintf("%s had no %s set", target, what), Summary: "Nothing changed."}
	}
	format := titles[r.Layer][r.Action]
	if format == "" {
		format = "Changed %s"
	}
	committed, fell, off, same := r.Committed, r.FellBack, r.Offline, r.Unchanged
	parts := []string{fmt.Sprintf("applied to %d", committed)}
	if fell > 0 {
		parts = append(parts, fmt.Sprintf("%d fell back (not ready in time; switched without sync)", fell))
	}
	if off > 0 {
		parts = append(parts, fmt.Sprintf("%d offline (will update when they connect)", off))
	}
	if same > 0 {
		parts = append(parts, fmt.Sprintf("%d unchanged (an intervention or a narrower setting covers them)", same))
	}
	if committed+fell+off+same == 0 {
		parts = []string{"no displays are in this target yet"}
	}
	return resultView{Title: fmt.Sprintf(format, target), Summary: strings.Join(parts, ", ") + ".", Warn: fell > 0}
}
