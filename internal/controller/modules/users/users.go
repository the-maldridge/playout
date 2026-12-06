// Package users is the account administration page: create sign-in
// accounts, reset passwords, disable accounts, and choose each account's
// permissions. It is CORE:ADMIN's alone, because whoever can grant
// permissions can grant themselves any of them.
//
// Display identities are not accounts (they hold only tokens) and are
// managed on the Displays page.
package users

import (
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

	"github.com/the-maldridge/webapp"
	"github.com/the-maldridge/webapp/auth"

	"github.com/the-maldridge/playout/internal/controller/modules/displays"
	"github.com/the-maldridge/playout/internal/controller/perms"
)

// Name is the module name.
const Name = "users"

// Path is the account list.
const Path = "/users/"

// AccountPath is one account's page; the identity is the "identity" query
// or form field, since an identity may contain a slash.
const AccountPath = "/users/account"

// PageSize is how many accounts the list shows at a time.
const PageSize = 100

//go:embed templates
var templateFS embed.FS

// Module describes the users module.
func Module() webapp.ModuleInfo {
	return webapp.ModuleInfo{
		Name:    Name,
		Factory: func(s *webapp.Scope) (any, error) { return &module{app: s.App()}, nil },
	}
}

type module struct{ app *webapp.App }

var (
	_ webapp.RouteContributor = (*module)(nil)
	_ webapp.Templater        = (*module)(nil)
	_ webapp.Navigator        = (*module)(nil)
)

func (m *module) Templates() (string, fs.FS) {
	sub, err := fs.Sub(templateFS, "templates")
	if err != nil {
		panic("users: embedded templates missing: " + err.Error())
	}
	return Name, sub
}

func (m *module) Nav() []webapp.NavItem {
	return []webapp.NavItem{{Weight: 95, Label: "Users", Href: Path, Perm: auth.CoreAdmin()}}
}

func (m *module) Routes(r webapp.Router) {
	admin := func(h webapp.HandlerErr) http.HandlerFunc {
		return m.app.Guarded(auth.CoreAdmin(), m.app.WrapErr(h))
	}
	r.Get(Path, admin(m.list))
	r.Post("/users/new", admin(m.create))
	r.Get(AccountPath, admin(m.account))
	r.Post(AccountPath, admin(m.save))
}

// --- roles ---

// role is one grantable group, as a checkbox.
type role struct {
	Group string // the group name, MODULE:GRANT
	Label string
	Help  string
	Held  bool
	// Locked is a box the operator may not change: their own CORE:ADMIN.
	Locked bool
}

// described are the grants the page explains, in the order it lists them.
// A PLAYOUT grant a module declares that is not here is still offered,
// under its own name.
var described = []struct {
	perm        auth.Perm
	label, help string
}{
	{auth.CoreAdmin(), "Superuser", "Everything, including this page. Holds every permission below."},
	{perms.Admin, "Playout administrator", "Every permission below, but not account management."},
	{perms.Media, "Media", "Upload and delete images and videos."},
	{perms.Playlist, "Playlists", "Build and edit playlists."},
	{perms.Page, "Pages", "Save web pages for displays to show."},
	{perms.Control, "Control", "Set what targets normally show (content), and the fallback graphic."},
	{perms.Override, "Override", "Set and clear interventions, blank included, over any content."},
	{perms.Displays, "Displays", "Add, edit, and remove displays and groups, and issue display tokens."},
}

// catalog is every role the page offers: the described ones, then any
// other PLAYOUT grant a loaded module declares. Grants of modules that are
// not loaded are not offered, since they would guard nothing.
func (m *module) catalog() []role {
	declared := map[string]bool{}
	for _, p := range m.app.Permissions() {
		declared[p.String()] = true
	}
	var out []role
	seen := map[string]bool{}
	for _, d := range described {
		g := d.perm.String()
		seen[g] = true
		if d.perm != auth.CoreAdmin() && d.perm != perms.Admin && !declared[g] {
			continue
		}
		out = append(out, role{Group: g, Label: d.label, Help: d.help})
	}
	for _, p := range m.app.Permissions() {
		g := p.String()
		if strings.EqualFold(p.Module, perms.Module) && !seen[g] {
			out = append(out, role{Group: g, Label: g})
		}
	}
	return out
}

// --- the list ---

// row is one account in the list.
type row struct {
	Identity string
	Disabled bool
	Roles    []string // labels of the catalog roles held
}

func (m *module) svc() (*auth.Service, error) {
	s := m.app.AuthService()
	if s == nil {
		return nil, errors.New("users: authentication is not installed")
	}
	return s, nil
}

func (m *module) listContext(ctx context.Context, offset int, newIdentity string) (webapp.Context, error) {
	svc, err := m.svc()
	if err != nil {
		return nil, err
	}
	accts, err := svc.Accounts(ctx, PageSize+1, offset)
	if err != nil {
		return nil, err
	}
	more := len(accts) > PageSize
	if more {
		accts = accts[:PageSize]
	}
	cat := m.catalog()
	rows := make([]row, 0, len(accts))
	for _, a := range accts {
		groups, err := svc.Groups(ctx, a.Identity)
		if err != nil {
			return nil, err
		}
		rw := row{Identity: a.Identity, Disabled: a.Disabled}
		for _, rl := range cat {
			if _, ok := groups[rl.Group]; ok {
				rw.Roles = append(rw.Roles, rl.Label)
			}
		}
		rows = append(rows, rw)
	}
	c := webapp.Context{"accounts": rows, "newIdentity": newIdentity, "roles": cat, "accountPath": AccountPath}
	if offset > 0 {
		c["prev"] = Path + "?offset=" + strconv.Itoa(max(0, offset-PageSize))
	}
	if more {
		c["next"] = Path + "?offset=" + strconv.Itoa(offset+PageSize)
	}
	return c, nil
}

func (m *module) list(w http.ResponseWriter, r *http.Request) error {
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	c, err := m.listContext(r.Context(), max(0, offset), "")
	if err != nil {
		return err
	}
	m.app.View(w, r, "@users/list.p2", c)
	return nil
}

// --- create ---

// inputError is a problem with the form, shown to the operator.
type inputError string

func (e inputError) Error() string { return string(e) }

// checkIdentity normalizes a new account's identity the way the framework
// will and refuses the ones that would be confusing.
func checkIdentity(identity string) (string, error) {
	id := strings.ToLower(strings.TrimSpace(identity))
	switch {
	case id == "":
		return "", inputError("enter a username")
	case len(id) > 255:
		return "", inputError("a username is at most 255 characters")
	case strings.ContainsAny(id, " \t\r\n"):
		return "", inputError("a username may not contain spaces")
	case id == displays.ProvisionIdentity:
		return "", inputError(fmt.Sprintf("the username %q is reserved for display provisioning", id))
	case strings.HasPrefix(id, displays.IdentityPrefix):
		return "", inputError(fmt.Sprintf("usernames starting %q are reserved for displays", displays.IdentityPrefix))
	}
	return id, nil
}

// passwordError turns the framework's password refusal into the
// operator's words, and anything else into an internal error.
func passwordError(err error) error {
	if msg, ok := strings.CutPrefix(err.Error(), "auth: password "); ok {
		return inputError("the password " + msg)
	}
	return err
}

func (m *module) create(w http.ResponseWriter, r *http.Request) error {
	vals, err := webapp.FormValues(r)
	if err != nil {
		return err
	}
	svc, err := m.svc()
	if err != nil {
		return err
	}
	raw := vals.Get("identity")
	reject := func(err error) error {
		c, cerr := m.listContext(r.Context(), 0, raw)
		if cerr != nil {
			return cerr
		}
		return &webapp.Rejected{Template: "@users/list.p2", Values: c, Reasons: []string{err.Error()}}
	}
	id, err := checkIdentity(raw)
	if err != nil {
		return reject(err)
	}
	if _, err := svc.Account(r.Context(), id); err == nil {
		return reject(inputError(fmt.Sprintf("%s already has an account", id)))
	} else if !errors.Is(err, auth.ErrUnknownAccount) {
		return err
	}
	if _, err := svc.CreateAccount(r.Context(), id, vals.Get("password")); err != nil {
		if err := passwordError(err); errors.As(err, new(inputError)) {
			return reject(err)
		}
		return err
	}
	if err := m.app.Flash(w, auth.FlashSuccess, "Created "+id+". Choose what it may do."); err != nil {
		return err
	}
	m.app.SeeOther(w, r, accountURL(id))
	return nil
}

func accountURL(identity string) string {
	return AccountPath + "?" + url.Values{"identity": {identity}}.Encode()
}

// --- one account ---

func (m *module) accountContext(ctx context.Context, r *http.Request, identity string) (webapp.Context, error) {
	svc, err := m.svc()
	if err != nil {
		return nil, err
	}
	acct, err := svc.Account(ctx, identity)
	if err != nil {
		return nil, err
	}
	groups, err := svc.Groups(ctx, acct.Identity)
	if err != nil {
		return nil, err
	}
	self := isSelf(r, acct.Identity)
	roles := m.catalog()
	for i := range roles {
		_, roles[i].Held = groups[roles[i].Group]
		roles[i].Locked = self && roles[i].Group == auth.CoreAdmin().String()
	}
	var other []string
	for g := range groups {
		if !slices.ContainsFunc(roles, func(rl role) bool { return rl.Group == g }) {
			other = append(other, g)
		}
	}
	slices.Sort(other)
	return webapp.Context{
		"account": acct, "roles": roles, "otherGroups": other, "self": self,
		"accountPath": AccountPath, "sessionLifetime": svc.SessionLifetime().String(),
	}, nil
}

func isSelf(r *http.Request, identity string) bool {
	u, ok := auth.UserFrom(r)
	return ok && strings.EqualFold(u.Identity, identity)
}

func (m *module) account(w http.ResponseWriter, r *http.Request) error {
	c, err := m.accountContext(r.Context(), r, r.URL.Query().Get("identity"))
	if errors.Is(err, auth.ErrUnknownAccount) {
		m.app.Fail(w, r, http.StatusNotFound, webapp.ErrNotFound)
		return nil
	}
	if err != nil {
		return err
	}
	m.app.View(w, r, "@users/account.p2", c)
	return nil
}

// Actions, as posted in the account form's "action" field.
const (
	ActionSave     = "save"
	ActionPassword = "password"
)

func (m *module) save(w http.ResponseWriter, r *http.Request) error {
	vals, err := webapp.FormValues(r)
	if err != nil {
		return err
	}
	svc, err := m.svc()
	if err != nil {
		return err
	}
	acct, err := svc.Account(r.Context(), vals.Get("identity"))
	if errors.Is(err, auth.ErrUnknownAccount) {
		m.app.Fail(w, r, http.StatusNotFound, webapp.ErrNotFound)
		return nil
	}
	if err != nil {
		return err
	}
	id := acct.Identity

	var msg string
	switch vals.Get("action") {
	case ActionPassword:
		if err := svc.SetPassword(r.Context(), id, vals.Get("password")); err != nil {
			err = passwordError(err)
			if !errors.As(err, new(inputError)) {
				return err
			}
			c, cerr := m.accountContext(r.Context(), r, id)
			if cerr != nil {
				return cerr
			}
			return &webapp.Rejected{Template: "@users/account.p2", Values: c, Reasons: []string{err.Error()}}
		}
		msg = "Changed the password of " + id + "."
	case ActionSave:
		if msg, err = m.saveRoles(r, svc, acct, vals); err != nil {
			return err
		}
	default:
		m.app.Fail(w, r, http.StatusBadRequest, inputError("unknown action"))
		return nil
	}
	if err := m.app.Flash(w, auth.FlashSuccess, msg); err != nil {
		return err
	}
	m.app.SeeOther(w, r, accountURL(id))
	return nil
}

// saveRoles applies the posted checkboxes and the disabled flag. Groups the
// page does not offer are left alone, and an administrator cannot take
// away their own superuser grant or disable themselves: the account that
// could undo either is the one being locked out.
func (m *module) saveRoles(r *http.Request, svc *auth.Service, acct *auth.Account, vals url.Values) (string, error) {
	ctx := r.Context()
	self := isSelf(r, acct.Identity)
	want := map[string]bool{}
	for _, g := range vals["role"] {
		want[g] = true
	}
	held, err := svc.Groups(ctx, acct.Identity)
	if err != nil {
		return "", err
	}
	for _, rl := range m.catalog() {
		_, has := held[rl.Group]
		if self && rl.Group == auth.CoreAdmin().String() {
			continue
		}
		switch {
		case want[rl.Group] && !has:
			err = svc.Grant(ctx, acct.Identity, rl.Group)
		case !want[rl.Group] && has:
			err = svc.Revoke(ctx, acct.Identity, rl.Group)
		}
		if err != nil {
			return "", err
		}
	}
	disabled := vals.Get("disabled") != ""
	if !self && disabled != acct.Disabled {
		if err := svc.SetDisabled(ctx, acct.Identity, disabled); err != nil {
			return "", err
		}
	}
	if disabled && !self {
		return "Saved " + acct.Identity + "; it is disabled.", nil
	}
	return "Saved " + acct.Identity + ".", nil
}
