package models

import (
	"fmt"
	"net/url"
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
		{Version: "2026-11-28-01-scope-layers", Up: scopeLayers},
		{Version: "2026-11-28-02-saved-pages", Up: savedPages},
	}
}

// scopeLayers rebuilds the scopes table keyed by (scope_key, layer), from
// when each key held one state. AutoMigrate has already added the layer and
// blank_black columns but cannot change a primary key.
//
// Old rows are sorted into layers by what they were for: a playlist is
// content; a page (then only offered as a takeover) and a blank are
// interventions. A blank without an image meant black, and now that an
// imageless blank shows the fallback graphic, it keeps meaning black.
func scopeLayers(tx *gorm.DB) error {
	m := tx.Migrator()
	cols, err := m.ColumnTypes(&Scope{})
	if err != nil {
		return err
	}
	for _, c := range cols {
		if c.Name() == "layer" {
			if pk, ok := c.PrimaryKey(); ok && pk {
				return nil // created with the composite key
			}
		}
	}
	const old = "scopes_before_layers"
	steps := []func() error{
		func() error { return m.RenameTable("scopes", old) },
		// Index names are global; the old table's would collide.
		func() error { return tx.Exec("DROP INDEX IF EXISTS idx_scopes_playlist_id").Error },
		func() error { return tx.Exec("DROP INDEX IF EXISTS idx_scopes_blank_asset_id").Error },
		func() error { return tx.Exec("DROP INDEX IF EXISTS idx_scopes_page_id").Error },
		func() error { return m.CreateTable(&Scope{}) },
		// Scopes kept a page's URL themselves until saved pages;
		// savedPages moves them out and drops these again.
		func() error { return tx.Exec("ALTER TABLE scopes ADD COLUMN page_url varchar(2048)").Error },
		func() error {
			return tx.Exec("ALTER TABLE scopes ADD COLUMN page_navigate boolean NOT NULL DEFAULT false").Error
		},
		func() error {
			return tx.Exec(`INSERT INTO scopes (scope_key, layer, mode, playlist_id, epoch_ms, page_url,
				page_navigate, blank_asset_id, blank_black, fade_ms, set_version, updated_at)
				SELECT scope_key,
					CASE mode WHEN 'playlist' THEN 'content' ELSE 'intervention' END,
					mode, playlist_id, epoch_ms, page_url, page_navigate, blank_asset_id,
					mode = 'blank' AND blank_asset_id IS NULL,
					fade_ms, set_version, updated_at
				FROM ` + old).Error
		},
		func() error { return m.DropTable(old) },
	}
	for i, step := range steps {
		if err := step(); err != nil {
			return fmt.Errorf("scope layers, step %d: %w", i+1, err)
		}
	}
	return nil
}

// savedPages moves page URLs out of the scopes that showed them into saved
// pages, from when a page was typed in on the control page each time. Each
// distinct URL and navigate flag becomes one page, named for its host, and
// the scopes refer to it. The old columns are then dropped: page_navigate is
// NOT NULL, so inserts that leave it out would fail on older schemas.
func savedPages(tx *gorm.DB) error {
	m := tx.Migrator()
	if !m.HasColumn(&Scope{}, "page_url") {
		return nil
	}
	var rows []struct {
		ScopeKey     string
		Layer        string
		PageURL      string
		PageNavigate bool
	}
	if err := tx.Raw(`SELECT scope_key, layer, page_url, page_navigate FROM scopes
		WHERE mode = 'page' AND page_id IS NULL AND page_url <> ''`).Scan(&rows).Error; err != nil {
		return fmt.Errorf("read page scopes: %w", err)
	}
	type key struct {
		url      string
		navigate bool
	}
	ids := map[key]uint{}
	for _, r := range rows {
		k := key{r.PageURL, r.PageNavigate}
		if _, ok := ids[k]; !ok {
			name, err := freePageName(tx, pageName(r.PageURL))
			if err != nil {
				return err
			}
			p := Page{Name: name, URL: r.PageURL, Navigate: r.PageNavigate}
			if err := tx.Create(&p).Error; err != nil {
				return fmt.Errorf("save page %q: %w", r.PageURL, err)
			}
			ids[k] = p.ID
		}
		if err := tx.Model(&Scope{}).Where("scope_key = ? AND layer = ?", r.ScopeKey, r.Layer).
			Update("page_id", ids[k]).Error; err != nil {
			return fmt.Errorf("point scope %s at its page: %w", r.ScopeKey, err)
		}
	}
	// Not m.DropColumn: on SQLite it rebuilds the table and loses its
	// indexes. SQLite has had DROP COLUMN since 3.35.
	for _, col := range []string{"page_url", "page_navigate"} {
		if err := tx.Exec("ALTER TABLE scopes DROP COLUMN " + col).Error; err != nil {
			return fmt.Errorf("drop scopes.%s: %w", col, err)
		}
	}
	return nil
}

// pageName names a migrated page for its URL's host.
func pageName(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return raw[:min(len(raw), 200)]
}

// freePageName returns name, or name with " 2", " 3"... appended if a page
// already has it.
func freePageName(tx *gorm.DB, name string) (string, error) {
	for i := 1; ; i++ {
		try := name
		if i > 1 {
			try = fmt.Sprintf("%s %d", name, i)
		}
		var n int64
		if err := tx.Model(&Page{}).Where("name = ?", try).Count(&n).Error; err != nil {
			return "", err
		}
		if n == 0 {
			return try, nil
		}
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
