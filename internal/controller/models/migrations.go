package models

import (
	"fmt"
	"strings"

	"github.com/the-maldridge/webapp/db"
	"gorm.io/gorm"
)

// Migrations are the versioned schema steps AutoMigrate cannot express.
// They run after AutoMigrate, once each, in version order.
func Migrations() []db.Migration {
	return []db.Migration{
		{Version: "2026-11-27-01-group-table", Up: dropFreeTextGroups},
		{Version: "2026-11-27-02-group-membership", Up: groupIDToMembership},
	}
}

// groupIDToMembership moves the single displays.group_id column, from when
// a display had at most one group, into display_group_members.
func groupIDToMembership(tx *gorm.DB) error {
	m := tx.Migrator()
	if !m.HasColumn(&Display{}, "group_id") {
		return nil
	}
	err := tx.Exec(`INSERT INTO display_group_members (display_id, group_id)
		SELECT id, group_id FROM displays WHERE group_id IS NOT NULL
		ON CONFLICT DO NOTHING`).Error
	if err != nil {
		return fmt.Errorf("copy group memberships: %w", err)
	}
	if m.HasIndex(&Display{}, "idx_displays_group_id") {
		if err := m.DropIndex(&Display{}, "idx_displays_group_id"); err != nil {
			return fmt.Errorf("drop group_id index: %w", err)
		}
	}
	if err := m.DropColumn(&Display{}, "group_id"); err != nil {
		return fmt.Errorf("drop group_id column: %w", err)
	}
	return nil
}

// dropFreeTextGroups retires the free-text display group column that
// preceded the display_groups table. AutoMigrate adds the new group_id
// column but never drops the old one, and the old one is NOT NULL, so every
// display insert would fail while it exists. Scopes keyed by group name
// ("group:lobby") cannot be mapped to a group row and are removed.
func dropFreeTextGroups(tx *gorm.DB) error {
	m := tx.Migrator()
	if m.HasColumn(&Display{}, "display_group") {
		if m.HasIndex(&Display{}, "idx_displays_group") {
			if err := m.DropIndex(&Display{}, "idx_displays_group"); err != nil {
				return fmt.Errorf("drop old group index: %w", err)
			}
		}
		if err := m.DropColumn(&Display{}, "display_group"); err != nil {
			return fmt.Errorf("drop old group column: %w", err)
		}
	}
	var keys []string
	if err := tx.Model(&Scope{}).Where("scope_key LIKE ?", "group:%").Pluck("scope_key", &keys).Error; err != nil {
		return err
	}
	for _, k := range keys {
		id := strings.TrimPrefix(k, "group:")
		if id != "" && strings.Trim(id, "0123456789") == "" && id[0] != '0' {
			continue // already an ID key
		}
		if err := tx.Where("scope_key = ?", k).Delete(&Scope{}).Error; err != nil {
			return err
		}
	}
	return nil
}
