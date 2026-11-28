package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/the-maldridge/playout/internal/controller/models"
)

// DisplayInput is the editable part of a display.
type DisplayInput struct {
	Name    string
	Group   string
	Enabled bool
}

func (in DisplayInput) normalize() (DisplayInput, error) {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return in, invalid("a display needs a name")
	}
	if len(in.Name) > 255 {
		return in, invalid("display name is longer than 255 bytes")
	}
	g, err := NormalizeGroup(in.Group)
	if err != nil {
		return in, err
	}
	in.Group = g
	return in, nil
}

// CreateDisplay stores a new display.
func (s *Service) CreateDisplay(ctx context.Context, id string, in DisplayInput) (*models.Display, error) {
	id, err := NormalizeDisplayID(id)
	if err != nil {
		return nil, err
	}
	in, err = in.normalize()
	if err != nil {
		return nil, err
	}
	d := &models.Display{ID: id, Name: in.Name, Group: in.Group, Enabled: in.Enabled}
	err = s.tx(ctx, func(tx *gorm.DB) error {
		var n int64
		if err := tx.Model(&models.Display{}).Where("id = ?", id).Count(&n).Error; err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("display %q: %w", id, ErrExists)
		}
		if err := tx.Create(d).Error; err != nil {
			return err
		}
		// A new display may fall under existing group or all scopes,
		// and its effective state is new.
		_, err := bump(tx)
		return err
	})
	if err != nil {
		return nil, err
	}
	return d, nil
}

// GetDisplay returns one display.
func (s *Service) GetDisplay(ctx context.Context, id string) (*models.Display, error) {
	var d models.Display
	if err := s.db.WithContext(ctx).Where("id = ?", id).Take(&d).Error; err != nil {
		return nil, notFound(err, "display "+id)
	}
	return &d, nil
}

// ListDisplays returns every display ordered by ID.
func (s *Service) ListDisplays(ctx context.Context) ([]models.Display, error) {
	var out []models.Display
	err := s.db.WithContext(ctx).Order("id").Find(&out).Error
	return out, err
}

// Groups returns the distinct non-empty group names in use, sorted.
func (s *Service) Groups(ctx context.Context) ([]string, error) {
	var out []string
	err := s.db.WithContext(ctx).Model(&models.Display{}).
		Where("display_group <> ''").Distinct().Order("display_group").
		Pluck("display_group", &out).Error
	return out, err
}

// UpdateDisplay replaces a display's editable fields. A group change bumps
// the state version, because the display's effective state may change.
func (s *Service) UpdateDisplay(ctx context.Context, id string, in DisplayInput) (*models.Display, error) {
	in, err := in.normalize()
	if err != nil {
		return nil, err
	}
	var d models.Display
	err = s.tx(ctx, func(tx *gorm.DB) error {
		if err := tx.Where("id = ?", id).Take(&d).Error; err != nil {
			return notFound(err, "display "+id)
		}
		groupChanged := d.Group != in.Group
		d.Name, d.Group, d.Enabled = in.Name, in.Group, in.Enabled
		if err := tx.Save(&d).Error; err != nil {
			return err
		}
		if groupChanged {
			_, err := bump(tx)
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// DeleteDisplay removes a display and its display-scope override.
func (s *Service) DeleteDisplay(ctx context.Context, id string) error {
	return s.tx(ctx, func(tx *gorm.DB) error {
		res := tx.Where("id = ?", id).Delete(&models.Display{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("display %s: %w", id, ErrNotFound)
		}
		if err := tx.Where("scope_key = ?", DisplayScope(id)).Delete(&models.Scope{}).Error; err != nil {
			return err
		}
		_, err := bump(tx)
		return err
	})
}

// TouchDisplay records that a display was seen at t. It does not bump the
// state version: being seen changes nothing a display shows.
func (s *Service) TouchDisplay(ctx context.Context, id string, t time.Time) error {
	res := s.db.WithContext(ctx).Model(&models.Display{}).Where("id = ?", id).
		UpdateColumn("last_seen", t)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("display %s: %w", id, ErrNotFound)
	}
	return nil
}

// displayExists reports whether a display row exists, inside tx.
func displayExists(tx *gorm.DB, id string) (bool, error) {
	var d models.Display
	err := tx.Select("id").Where("id = ?", id).Take(&d).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	return err == nil, err
}
