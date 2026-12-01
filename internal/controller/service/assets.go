package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"

	"github.com/the-maldridge/playout/internal/controller/models"
	"github.com/the-maldridge/playout/internal/proto"
)

// CreateAsset stores a new asset row in the processing state. Ingest
// finishes it with FinishAsset or FailAsset.
func (s *Service) CreateAsset(ctx context.Context, name, uploadKey string) (*models.Asset, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, invalid("an asset needs a name")
	}
	a := &models.Asset{Name: name, Status: models.AssetProcessing, UploadKey: uploadKey}
	if err := s.db.WithContext(ctx).Create(a).Error; err != nil {
		return nil, err
	}
	return a, nil
}

// FinishedAsset describes a processed asset's stored file.
type FinishedAsset struct {
	SHA256       string // of the stored file
	SourceSHA256 string // of the upload; empty means the same as SHA256
	Kind         string
	Ext          string
	Bytes        int64
	DurMS        int64
	Width        int // images: the stored size as shown; 0 if unknown
	Height       int
}

func validSHA(sum string) bool {
	return len(sum) == 64 && strings.Trim(sum, "0123456789abcdef") == ""
}

func (f FinishedAsset) validate() error {
	if !validSHA(f.SHA256) {
		return invalid("sha256 %q is not 64 lower-case hex digits", f.SHA256)
	}
	if f.SourceSHA256 != "" && !validSHA(f.SourceSHA256) {
		return invalid("source sha256 %q is not 64 lower-case hex digits", f.SourceSHA256)
	}
	switch f.Kind {
	case proto.KindImage, proto.KindVideo:
	default:
		return invalid("unknown asset kind %q", f.Kind)
	}
	if f.Ext == "" || strings.ContainsAny(f.Ext, "./\\") {
		return invalid("bad extension %q", f.Ext)
	}
	if f.Bytes < 0 || f.DurMS < 0 || f.Width < 0 || f.Height < 0 {
		return invalid("negative size, duration, or dimensions")
	}
	return nil
}

// FinishAsset marks a processing asset ready.
//
// If another asset already has the same content hash, the new row is
// deleted and the existing asset is returned with duplicate set, so an
// upload of a file that is already in the library resolves to the original.
func (s *Service) FinishAsset(ctx context.Context, id uint, f FinishedAsset) (a *models.Asset, duplicate bool, err error) {
	if err := f.validate(); err != nil {
		return nil, false, err
	}
	err = s.tx(ctx, func(tx *gorm.DB) error {
		var existing models.Asset
		e := tx.Where("sha256 = ? AND id <> ?", f.SHA256, id).Take(&existing).Error
		if e == nil {
			if err := tx.Where("id = ?", id).Delete(&models.Asset{}).Error; err != nil {
				return err
			}
			a, duplicate = &existing, true
			return nil
		}
		if !errors.Is(e, gorm.ErrRecordNotFound) {
			return e
		}

		var row models.Asset
		if err := tx.Where("id = ?", id).Take(&row).Error; err != nil {
			return notFound(err, fmt.Sprintf("asset %d", id))
		}
		sum, src := f.SHA256, f.SourceSHA256
		if src == "" {
			src = sum
		}
		row.SHA256, row.SourceSHA256, row.Kind, row.Ext = &sum, &src, f.Kind, f.Ext
		row.Bytes, row.DurMS = f.Bytes, f.DurMS
		row.Width, row.Height = f.Width, f.Height
		row.Status, row.Error, row.UploadKey = models.AssetReady, "", ""
		if err := tx.Save(&row).Error; err != nil {
			return err
		}
		a = &row
		return nil
	})
	return a, duplicate, err
}

// ErrContentExists is returned by RefitAsset when another asset already has
// the new file's content.
var ErrContentExists = errors.New("another asset has this content")

// RefitAsset records a ready image's size and, if f.SHA256 differs from
// its stored file's, makes f its stored file (ingest resized it). The
// asset keeps its SourceSHA256, so uploading the original again still
// finds it. A new file changes the states of every display showing the
// asset, so it bumps the version; the caller pushes. It reports whether
// the file changed, and ErrContentExists if another asset has f's
// content.
func (s *Service) RefitAsset(ctx context.Context, id uint, f FinishedAsset) (changed bool, err error) {
	f.Kind = proto.KindImage
	if err := f.validate(); err != nil {
		return false, err
	}
	err = s.tx(ctx, func(tx *gorm.DB) error {
		var row models.Asset
		if err := tx.Where("id = ?", id).Take(&row).Error; err != nil {
			return notFound(err, fmt.Sprintf("asset %d", id))
		}
		if !row.Ready() || row.Kind != proto.KindImage {
			return invalid("asset %d is not a ready image", id)
		}
		if *row.SHA256 != f.SHA256 {
			var n int64
			if err := tx.Model(&models.Asset{}).Where("sha256 = ? AND id <> ?", f.SHA256, id).Count(&n).Error; err != nil {
				return err
			}
			if n > 0 {
				return ErrContentExists
			}
			sum := f.SHA256
			row.SHA256, row.Ext, row.Bytes = &sum, f.Ext, f.Bytes
			changed = true
			if _, err := bump(tx); err != nil {
				return err
			}
		}
		row.Width, row.Height = f.Width, f.Height
		return tx.Save(&row).Error
	})
	return changed, err
}

// AdoptDuplicateSource checks whether a ready asset was made from an upload
// with the same hash. If so, the processing row id is deleted and the
// existing asset returned with true, so a repeat upload costs no transcode.
func (s *Service) AdoptDuplicateSource(ctx context.Context, id uint, sourceSHA string) (*models.Asset, bool, error) {
	if !validSHA(sourceSHA) {
		return nil, false, invalid("source sha256 %q is not 64 lower-case hex digits", sourceSHA)
	}
	var existing models.Asset
	var found bool
	err := s.tx(ctx, func(tx *gorm.DB) error {
		e := tx.Where("(source_sha256 = ? OR sha256 = ?) AND status = ? AND id <> ?",
			sourceSHA, sourceSHA, models.AssetReady, id).Order("id").Take(&existing).Error
		if errors.Is(e, gorm.ErrRecordNotFound) {
			return nil
		}
		if e != nil {
			return e
		}
		found = true
		return tx.Where("id = ?", id).Delete(&models.Asset{}).Error
	})
	if err != nil || !found {
		return nil, false, err
	}
	return &existing, true, nil
}

// FailAsset marks an asset failed with a message for the operator.
func (s *Service) FailAsset(ctx context.Context, id uint, msg string) error {
	if len(msg) > 1024 {
		msg = msg[:1024]
	}
	res := s.db.WithContext(ctx).Model(&models.Asset{}).Where("id = ?", id).
		Updates(map[string]any{"status": models.AssetFailed, "error": msg, "upload_key": ""})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("asset %d: %w", id, ErrNotFound)
	}
	return nil
}

// GetAsset returns one asset.
func (s *Service) GetAsset(ctx context.Context, id uint) (*models.Asset, error) {
	var a models.Asset
	if err := s.db.WithContext(ctx).Where("id = ?", id).Take(&a).Error; err != nil {
		return nil, notFound(err, fmt.Sprintf("asset %d", id))
	}
	return &a, nil
}

// GetAssetBySHA returns the asset with a content hash.
func (s *Service) GetAssetBySHA(ctx context.Context, sum string) (*models.Asset, error) {
	var a models.Asset
	if err := s.db.WithContext(ctx).Where("sha256 = ?", sum).Take(&a).Error; err != nil {
		return nil, notFound(err, "asset "+sum)
	}
	return &a, nil
}

// ListAssets returns every asset, newest first.
func (s *Service) ListAssets(ctx context.Context) ([]models.Asset, error) {
	var out []models.Asset
	err := s.db.WithContext(ctx).Order("id desc").Find(&out).Error
	return out, err
}

// ListAssetsByStatus returns assets in one status, newest first.
func (s *Service) ListAssetsByStatus(ctx context.Context, status string) ([]models.Asset, error) {
	var out []models.Asset
	err := s.db.WithContext(ctx).Where("status = ?", status).Order("id desc").Find(&out).Error
	return out, err
}

// DeleteAsset removes an asset row. It is refused with ErrInUse while a
// playlist item or a scope's blank image references the asset, and while
// the asset is still processing (the ingest worker owns it). Removing the
// stored file is the caller's job, after this succeeds.
func (s *Service) DeleteAsset(ctx context.Context, id uint) (*models.Asset, error) {
	var a models.Asset
	err := s.tx(ctx, func(tx *gorm.DB) error {
		if err := tx.Where("id = ?", id).Take(&a).Error; err != nil {
			return notFound(err, fmt.Sprintf("asset %d", id))
		}
		if a.Status == models.AssetProcessing {
			return fmt.Errorf("asset %q is still processing: %w", a.Name, ErrInUse)
		}
		var n int64
		if err := tx.Model(&models.PlaylistItem{}).Where("asset_id = ?", id).Count(&n).Error; err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("asset %q is in %d playlist item(s): %w", a.Name, n, ErrInUse)
		}
		if err := tx.Model(&models.Scope{}).Where("blank_asset_id = ?", id).Count(&n).Error; err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("asset %q is the blank image of %d scope(s): %w", a.Name, n, ErrInUse)
		}
		if err := tx.Model(&models.Meta{}).Where("fallback_asset_id = ?", id).Count(&n).Error; err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("asset %q is the fallback graphic: %w", a.Name, ErrInUse)
		}
		return tx.Where("id = ?", id).Delete(&models.Asset{}).Error
	})
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// toProtoAsset converts a ready asset.
func toProtoAsset(a models.Asset) proto.Asset {
	return proto.Asset{ID: *a.SHA256, Kind: a.Kind, Ext: a.Ext, Bytes: a.Bytes, DurMS: a.DurMS}
}
