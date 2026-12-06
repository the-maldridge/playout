package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/the-maldridge/playout/internal/controller/models"
)

// DisplayInput is the editable part of a display.
type DisplayInput struct {
	Name     string
	GroupIDs []uint // the groups the display belongs to; may be empty
	Enabled  bool
	// AllowReprovision is only read by UpdateDisplay: a new display has
	// never connected, so it can be provisioned anyway.
	AllowReprovision bool
}

// normalize checks a display input inside tx, where the groups' existence
// can be verified in the same transaction as the write. It returns the
// group IDs sorted and de-duplicated.
func (in DisplayInput) normalize(tx *gorm.DB) (DisplayInput, error) {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return in, invalid("a display needs a name")
	}
	if len(in.Name) > 255 {
		return in, invalid("display name is longer than 255 bytes")
	}
	ids := slices.Clone(in.GroupIDs)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) > 0 && ids[0] == 0 {
		return in, invalid("group 0 does not exist")
	}
	in.GroupIDs = ids
	if len(ids) == 0 {
		return in, nil
	}
	var found []uint
	if err := tx.Model(&models.Group{}).Where("id IN ?", ids).Pluck("id", &found).Error; err != nil {
		return in, err
	}
	if len(found) != len(ids) {
		for _, id := range ids {
			if !slices.Contains(found, id) {
				return in, invalid("group %d does not exist", id)
			}
		}
	}
	return in, nil
}

// groupIDsOf returns a display's group IDs, sorted, inside tx.
func groupIDsOf(tx *gorm.DB, displayID string) ([]uint, error) {
	var ids []uint
	err := tx.Model(&models.GroupMember{}).Where("display_id = ?", displayID).
		Order("group_id").Pluck("group_id", &ids).Error
	return ids, err
}

// setMembership replaces a display's groups inside tx and reports whether
// they changed.
func setMembership(tx *gorm.DB, displayID string, ids []uint) (bool, error) {
	old, err := groupIDsOf(tx, displayID)
	if err != nil {
		return false, err
	}
	if slices.Equal(old, ids) {
		return false, nil
	}
	if err := tx.Where("display_id = ?", displayID).Delete(&models.GroupMember{}).Error; err != nil {
		return false, err
	}
	for _, id := range ids {
		if err := tx.Create(&models.GroupMember{DisplayID: displayID, GroupID: id}).Error; err != nil {
			return false, err
		}
	}
	return true, nil
}

// CreateDisplay stores a new display.
func (s *Service) CreateDisplay(ctx context.Context, id string, in DisplayInput) (*models.Display, error) {
	id, err := NormalizeDisplayID(id)
	if err != nil {
		return nil, err
	}
	var d *models.Display
	err = s.tx(ctx, func(tx *gorm.DB) error {
		in, err := in.normalize(tx)
		if err != nil {
			return err
		}
		var n int64
		if err := tx.Model(&models.Display{}).Where("id = ?", id).Count(&n).Error; err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("display %q: %w", id, ErrExists)
		}
		d = &models.Display{ID: id, Name: in.Name, Enabled: in.Enabled}
		if err := tx.Create(d).Error; err != nil {
			return err
		}
		if _, err := setMembership(tx, id, in.GroupIDs); err != nil {
			return err
		}
		// A new display may fall under existing group or all scopes,
		// and its effective state is new.
		_, err = bump(tx)
		return err
	})
	if err != nil {
		return nil, err
	}
	return d, nil
}

// ProvisionDisplay claims a display for a machine holding the
// provisioning token, and reports whether it had to be created. A new
// display is enabled, in no group, and named name (its ID if empty). An
// existing one is left as it is, and may be claimed only if it is enabled
// and has either never connected or been marked AllowReprovision, which
// this clears; otherwise the error is ErrClaimed. The caller issues the
// token.
func (s *Service) ProvisionDisplay(ctx context.Context, id, name string) (*models.Display, bool, error) {
	id, err := NormalizeDisplayID(id)
	if err != nil {
		return nil, false, err
	}
	var d models.Display
	created := false
	err = s.tx(ctx, func(tx *gorm.DB) error {
		exists, err := displayExists(tx, id)
		if err != nil {
			return err
		}
		if !exists {
			if strings.TrimSpace(name) == "" {
				name = id
			}
			in, err := DisplayInput{Name: name}.normalize(tx)
			if err != nil {
				return err
			}
			d = models.Display{ID: id, Name: in.Name, Enabled: true}
			if err := tx.Create(&d).Error; err != nil {
				return err
			}
			created = true
			_, err = bump(tx)
			return err
		}
		if err := tx.Where("id = ?", id).Take(&d).Error; err != nil {
			return err
		}
		if !d.Enabled {
			return fmt.Errorf("display %s is disabled: %w", id, ErrClaimed)
		}
		if d.LastSeen != nil && !d.AllowReprovision {
			return fmt.Errorf("display %s has connected before and does not allow re-provisioning: %w", id, ErrClaimed)
		}
		d.AllowReprovision = false
		return tx.Model(&d).UpdateColumn("allow_reprovision", false).Error
	})
	if err != nil {
		return nil, false, err
	}
	return &d, created, nil
}

// GetDisplay returns one display.
func (s *Service) GetDisplay(ctx context.Context, id string) (*models.Display, error) {
	var d models.Display
	if err := s.db.WithContext(ctx).Where("id = ?", id).Take(&d).Error; err != nil {
		return nil, notFound(err, "display "+id)
	}
	return &d, nil
}

// DisplayGroupIDs returns the IDs of the groups a display is in, sorted.
func (s *Service) DisplayGroupIDs(ctx context.Context, id string) ([]uint, error) {
	return groupIDsOf(s.db.WithContext(ctx), id)
}

// Memberships returns every display's group IDs, keyed by display ID.
// Displays in no group are absent.
func (s *Service) Memberships(ctx context.Context) (map[string][]uint, error) {
	var rows []models.GroupMember
	if err := s.db.WithContext(ctx).Order("display_id, group_id").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[string][]uint)
	for _, r := range rows {
		out[r.DisplayID] = append(out[r.DisplayID], r.GroupID)
	}
	return out, nil
}

// ListDisplays returns every display ordered by ID.
func (s *Service) ListDisplays(ctx context.Context) ([]models.Display, error) {
	var out []models.Display
	err := s.db.WithContext(ctx).Order("id").Find(&out).Error
	return out, err
}

// UpdateDisplay replaces a display's editable fields, including its
// groups. A change of groups bumps the state version, because the
// display's effective state may change.
func (s *Service) UpdateDisplay(ctx context.Context, id string, in DisplayInput) (*models.Display, error) {
	var d models.Display
	err := s.tx(ctx, func(tx *gorm.DB) error {
		in, err := in.normalize(tx)
		if err != nil {
			return err
		}
		if err := tx.Where("id = ?", id).Take(&d).Error; err != nil {
			return notFound(err, "display "+id)
		}
		d.Name, d.Enabled = in.Name, in.Enabled
		d.AllowReprovision = in.AllowReprovision
		if err := tx.Save(&d).Error; err != nil {
			return err
		}
		changed, err := setMembership(tx, id, in.GroupIDs)
		if err != nil {
			return err
		}
		if changed {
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

// DeleteDisplay removes a display, its group memberships, and its
// display-scope override.
func (s *Service) DeleteDisplay(ctx context.Context, id string) error {
	return s.tx(ctx, func(tx *gorm.DB) error {
		res := tx.Where("id = ?", id).Delete(&models.Display{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("display %s: %w", id, ErrNotFound)
		}
		if err := tx.Where("display_id = ?", id).Delete(&models.GroupMember{}).Error; err != nil {
			return err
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

// GroupSummary is a group with the number of displays in it.
type GroupSummary struct {
	models.Group
	Displays int64
}

func normalizeGroupName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", invalid("a group needs a name")
	}
	if len(name) > 255 {
		return "", invalid("group name is longer than 255 bytes")
	}
	return name, nil
}

// groupNameTaken reports whether another group has this name, ignoring
// case, so "Lobby" and "lobby" cannot both exist and confuse a picker.
func groupNameTaken(tx *gorm.DB, name string, except uint) (bool, error) {
	var n int64
	err := tx.Model(&models.Group{}).Where("LOWER(name) = LOWER(?) AND id <> ?", name, except).Count(&n).Error
	return n > 0, err
}

// CreateGroup stores a new group.
func (s *Service) CreateGroup(ctx context.Context, name string) (*models.Group, error) {
	name, err := normalizeGroupName(name)
	if err != nil {
		return nil, err
	}
	g := &models.Group{Name: name}
	err = s.tx(ctx, func(tx *gorm.DB) error {
		taken, err := groupNameTaken(tx, name, 0)
		if err != nil {
			return err
		}
		if taken {
			return fmt.Errorf("group %q: %w", name, ErrExists)
		}
		return tx.Create(g).Error
	})
	if err != nil {
		return nil, err
	}
	return g, nil
}

// RenameGroup changes a group's name. Scope keys use the group's ID, so
// nothing a display shows changes and the version is not bumped.
func (s *Service) RenameGroup(ctx context.Context, id uint, name string) error {
	name, err := normalizeGroupName(name)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *gorm.DB) error {
		taken, err := groupNameTaken(tx, name, id)
		if err != nil {
			return err
		}
		if taken {
			return fmt.Errorf("group %q: %w", name, ErrExists)
		}
		res := tx.Model(&models.Group{}).Where("id = ?", id).Update("name", name)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("group %d: %w", id, ErrNotFound)
		}
		return nil
	})
}

// DeleteGroup removes an empty group and its scope. A group that still has
// displays is refused with ErrInUse: deleting it would silently change what
// those displays show.
func (s *Service) DeleteGroup(ctx context.Context, id uint) error {
	return s.tx(ctx, func(tx *gorm.DB) error {
		var n int64
		if err := tx.Model(&models.GroupMember{}).Where("group_id = ?", id).Count(&n).Error; err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("group %d has %d display(s); remove them from it first: %w", id, n, ErrInUse)
		}
		res := tx.Where("id = ?", id).Delete(&models.Group{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("group %d: %w", id, ErrNotFound)
		}
		res = tx.Where("scope_key = ?", GroupScope(id)).Delete(&models.Scope{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected > 0 {
			_, err := bump(tx)
			return err
		}
		return nil
	})
}

// GetGroup returns one group.
func (s *Service) GetGroup(ctx context.Context, id uint) (*models.Group, error) {
	var g models.Group
	if err := s.db.WithContext(ctx).Where("id = ?", id).Take(&g).Error; err != nil {
		return nil, notFound(err, fmt.Sprintf("group %d", id))
	}
	return &g, nil
}

// GroupMembers returns the displays in a group, ordered by ID.
func (s *Service) GroupMembers(ctx context.Context, id uint) ([]models.Display, error) {
	var out []models.Display
	err := s.db.WithContext(ctx).
		Where("id IN (?)", s.db.Model(&models.GroupMember{}).Select("display_id").Where("group_id = ?", id)).
		Order("id").Find(&out).Error
	return out, err
}

// ListGroups returns every group ordered by name, with display counts.
func (s *Service) ListGroups(ctx context.Context) ([]GroupSummary, error) {
	var out []GroupSummary
	err := s.db.WithContext(ctx).Model(&models.Group{}).
		Select("display_groups.*, (SELECT COUNT(*) FROM display_group_members m WHERE m.group_id = display_groups.id) AS displays").
		Order("LOWER(name)").Scan(&out).Error
	return out, err
}
