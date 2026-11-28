package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/the-maldridge/playout/internal/controller/models"
	"github.com/the-maldridge/playout/internal/proto"
)

// MaxFadeMS bounds a transition's duration.
const MaxFadeMS = 10000

// ScopeInput is the desired state an operator sets on a scope.
type ScopeInput struct {
	Mode string // proto.ModePlaylist, ModePage, or ModeBlank

	PlaylistID uint // playlist mode

	PageURL      string // page mode
	PageNavigate bool   // page mode: full navigation instead of an iframe

	BlankAssetID uint // blank mode: image to show; 0 means black

	FadeMS int // 0 means proto.DefaultFadeMS
}

// SetScope stores the desired state for a scope and returns the new global
// state version.
//
// It validates everything a display would need: a playlist must exist, have
// items, and every item's asset must be ready; a page URL must be http(s); a
// blank image must be a ready image. A playlist's epoch is fixed now, so
// every display under the scope, including ones that connect later, plays it
// in step.
func (s *Service) SetScope(ctx context.Context, key string, in ScopeInput) (int64, error) {
	kind, name, err := ParseScopeKey(key)
	if err != nil {
		return 0, err
	}
	if in.FadeMS < 0 || in.FadeMS > MaxFadeMS {
		return 0, invalid("fade %dms must be between 0 and %dms", in.FadeMS, MaxFadeMS)
	}
	row := models.Scope{Key: key, Mode: in.Mode, FadeMS: in.FadeMS}

	var version int64
	err = s.tx(ctx, func(tx *gorm.DB) error {
		switch kind {
		case KindDisplay:
			ok, err := displayExists(tx, name)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("display %s: %w", name, ErrNotFound)
			}
		case KindGroup:
			var n int64
			if err := tx.Model(&models.Group{}).Where("id = ?", name).Count(&n).Error; err != nil {
				return err
			}
			if n == 0 {
				return fmt.Errorf("group %s: %w", name, ErrNotFound)
			}
		}

		switch in.Mode {
		case proto.ModePlaylist:
			if err := checkPlayable(tx, in.PlaylistID); err != nil {
				return err
			}
			id := in.PlaylistID
			row.PlaylistID = &id
			row.EpochMS = s.now().UnixMilli()
		case proto.ModePage:
			u := strings.TrimSpace(in.PageURL)
			if err := proto.ValidatePageURL(u); err != nil {
				return invalid("%v", err)
			}
			if len(u) > 2048 {
				return invalid("page url is longer than 2048 bytes")
			}
			row.PageURL, row.PageNavigate = u, in.PageNavigate
		case proto.ModeBlank:
			if in.BlankAssetID != 0 {
				var a models.Asset
				if err := tx.Where("id = ?", in.BlankAssetID).Take(&a).Error; err != nil {
					return notFound(err, fmt.Sprintf("asset %d", in.BlankAssetID))
				}
				if !a.Ready() || a.Kind != proto.KindImage {
					return invalid("blank asset %q must be a ready image", a.Name)
				}
				id := in.BlankAssetID
				row.BlankAssetID = &id
			}
		default:
			return invalid("unknown mode %q", in.Mode)
		}

		var err error
		if version, err = bump(tx); err != nil {
			return err
		}
		// The scope remembers when it was set, in the global version's
		// terms, so overlapping groups resolve to the most recent action.
		row.SetVersion = version
		return tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error
	})
	return version, err
}

// checkPlayable reports why a playlist cannot be played, if it cannot.
func checkPlayable(tx *gorm.DB, playlistID uint) error {
	if playlistID == 0 {
		return invalid("no playlist chosen")
	}
	d, err := loadPlaylist(tx, playlistID)
	if err != nil {
		return err
	}
	if len(d.Items) == 0 {
		return invalid("playlist %q has no items", d.Name)
	}
	for i, it := range d.Items {
		switch {
		case it.Asset.ID == 0:
			return invalid("playlist %q item %d refers to a missing asset", d.Name, i+1)
		case !it.Asset.Ready():
			return invalid("playlist %q item %d (%s) is %s, not ready", d.Name, i+1, it.Asset.Name, it.Asset.Status)
		}
	}
	return nil
}

// ClearScope removes a scope's stored state, so the next wider scope (or
// the built-in blank) takes over. It returns the global state version and
// whether anything was cleared; clearing an unset scope changes nothing and
// does not bump the version.
func (s *Service) ClearScope(ctx context.Context, key string) (int64, bool, error) {
	if _, _, err := ParseScopeKey(key); err != nil {
		return 0, false, err
	}
	var (
		version int64
		cleared bool
	)
	err := s.tx(ctx, func(tx *gorm.DB) error {
		res := tx.Where("scope_key = ?", key).Delete(&models.Scope{})
		if res.Error != nil {
			return res.Error
		}
		var err error
		if res.RowsAffected == 0 {
			version, err = currentVersion(tx)
			return err
		}
		cleared = true
		version, err = bump(tx)
		return err
	})
	return version, cleared, err
}

// GetScope returns a scope's stored state, or ErrNotFound when it is unset.
func (s *Service) GetScope(ctx context.Context, key string) (*models.Scope, error) {
	var sc models.Scope
	if err := s.db.WithContext(ctx).Where("scope_key = ?", key).Take(&sc).Error; err != nil {
		return nil, notFound(err, "scope "+key)
	}
	return &sc, nil
}

// ListScopes returns every set scope ordered by key.
func (s *Service) ListScopes(ctx context.Context) ([]models.Scope, error) {
	var out []models.Scope
	err := s.db.WithContext(ctx).Order("scope_key").Find(&out).Error
	return out, err
}

// Targets returns the IDs of the displays a scope applies to (whether or
// not a narrower scope currently overrides it), sorted. These are the
// displays to push to after the scope changes.
func (s *Service) Targets(ctx context.Context, key string) ([]string, error) {
	kind, name, err := ParseScopeKey(key)
	if err != nil {
		return nil, err
	}
	q := s.db.WithContext(ctx).Model(&models.Display{}).Order("id")
	switch kind {
	case KindGroup:
		q = q.Where("id IN (?)", s.db.Model(&models.GroupMember{}).Select("display_id").Where("group_id = ?", name))
	case KindDisplay:
		q = q.Where("id = ?", name)
	}
	var ids []string
	err = q.Pluck("id", &ids).Error
	return ids, err
}

// BuiltinBlank is the state of a display no scope covers: black.
func BuiltinBlank(version int64) proto.State {
	return proto.State{Version: version, Mode: proto.ModeBlank, FadeMS: proto.DefaultFadeMS}
}

// Effective resolves what a display should show:
//
//  1. its display scope, if set;
//  2. else, of the scopes set on the groups it belongs to, the one set most
//     recently (highest SetVersion), so overlapping groups are
//     most-recent-action-wins;
//  3. else the all scope;
//  4. else the built-in blank.
//
// The Version is the current global state version.
func (s *Service) Effective(ctx context.Context, displayID string) (proto.State, error) {
	var st proto.State
	err := s.tx(ctx, func(tx *gorm.DB) error {
		var d models.Display
		if err := tx.Where("id = ?", displayID).Take(&d).Error; err != nil {
			return notFound(err, "display "+displayID)
		}
		groups, err := groupIDsOf(tx, d.ID)
		if err != nil {
			return err
		}
		keys := []string{DisplayScope(d.ID), ScopeAll}
		for _, g := range groups {
			keys = append(keys, GroupScope(g))
		}

		var scopes []models.Scope
		if err := tx.Where("scope_key IN ?", keys).Find(&scopes).Error; err != nil {
			return err
		}
		version, err := currentVersion(tx)
		if err != nil {
			return err
		}
		if sc, ok := winner(scopes, DisplayScope(d.ID)); ok {
			st, err = s.build(tx, sc, version)
			return err
		}
		st = BuiltinBlank(version)
		return nil
	})
	return st, err
}

// winner picks the scope that applies to a display from the scopes set on
// its keys: the display scope, else the most recently set group scope, else
// the all scope.
func winner(scopes []models.Scope, displayKey string) (models.Scope, bool) {
	var group, all *models.Scope
	for i := range scopes {
		sc := &scopes[i]
		switch {
		case sc.Key == displayKey:
			return *sc, true
		case sc.Key == ScopeAll:
			all = sc
		case group == nil || sc.SetVersion > group.SetVersion ||
			// Equal versions only arise from rows written before
			// SetVersion existed; break the tie deterministically.
			(sc.SetVersion == group.SetVersion && sc.Key > group.Key):
			group = sc
		}
	}
	if group != nil {
		return *group, true
	}
	if all != nil {
		return *all, true
	}
	return models.Scope{}, false
}

// build turns a stored scope into the State a display receives.
//
// SetScope and the playlist editors refuse every edit that would make a
// stored scope unplayable, so the fallbacks here are for states reached some
// other way (a row edited by hand, an asset deleted out from under a scope).
// They show black rather than an error, and log why.
func (s *Service) build(tx *gorm.DB, sc models.Scope, version int64) (proto.State, error) {
	st := proto.State{Version: version, Mode: sc.Mode, FadeMS: sc.FadeMS}
	st.FadeMS = st.Fade()
	degrade := func(reason error) (proto.State, error) {
		s.log.Warn("scope state cannot be shown; showing black", "scope", sc.Key, "reason", reason)
		return proto.State{Version: version, Mode: proto.ModeBlank, FadeMS: st.FadeMS}, nil
	}

	switch sc.Mode {
	case proto.ModePlaylist:
		if sc.PlaylistID == nil {
			return degrade(errors.New("playlist scope without a playlist"))
		}
		d, err := loadPlaylist(tx, *sc.PlaylistID)
		if errors.Is(err, ErrNotFound) {
			return degrade(err)
		}
		if err != nil {
			return proto.State{}, err
		}
		pl := &proto.Playlist{EpochMS: sc.EpochMS, Items: make([]proto.Item, 0, len(d.Items))}
		seen := make(map[uint]bool, len(d.Items))
		for _, it := range d.Items {
			if !it.Asset.Ready() {
				return degrade(fmt.Errorf("item %d asset %d is not ready", it.ID, it.AssetID))
			}
			pl.Items = append(pl.Items, proto.Item{AssetID: *it.Asset.SHA256, DurMS: it.DurMS, Fit: it.Fit})
			if !seen[it.Asset.ID] {
				seen[it.Asset.ID] = true
				pl.Assets = append(pl.Assets, toProtoAsset(it.Asset))
			}
		}
		st.Playlist = pl
	case proto.ModePage:
		st.Page = &proto.Page{URL: sc.PageURL, Navigate: sc.PageNavigate}
	case proto.ModeBlank:
		if sc.BlankAssetID != nil {
			var a models.Asset
			err := tx.Where("id = ?", *sc.BlankAssetID).Take(&a).Error
			switch {
			case err == nil && a.Ready() && a.Kind == proto.KindImage:
				pa := toProtoAsset(a)
				st.BlankAsset = &pa
			case err == nil || errors.Is(err, gorm.ErrRecordNotFound):
				s.log.Warn("blank image unavailable; showing black", "scope", sc.Key, "asset", *sc.BlankAssetID)
			default:
				return proto.State{}, err
			}
		}
	}
	if err := st.Validate(); err != nil {
		return degrade(err)
	}
	return st, nil
}
