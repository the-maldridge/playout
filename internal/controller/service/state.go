package service

import (
	"context"
	"errors"
	"fmt"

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

	PageID uint // page mode: a saved page

	BlankAssetID uint // blank mode: image to show; 0 means the fallback graphic
	BlankBlack   bool // blank mode: black, rather than the fallback graphic

	FadeMS int // 0 means proto.DefaultFadeMS
}

// Layers a scope can be set on.
const (
	LayerContent      = proto.LayerContent
	LayerIntervention = proto.LayerIntervention
)

func checkLayer(layer string) error {
	if layer != LayerContent && layer != LayerIntervention {
		return invalid("unknown layer %q", layer)
	}
	return nil
}

// SetScope stores the desired state for one layer of a scope and returns
// the new global state version.
//
// Content is a playlist or a page; an intervention may also be blank. It
// validates everything a display would need: a playlist must exist, have
// items, and every item's asset must be ready; a page must be saved; a blank
// image must be a ready image. A playlist's epoch is fixed now, so
// every display under the scope, including ones that connect later, plays it
// in step.
func (s *Service) SetScope(ctx context.Context, key, layer string, in ScopeInput) (int64, error) {
	kind, name, err := ParseScopeKey(key)
	if err != nil {
		return 0, err
	}
	if err := checkLayer(layer); err != nil {
		return 0, err
	}
	if layer == LayerContent && in.Mode == proto.ModeBlank {
		return 0, invalid("content is a playlist or a page; blank is an intervention (with nothing set, a display shows the fallback graphic)")
	}
	if in.FadeMS < 0 || in.FadeMS > MaxFadeMS {
		return 0, invalid("fade %dms must be between 0 and %dms", in.FadeMS, MaxFadeMS)
	}
	row := models.Scope{Key: key, Layer: layer, Mode: in.Mode, FadeMS: in.FadeMS}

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
			if in.PageID == 0 {
				return invalid("no page chosen")
			}
			var n int64
			if err := tx.Model(&models.Page{}).Where("id = ?", in.PageID).Count(&n).Error; err != nil {
				return err
			}
			if n == 0 {
				return fmt.Errorf("page %d: %w", in.PageID, ErrNotFound)
			}
			id := in.PageID
			row.PageID = &id
		case proto.ModeBlank:
			if in.BlankBlack && in.BlankAssetID != 0 {
				return invalid("a blank is black or shows an image, not both")
			}
			row.BlankBlack = in.BlankBlack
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

// ClearScope removes one layer of a scope's stored state, so what is under
// it (the content, a wider scope, or the fallback) shows. It returns the
// global state version and whether anything was cleared; clearing an unset
// layer changes nothing and does not bump the version.
func (s *Service) ClearScope(ctx context.Context, key, layer string) (int64, bool, error) {
	if _, _, err := ParseScopeKey(key); err != nil {
		return 0, false, err
	}
	if err := checkLayer(layer); err != nil {
		return 0, false, err
	}
	var (
		version int64
		cleared bool
	)
	err := s.tx(ctx, func(tx *gorm.DB) error {
		res := tx.Where("scope_key = ? AND layer = ?", key, layer).Delete(&models.Scope{})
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

// GetScope returns one layer of a scope's stored state, or ErrNotFound
// when it is unset.
func (s *Service) GetScope(ctx context.Context, key, layer string) (*models.Scope, error) {
	var sc models.Scope
	if err := s.db.WithContext(ctx).Where("scope_key = ? AND layer = ?", key, layer).Take(&sc).Error; err != nil {
		return nil, notFound(err, "scope "+key+" "+layer)
	}
	return &sc, nil
}

// ListScopes returns every set scope layer ordered by key, content first.
func (s *Service) ListScopes(ctx context.Context) ([]models.Scope, error) {
	var out []models.Scope
	err := s.db.WithContext(ctx).Order("scope_key, layer").Find(&out).Error
	return out, err
}

// SetFallback sets the organization's fallback graphic, a ready image, or
// black when assetID is 0. Every display's state carries it, so it bumps
// the version; push to every display afterwards.
func (s *Service) SetFallback(ctx context.Context, assetID uint) (int64, error) {
	var version int64
	err := s.tx(ctx, func(tx *gorm.DB) error {
		var id *uint
		if assetID != 0 {
			var a models.Asset
			if err := tx.Where("id = ?", assetID).Take(&a).Error; err != nil {
				return notFound(err, fmt.Sprintf("asset %d", assetID))
			}
			if !a.Ready() || a.Kind != proto.KindImage {
				return invalid("the fallback graphic %q must be a ready image", a.Name)
			}
			id = &assetID
		}
		if err := tx.Model(&models.Meta{}).Where("id = ?", models.MetaID).Update("fallback_asset_id", id).Error; err != nil {
			return err
		}
		var err error
		version, err = bump(tx)
		return err
	})
	return version, err
}

// Fallback returns the fallback graphic's asset, or nil for black.
func (s *Service) Fallback(ctx context.Context) (*models.Asset, error) {
	var out *models.Asset
	err := s.tx(ctx, func(tx *gorm.DB) error {
		a, err := fallbackAsset(tx)
		out = a
		return err
	})
	return out, err
}

func fallbackAsset(tx *gorm.DB) (*models.Asset, error) {
	var m models.Meta
	if err := tx.Where("id = ?", models.MetaID).Take(&m).Error; err != nil {
		return nil, fmt.Errorf("read meta: %w", err)
	}
	if m.FallbackAssetID == nil {
		return nil, nil
	}
	var a models.Asset
	err := tx.Where("id = ?", *m.FallbackAssetID).Take(&a).Error
	if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && (!a.Ready() || a.Kind != proto.KindImage)) {
		return nil, nil // deletion is refused while set; treat anything else as black
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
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

// FallbackState is the state of a display nothing is set for: blank,
// showing the fallback graphic (nil for black).
func FallbackState(version int64, fallback *proto.Asset) proto.State {
	return proto.State{
		Version: version, Mode: proto.ModeBlank, FadeMS: proto.DefaultFadeMS,
		Layer: proto.LayerFallback, BlankAsset: fallback, Fallback: fallback,
	}
}

// Effective resolves what a display should show. Any intervention that
// applies to the display beats any content, however narrow the content:
//
//  1. the winning intervention, if any, carrying the winning content (if
//     any) as what it covers;
//  2. else the winning content;
//  3. else the fallback state.
//
// Within a layer, the winner is the display's own scope, else, of the
// display's groups' scopes, the one set most recently (highest SetVersion),
// so overlapping groups are most-recent-action-wins, else the all scope.
//
// Every state carries the fallback graphic, and its Version is the current
// global state version.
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
		fa, err := fallbackAsset(tx)
		if err != nil {
			return err
		}
		var fallback *proto.Asset
		if fa != nil {
			p := toProtoAsset(*fa)
			fallback = &p
		}

		var content, intervention []models.Scope
		for _, sc := range scopes {
			if sc.Layer == LayerIntervention {
				intervention = append(intervention, sc)
			} else {
				content = append(content, sc)
			}
		}
		var covered *proto.State
		if sc, ok := winner(content, DisplayScope(d.ID)); ok {
			c, err := s.build(tx, sc, fallback)
			if err != nil {
				return err
			}
			if c.Layer == proto.LayerContent {
				covered = &c
			}
		}
		var over *proto.State
		if sc, ok := winner(intervention, DisplayScope(d.ID)); ok {
			o, err := s.build(tx, sc, fallback)
			if err != nil {
				return err
			}
			// An intervention that cannot be shown leaves the content.
			if o.Layer == proto.LayerIntervention {
				over = &o
			}
		}
		switch {
		case over != nil:
			st = *over
			st.Content = covered
		case covered != nil:
			st = *covered
		default:
			st = FallbackState(0, fallback)
		}
		st.Version, st.Fallback = version, fallback
		return nil
	})
	return st, err
}

// winner picks the scope that applies to a display from one layer's scopes
// set on its keys: the display scope, else the most recently set group
// scope, else the all scope.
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

// build turns one stored scope layer into what it shows, with no Version,
// Content, or Fallback (Effective adds those).
//
// SetScope and the playlist editors refuse every edit that would make a
// stored scope unplayable, so the degraded result here is for states reached
// some other way (a row edited by hand, an asset deleted out from under a
// scope): the fallback state, logged, rather than an error.
func (s *Service) build(tx *gorm.DB, sc models.Scope, fallback *proto.Asset) (proto.State, error) {
	st := proto.State{Mode: sc.Mode, FadeMS: sc.FadeMS, Layer: sc.Layer}
	st.FadeMS = st.Fade()
	degrade := func(reason error) (proto.State, error) {
		s.log.Warn("scope state cannot be shown; showing the fallback", "scope", sc.Key, "layer", sc.Layer, "reason", reason)
		fs := FallbackState(0, fallback)
		fs.FadeMS = st.FadeMS
		return fs, nil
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
		if sc.PageID == nil {
			return degrade(errors.New("page scope without a page"))
		}
		var p models.Page
		err := tx.Where("id = ?", *sc.PageID).Take(&p).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return degrade(fmt.Errorf("page %d: %w", *sc.PageID, ErrNotFound))
		}
		if err != nil {
			return proto.State{}, err
		}
		st.Page = &proto.Page{URL: p.URL, Navigate: p.Navigate}
	case proto.ModeBlank:
		if sc.BlankAssetID != nil {
			var a models.Asset
			err := tx.Where("id = ?", *sc.BlankAssetID).Take(&a).Error
			switch {
			case err == nil && a.Ready() && a.Kind == proto.KindImage:
				pa := toProtoAsset(a)
				st.BlankAsset = &pa
			case err == nil || errors.Is(err, gorm.ErrRecordNotFound):
				s.log.Warn("blank image unavailable; showing the fallback", "scope", sc.Key, "asset", *sc.BlankAssetID)
				st.BlankAsset = fallback
			default:
				return proto.State{}, err
			}
		} else if !sc.BlankBlack {
			st.BlankAsset = fallback
		}
	}
	if err := st.Validate(); err != nil {
		return degrade(err)
	}
	return st, nil
}
