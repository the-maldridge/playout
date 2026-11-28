// Package state is the module that owns the controller's domain service.
// Every feature module depends on it and receives the same *service.Service,
// so there is one instance per application.
package state

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/the-maldridge/webapp"

	"github.com/the-maldridge/playout/internal/controller/service"
)

// Name is the module name other modules list in Dependencies.
const Name = "state"

// Module describes the state module. It is required: nothing in the
// controller works without it.
func Module() webapp.ModuleInfo {
	return webapp.ModuleInfo{
		Name:     Name,
		Required: true,
		Factory: func(s *webapp.Scope) (any, error) {
			if s.DB() == nil {
				return nil, fmt.Errorf("%s: no database", Name)
			}
			return service.New(context.Background(), s.DB().DB, service.WithLogger(slog.Default()))
		},
	}
}

// From returns the service from a dependent module's scope.
func From(s *webapp.Scope) (*service.Service, error) {
	v, err := s.MustDependency(Name)
	if err != nil {
		return nil, err
	}
	svc, ok := v.(*service.Service)
	if !ok {
		return nil, fmt.Errorf("%s: module value is %T, not *service.Service", Name, v)
	}
	return svc, nil
}
