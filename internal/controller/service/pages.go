package service

import (
	"context"
	"fmt"
	"strings"

	"gorm.io/gorm"

	"github.com/the-maldridge/playout/internal/controller/models"
	"github.com/the-maldridge/playout/internal/proto"
)

// MaxPageURL bounds a saved page's URL, in bytes.
const MaxPageURL = 2048

// PageInput is what an operator enters for a saved page.
type PageInput struct {
	Name     string
	URL      string
	Navigate bool // full navigation instead of a frame
}

func (in PageInput) normalize() (PageInput, error) {
	in.Name, in.URL = strings.TrimSpace(in.Name), strings.TrimSpace(in.URL)
	switch {
	case in.Name == "":
		return in, invalid("a page needs a name")
	case len(in.Name) > 255:
		return in, invalid("page name is longer than 255 bytes")
	case len(in.URL) > MaxPageURL:
		return in, invalid("page URL is longer than %d bytes", MaxPageURL)
	}
	if err := proto.ValidatePageURL(in.URL); err != nil {
		return in, invalid("%v", err)
	}
	return in, nil
}

func pageNameTaken(tx *gorm.DB, name string, except uint) error {
	var n int64
	if err := tx.Model(&models.Page{}).Where("name = ? AND id <> ?", name, except).Count(&n).Error; err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("page %q: %w", name, ErrExists)
	}
	return nil
}

// CreatePage saves a new page. It shows nowhere until a scope is set to it.
func (s *Service) CreatePage(ctx context.Context, in PageInput) (*models.Page, error) {
	in, err := in.normalize()
	if err != nil {
		return nil, err
	}
	p := &models.Page{Name: in.Name, URL: in.URL, Navigate: in.Navigate}
	err = s.tx(ctx, func(tx *gorm.DB) error {
		if err := pageNameTaken(tx, in.Name, 0); err != nil {
			return err
		}
		return tx.Create(p).Error
	})
	if err != nil {
		return nil, err
	}
	return p, nil
}

// UpdatePage changes a saved page. Every display showing it gets the new
// URL, so it bumps the state version; push to PageScopes afterwards.
func (s *Service) UpdatePage(ctx context.Context, id uint, in PageInput) error {
	in, err := in.normalize()
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *gorm.DB) error {
		if err := pageNameTaken(tx, in.Name, id); err != nil {
			return err
		}
		res := tx.Model(&models.Page{}).Where("id = ?", id).
			Updates(map[string]any{"name": in.Name, "url": in.URL, "navigate": in.Navigate})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("page %d: %w", id, ErrNotFound)
		}
		_, err := bump(tx)
		return err
	})
}

func pageInUse(tx *gorm.DB, id uint) (int64, error) {
	var n int64
	err := tx.Model(&models.Scope{}).Where("mode = ? AND page_id = ?", proto.ModePage, id).Count(&n).Error
	return n, err
}

// DeletePage removes a saved page. It is refused with ErrInUse while any
// scope shows it.
func (s *Service) DeletePage(ctx context.Context, id uint) error {
	return s.tx(ctx, func(tx *gorm.DB) error {
		n, err := pageInUse(tx, id)
		if err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("page %d is showing on %d scope(s): %w", id, n, ErrInUse)
		}
		res := tx.Where("id = ?", id).Delete(&models.Page{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("page %d: %w", id, ErrNotFound)
		}
		return nil
	})
}

// GetPage returns a saved page.
func (s *Service) GetPage(ctx context.Context, id uint) (*models.Page, error) {
	var p models.Page
	if err := s.db.WithContext(ctx).Where("id = ?", id).Take(&p).Error; err != nil {
		return nil, notFound(err, fmt.Sprintf("page %d", id))
	}
	return &p, nil
}

// ListPages returns every saved page ordered by name.
func (s *Service) ListPages(ctx context.Context) ([]models.Page, error) {
	var out []models.Page
	err := s.db.WithContext(ctx).Order("name").Find(&out).Error
	return out, err
}

// PageScopes returns the keys of the scopes showing a page, so a change to
// it can be pushed to the displays they cover.
func (s *Service) PageScopes(ctx context.Context, id uint) ([]string, error) {
	var keys []string
	err := s.db.WithContext(ctx).Model(&models.Scope{}).
		Where("mode = ? AND page_id = ?", proto.ModePage, id).
		Distinct("scope_key").Order("scope_key").Pluck("scope_key", &keys).Error
	return keys, err
}
