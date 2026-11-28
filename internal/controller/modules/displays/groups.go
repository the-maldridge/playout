package displays

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/the-maldridge/webapp"

	"github.com/the-maldridge/playout/internal/controller/models"
	"github.com/the-maldridge/playout/internal/controller/service"
)

// groupID reads the {id} path parameter.
func groupID(r *http.Request) (uint, error) {
	n, err := webapp.ParamUint(r, "id")
	if err != nil {
		return 0, err
	}
	return uint(n), nil
}

// groupListContext is what the groups page renders with. newName echoes a
// rejected create.
func (m *module) groupListContext(ctx context.Context, newName string) (webapp.Context, error) {
	groups, err := m.svc.ListGroups(ctx)
	if err != nil {
		return nil, err
	}
	return webapp.Context{"groups": groups, "newName": newName}, nil
}

func (m *module) groupList(w http.ResponseWriter, r *http.Request) error {
	ctx, err := m.groupListContext(r.Context(), "")
	if err != nil {
		return err
	}
	m.app.View(w, r, "@displays/groups.p2", ctx)
	return nil
}

func (m *module) groupCreate(w http.ResponseWriter, r *http.Request) error {
	name, err := webapp.FormString(r, "name")
	if err != nil {
		return err
	}
	if _, err := m.svc.CreateGroup(r.Context(), name); err != nil {
		if errors.Is(err, service.ErrInvalid) || errors.Is(err, service.ErrExists) {
			values, lerr := m.groupListContext(r.Context(), name)
			if lerr != nil {
				return lerr
			}
			return &webapp.Rejected{Template: "@displays/groups.p2", Values: values, Reasons: []string{err.Error()}}
		}
		return err
	}
	m.app.SeeOther(w, r, "/groups/")
	return nil
}

// groupEditContext is what a group's edit page renders with: the group, the
// name in the field, and its member displays.
func (m *module) groupEditContext(ctx context.Context, g *models.Group, name string) (webapp.Context, error) {
	members, err := m.svc.GroupMembers(ctx, g.ID)
	if err != nil {
		return nil, err
	}
	return webapp.Context{
		"group":   g,
		"name":    name,
		"members": members,
		"action":  "/groups/" + strconv.FormatUint(uint64(g.ID), 10) + "/edit",
		"delete":  "/groups/" + strconv.FormatUint(uint64(g.ID), 10) + "/delete",
	}, nil
}

func (m *module) loadGroup(r *http.Request) (*models.Group, error) {
	id, err := groupID(r)
	if err != nil {
		return nil, err
	}
	g, err := m.svc.GetGroup(r.Context(), id)
	if err != nil {
		return nil, notFound(err)
	}
	return g, nil
}

func (m *module) groupEditForm(w http.ResponseWriter, r *http.Request) error {
	g, err := m.loadGroup(r)
	if err != nil {
		return err
	}
	ctx, err := m.groupEditContext(r.Context(), g, g.Name)
	if err != nil {
		return err
	}
	m.app.View(w, r, "@displays/group.p2", ctx)
	return nil
}

func (m *module) rejectGroupEdit(ctx context.Context, g *models.Group, name string, cause error) error {
	values, err := m.groupEditContext(ctx, g, name)
	if err != nil {
		return err
	}
	return &webapp.Rejected{Template: "@displays/group.p2", Values: values, Reasons: []string{cause.Error()}}
}

func (m *module) groupRename(w http.ResponseWriter, r *http.Request) error {
	g, err := m.loadGroup(r)
	if err != nil {
		return err
	}
	name, err := webapp.FormString(r, "name")
	if err != nil {
		return err
	}
	if err := m.svc.RenameGroup(r.Context(), g.ID, name); err != nil {
		if errors.Is(err, service.ErrInvalid) || errors.Is(err, service.ErrExists) {
			return m.rejectGroupEdit(r.Context(), g, name, err)
		}
		return notFound(err)
	}
	m.app.SeeOther(w, r, "/groups/")
	return nil
}

func (m *module) groupDelete(w http.ResponseWriter, r *http.Request) error {
	g, err := m.loadGroup(r)
	if err != nil {
		return err
	}
	if err := m.svc.DeleteGroup(r.Context(), g.ID); err != nil {
		if errors.Is(err, service.ErrInUse) {
			return m.rejectGroupEdit(r.Context(), g, g.Name, err)
		}
		return notFound(err)
	}
	m.app.SeeOther(w, r, "/groups/")
	return nil
}
