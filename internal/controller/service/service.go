// Package service is the controller's domain logic: displays, assets,
// playlists, scopes, and resolving what each display should show. It has no
// HTTP in it and talks to the database through gorm only, so it is tested
// directly against a temporary SQLite database.
package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/the-maldridge/playout/internal/controller/models"
)

// Errors callers branch on. Wrapped errors carry the detail.
var (
	// ErrNotFound reports that a referenced row does not exist.
	ErrNotFound = errors.New("not found")
	// ErrInvalid reports input that cannot be stored or applied.
	ErrInvalid = errors.New("invalid")
	// ErrExists reports a create that collides with an existing row.
	ErrExists = errors.New("already exists")
	// ErrInUse reports a delete or edit refused because something
	// active depends on the row.
	ErrInUse = errors.New("in use")
	// ErrClaimed reports a display that may not be provisioned.
	ErrClaimed = errors.New("not available for provisioning")
)

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// Service is the domain layer over a database handle.
type Service struct {
	db  *gorm.DB
	now func() time.Time
	log *slog.Logger
}

// Option configures a Service.
type Option func(*Service)

// WithClock replaces the wall clock, for tests.
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// WithLogger sets the logger. The default is slog.Default().
func WithLogger(l *slog.Logger) Option { return func(s *Service) { s.log = l } }

// New returns a Service over d, whose schema must already include
// models.All(). It makes sure the Meta row exists.
func New(ctx context.Context, d *gorm.DB, opts ...Option) (*Service, error) {
	if d == nil {
		return nil, errors.New("service: nil database")
	}
	s := &Service{db: d, now: time.Now, log: slog.Default()}
	for _, o := range opts {
		o(s)
	}
	meta := models.Meta{ID: models.MetaID}
	err := d.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&meta).Error
	if err != nil {
		return nil, fmt.Errorf("service: seed meta: %w", err)
	}
	return s, nil
}

// tx runs fn in a transaction bound to ctx.
func (s *Service) tx(ctx context.Context, fn func(tx *gorm.DB) error) error {
	return s.db.WithContext(ctx).Transaction(fn)
}

// bump increments the global state version inside tx and returns the new
// value. Every write that can change a display's effective state calls it in
// the same transaction as the write.
func bump(tx *gorm.DB) (int64, error) {
	res := tx.Model(&models.Meta{}).Where("id = ?", models.MetaID).
		Update("state_version", gorm.Expr("state_version + 1"))
	if res.Error != nil {
		return 0, fmt.Errorf("bump state version: %w", res.Error)
	}
	if res.RowsAffected != 1 {
		return 0, errors.New("bump state version: meta row missing")
	}
	return currentVersion(tx)
}

func currentVersion(tx *gorm.DB) (int64, error) {
	var m models.Meta
	if err := tx.Where("id = ?", models.MetaID).Take(&m).Error; err != nil {
		return 0, fmt.Errorf("read state version: %w", err)
	}
	return m.StateVersion, nil
}

// StateVersion returns the current global state version.
func (s *Service) StateVersion(ctx context.Context) (int64, error) {
	return currentVersion(s.db.WithContext(ctx))
}

// notFound maps gorm's missing-row error to ErrNotFound.
func notFound(err error, what string) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("%s: %w", what, ErrNotFound)
	}
	return err
}

// slugRE is the shape of display IDs: lower-case letters,
// digits, and hyphens, starting with a letter or digit, at most 63
// characters.
var slugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// NormalizeDisplayID trims and lower-cases a display ID and checks its
// shape. Identities are normalized the same way by the auth layer, so the
// stored ID is the one an authenticated display presents.
func NormalizeDisplayID(id string) (string, error) {
	id = strings.ToLower(strings.TrimSpace(id))
	if !slugRE.MatchString(id) {
		return "", invalid("display id %q must be 1-63 lower-case letters, digits, or hyphens, starting with a letter or digit", id)
	}
	return id, nil
}

// Scope keys.
const (
	ScopeAll           = "all"
	scopeGroupPrefix   = "group:"
	scopeDisplayPrefix = "display:"
)

// GroupScope returns the scope key for a group.
func GroupScope(groupID uint) string {
	return scopeGroupPrefix + strconv.FormatUint(uint64(groupID), 10)
}

// DisplayScope returns the scope key for a display.
func DisplayScope(id string) string { return scopeDisplayPrefix + id }

// ScopeKind classifies a scope key.
type ScopeKind int

// Scope kinds, from widest to narrowest.
const (
	KindAll ScopeKind = iota
	KindGroup
	KindDisplay
)

// ParseScopeKey validates a scope key and returns its kind and the group ID
// (decimal) or display ID it names (empty for "all").
func ParseScopeKey(key string) (ScopeKind, string, error) {
	switch {
	case key == ScopeAll:
		return KindAll, "", nil
	case strings.HasPrefix(key, scopeGroupPrefix):
		g := strings.TrimPrefix(key, scopeGroupPrefix)
		if _, err := parseGroupID(g); err != nil {
			return 0, "", invalid("scope %q names an invalid group", key)
		}
		return KindGroup, g, nil
	case strings.HasPrefix(key, scopeDisplayPrefix):
		id := strings.TrimPrefix(key, scopeDisplayPrefix)
		if !slugRE.MatchString(id) {
			return 0, "", invalid("scope %q names an invalid display", key)
		}
		return KindDisplay, id, nil
	default:
		return 0, "", invalid("unknown scope %q", key)
	}
}

// parseGroupID reads the canonical decimal form of a group ID: no sign, no
// leading zeros, not zero. One spelling per group keeps scope keys unique.
func parseGroupID(s string) (uint, error) {
	if s == "" || s[0] == '0' || s[0] == '+' {
		return 0, invalid("group id %q", s)
	}
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return 0, invalid("group id %q", s)
	}
	return uint(n), nil
}
