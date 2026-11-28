package service

import (
	"context"
	"fmt"
	"strings"

	"gorm.io/gorm"

	"github.com/the-maldridge/playout/internal/controller/models"
	"github.com/the-maldridge/playout/internal/proto"
)

// DefaultImageDurMS is an image item's on-screen time when none is given.
const DefaultImageDurMS = 8000

// MaxItemDurMS bounds an item's on-screen time (24 hours).
const MaxItemDurMS = 24 * 60 * 60 * 1000

// PlaylistDetail is a playlist with its items in order.
type PlaylistDetail struct {
	models.Playlist
	Items []ItemDetail
}

// ItemDetail is a playlist item with its asset.
type ItemDetail struct {
	models.PlaylistItem
	Asset models.Asset
}

func normalizePlaylistName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", invalid("a playlist needs a name")
	}
	if len(name) > 255 {
		return "", invalid("playlist name is longer than 255 bytes")
	}
	return name, nil
}

func nameTaken(tx *gorm.DB, name string, except uint) (bool, error) {
	var n int64
	err := tx.Model(&models.Playlist{}).Where("name = ? AND id <> ?", name, except).Count(&n).Error
	return n > 0, err
}

// CreatePlaylist stores a new, empty playlist.
func (s *Service) CreatePlaylist(ctx context.Context, name string) (*models.Playlist, error) {
	name, err := normalizePlaylistName(name)
	if err != nil {
		return nil, err
	}
	p := &models.Playlist{Name: name}
	err = s.tx(ctx, func(tx *gorm.DB) error {
		if taken, err := nameTaken(tx, name, 0); err != nil || taken {
			if err == nil {
				err = fmt.Errorf("playlist %q: %w", name, ErrExists)
			}
			return err
		}
		return tx.Create(p).Error
	})
	if err != nil {
		return nil, err
	}
	return p, nil
}

// RenamePlaylist changes a playlist's name. Names are not part of any
// display's state, so this does not bump the state version.
func (s *Service) RenamePlaylist(ctx context.Context, id uint, name string) error {
	name, err := normalizePlaylistName(name)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *gorm.DB) error {
		if taken, err := nameTaken(tx, name, id); err != nil || taken {
			if err == nil {
				err = fmt.Errorf("playlist %q: %w", name, ErrExists)
			}
			return err
		}
		res := tx.Model(&models.Playlist{}).Where("id = ?", id).Update("name", name)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("playlist %d: %w", id, ErrNotFound)
		}
		return nil
	})
}

// playlistInUse counts the scopes playing a playlist.
func playlistInUse(tx *gorm.DB, id uint) (int64, error) {
	var n int64
	err := tx.Model(&models.Scope{}).
		Where("mode = ? AND playlist_id = ?", proto.ModePlaylist, id).Count(&n).Error
	return n, err
}

// DeletePlaylist removes a playlist and its items. It is refused with
// ErrInUse while any scope is playing it.
func (s *Service) DeletePlaylist(ctx context.Context, id uint) error {
	return s.tx(ctx, func(tx *gorm.DB) error {
		n, err := playlistInUse(tx, id)
		if err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("playlist %d is playing on %d scope(s): %w", id, n, ErrInUse)
		}
		if err := tx.Where("playlist_id = ?", id).Delete(&models.PlaylistItem{}).Error; err != nil {
			return err
		}
		res := tx.Where("id = ?", id).Delete(&models.Playlist{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("playlist %d: %w", id, ErrNotFound)
		}
		return nil
	})
}

// PlaylistScopes returns the keys of the scopes playing a playlist, so a
// change to it can be pushed to the displays they cover.
func (s *Service) PlaylistScopes(ctx context.Context, id uint) ([]string, error) {
	var keys []string
	err := s.db.WithContext(ctx).Model(&models.Scope{}).
		Where("mode = ? AND playlist_id = ?", proto.ModePlaylist, id).
		Distinct("scope_key").Order("scope_key").Pluck("scope_key", &keys).Error
	return keys, err
}

// ListPlaylists returns every playlist ordered by name.
func (s *Service) ListPlaylists(ctx context.Context) ([]models.Playlist, error) {
	var out []models.Playlist
	err := s.db.WithContext(ctx).Order("name").Find(&out).Error
	return out, err
}

// GetPlaylist returns a playlist with its items, in order, and their assets.
func (s *Service) GetPlaylist(ctx context.Context, id uint) (*PlaylistDetail, error) {
	var d *PlaylistDetail
	err := s.tx(ctx, func(tx *gorm.DB) error {
		var err error
		d, err = loadPlaylist(tx, id)
		return err
	})
	return d, err
}

func loadPlaylist(tx *gorm.DB, id uint) (*PlaylistDetail, error) {
	var p models.Playlist
	if err := tx.Where("id = ?", id).Take(&p).Error; err != nil {
		return nil, notFound(err, fmt.Sprintf("playlist %d", id))
	}
	var items []models.PlaylistItem
	if err := tx.Where("playlist_id = ?", id).Order("sort_order, id").Find(&items).Error; err != nil {
		return nil, err
	}
	ids := make([]uint, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.AssetID)
	}
	var assets []models.Asset
	if len(ids) > 0 {
		if err := tx.Where("id IN ?", ids).Find(&assets).Error; err != nil {
			return nil, err
		}
	}
	byID := make(map[uint]models.Asset, len(assets))
	for _, a := range assets {
		byID[a.ID] = a
	}
	d := &PlaylistDetail{Playlist: p, Items: make([]ItemDetail, 0, len(items))}
	for _, it := range items {
		// A missing asset leaves a zero Asset, which is not Ready.
		d.Items = append(d.Items, ItemDetail{PlaylistItem: it, Asset: byID[it.AssetID]})
	}
	return d, nil
}

func validateItem(durMS int64, fit string) error {
	if durMS < proto.MinItemDurMS || durMS > MaxItemDurMS {
		return invalid("duration %dms must be between %dms and %dms", durMS, proto.MinItemDurMS, MaxItemDurMS)
	}
	if fit != proto.FitCover && fit != proto.FitContain {
		return invalid("fit %q must be %q or %q", fit, proto.FitCover, proto.FitContain)
	}
	return nil
}

// AddItem appends a ready asset to a playlist. A zero durMS means the
// default: DefaultImageDurMS for images, the video's own length for videos.
// An empty fit means cover.
func (s *Service) AddItem(ctx context.Context, playlistID, assetID uint, durMS int64, fit string) (*models.PlaylistItem, error) {
	if fit == "" {
		fit = proto.FitCover
	}
	var item models.PlaylistItem
	err := s.tx(ctx, func(tx *gorm.DB) error {
		var p models.Playlist
		if err := tx.Where("id = ?", playlistID).Take(&p).Error; err != nil {
			return notFound(err, fmt.Sprintf("playlist %d", playlistID))
		}
		var a models.Asset
		if err := tx.Where("id = ?", assetID).Take(&a).Error; err != nil {
			return notFound(err, fmt.Sprintf("asset %d", assetID))
		}
		if !a.Ready() {
			return invalid("asset %q is %s, not ready", a.Name, a.Status)
		}
		if durMS == 0 {
			durMS = DefaultImageDurMS
			if a.Kind == proto.KindVideo && a.DurMS > 0 {
				durMS = max(a.DurMS, proto.MinItemDurMS)
			}
		}
		if err := validateItem(durMS, fit); err != nil {
			return err
		}
		var next struct{ N *int }
		if err := tx.Model(&models.PlaylistItem{}).Select("MAX(sort_order) AS n").
			Where("playlist_id = ?", playlistID).Scan(&next).Error; err != nil {
			return err
		}
		pos := 0
		if next.N != nil {
			pos = *next.N + 1
		}
		item = models.PlaylistItem{PlaylistID: playlistID, Position: pos, AssetID: assetID, DurMS: durMS, Fit: fit}
		if err := tx.Create(&item).Error; err != nil {
			return err
		}
		_, err := bump(tx)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &item, nil
}

// UpdateItem changes an item's duration and fit.
func (s *Service) UpdateItem(ctx context.Context, itemID uint, durMS int64, fit string) error {
	if err := validateItem(durMS, fit); err != nil {
		return err
	}
	return s.tx(ctx, func(tx *gorm.DB) error {
		res := tx.Model(&models.PlaylistItem{}).Where("id = ?", itemID).
			Updates(map[string]any{"dur_ms": durMS, "fit": fit})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("item %d: %w", itemID, ErrNotFound)
		}
		_, err := bump(tx)
		return err
	})
}

// RemoveItem deletes an item and closes the gap in the order. Removing the
// last item of a playlist that a scope is playing is refused with ErrInUse,
// since an empty playlist cannot be shown.
func (s *Service) RemoveItem(ctx context.Context, itemID uint) error {
	return s.tx(ctx, func(tx *gorm.DB) error {
		var it models.PlaylistItem
		if err := tx.Where("id = ?", itemID).Take(&it).Error; err != nil {
			return notFound(err, fmt.Sprintf("item %d", itemID))
		}
		var count int64
		if err := tx.Model(&models.PlaylistItem{}).Where("playlist_id = ?", it.PlaylistID).Count(&count).Error; err != nil {
			return err
		}
		if count == 1 {
			n, err := playlistInUse(tx, it.PlaylistID)
			if err != nil {
				return err
			}
			if n > 0 {
				return fmt.Errorf("the last item of a playlist playing on %d scope(s) cannot be removed: %w", n, ErrInUse)
			}
		}
		if err := tx.Delete(&it).Error; err != nil {
			return err
		}
		if err := renumber(tx, it.PlaylistID); err != nil {
			return err
		}
		_, err := bump(tx)
		return err
	})
}

// MoveItem moves an item one place earlier (delta < 0) or later
// (delta > 0). Moving past either end is a no-op.
func (s *Service) MoveItem(ctx context.Context, itemID uint, delta int) error {
	if delta == 0 {
		return nil
	}
	return s.tx(ctx, func(tx *gorm.DB) error {
		var it models.PlaylistItem
		if err := tx.Where("id = ?", itemID).Take(&it).Error; err != nil {
			return notFound(err, fmt.Sprintf("item %d", itemID))
		}
		var items []models.PlaylistItem
		if err := tx.Where("playlist_id = ?", it.PlaylistID).Order("sort_order, id").Find(&items).Error; err != nil {
			return err
		}
		i := -1
		for k := range items {
			if items[k].ID == itemID {
				i = k
			}
		}
		j := i + 1
		if delta < 0 {
			j = i - 1
		}
		if i < 0 || j < 0 || j >= len(items) {
			return nil
		}
		items[i], items[j] = items[j], items[i]
		for k := range items {
			if err := tx.Model(&models.PlaylistItem{}).Where("id = ?", items[k].ID).
				Update("sort_order", k).Error; err != nil {
				return err
			}
		}
		_, err := bump(tx)
		return err
	})
}

// renumber rewrites a playlist's positions as 0..n-1 in their current order.
func renumber(tx *gorm.DB, playlistID uint) error {
	var items []models.PlaylistItem
	if err := tx.Where("playlist_id = ?", playlistID).Order("sort_order, id").Find(&items).Error; err != nil {
		return err
	}
	for k, it := range items {
		if it.Position == k {
			continue
		}
		if err := tx.Model(&models.PlaylistItem{}).Where("id = ?", it.ID).Update("sort_order", k).Error; err != nil {
			return err
		}
	}
	return nil
}
