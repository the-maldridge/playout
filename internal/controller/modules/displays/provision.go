package displays

// Provisioning lets an installer create a display and collect its token
// without an operator's session. It holds one long-lived bearer token, for
// the identity "provisioner", that can do nothing else.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/the-maldridge/webapp"
	"github.com/the-maldridge/webapp/auth"

	"github.com/the-maldridge/playout/internal/controller/service"
)

// ProvisionIdentity is the authentication identity of the provisioning
// token.
const ProvisionIdentity = "provisioner"

// PermProvision is held by the provisioning identity while it has a token.
var PermProvision = auth.P("displays", "provision")

type provisionRequest struct {
	DisplayID string `json:"display_id"`
	Name      string `json:"name"`
}

// provision creates or claims a display and returns a new token for it,
// revoking any it had.
func (m *module) provision(w http.ResponseWriter, r *http.Request) error {
	a, err := m.auth()
	if err != nil {
		return err
	}
	// As with DisplayID, the guard alone admits administrators.
	if info := a.Info(r); info.Via != auth.ViaToken || info.User.Identity != ProvisionIdentity {
		http.Error(w, "request does not carry the provisioning token", http.StatusForbidden)
		return nil
	}
	var req provisionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "the body must be a JSON object with display_id", http.StatusBadRequest)
		return nil
	}
	d, created, err := m.svc.ProvisionDisplay(r.Context(), req.DisplayID, req.Name)
	switch {
	case errors.Is(err, service.ErrInvalid):
		http.Error(w, err.Error(), http.StatusBadRequest)
		return nil
	case errors.Is(err, service.ErrClaimed):
		http.Error(w, err.Error(), http.StatusConflict)
		return nil
	case err != nil:
		return err
	}
	token, err := replaceToken(r.Context(), a, d.ID)
	if err != nil {
		if created {
			return m.undoCreate(r.Context(), d.ID, err)
		}
		return err
	}
	m.live.Revoke(d.ID)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	return json.NewEncoder(w).Encode(map[string]string{"display_id": d.ID, "token": token})
}

// replaceToken grants an enabled display play, revokes its tokens, and
// issues a new one.
func replaceToken(ctx context.Context, a *auth.Service, id string) (string, error) {
	if err := setEnabled(ctx, a, id, true); err != nil {
		return "", err
	}
	if err := revokeTokens(ctx, a, id); err != nil {
		return "", err
	}
	return issueToken(ctx, a, id)
}

// provisionToken returns the live provisioning token, nil if there is none.
func provisionToken(ctx context.Context, a *auth.Service) (*auth.APIToken, error) {
	toks, err := a.ListTokens(ctx, ProvisionIdentity)
	if err != nil {
		return nil, err
	}
	for i := range toks {
		if !toks[i].Disabled {
			return &toks[i], nil
		}
	}
	return nil, nil
}

func revokeProvisioning(ctx context.Context, a *auth.Service) error {
	toks, err := a.ListTokens(ctx, ProvisionIdentity)
	if err != nil {
		return err
	}
	for _, t := range toks {
		if t.Disabled {
			continue
		}
		if err := a.RevokeToken(ctx, t.ID); err != nil {
			return fmt.Errorf("revoke provisioning token %d: %w", t.ID, err)
		}
	}
	return a.Revoke(ctx, ProvisionIdentity, PermProvision.String())
}

// provisionCreate replaces the provisioning token and shows the new one.
func (m *module) provisionCreate(w http.ResponseWriter, r *http.Request) error {
	a, err := m.auth()
	if err != nil {
		return err
	}
	if err := revokeProvisioning(r.Context(), a); err != nil {
		return err
	}
	if err := a.Grant(r.Context(), ProvisionIdentity, PermProvision.String()); err != nil {
		return err
	}
	res, err := a.NewToken(r.Context(), ProvisionIdentity, "provisioning", 0)
	if err != nil {
		return fmt.Errorf("issue provisioning token: %w", err)
	}
	w.Header().Set("Cache-Control", "no-store")
	m.app.View(w, r, "@displays/provision.p2", webapp.Context{"token": res.Token})
	return nil
}

func (m *module) provisionRevoke(w http.ResponseWriter, r *http.Request) error {
	a, err := m.auth()
	if err != nil {
		return err
	}
	if err := revokeProvisioning(r.Context(), a); err != nil {
		return err
	}
	m.app.SeeOther(w, r, "/displays/")
	return nil
}
