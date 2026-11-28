package models

import (
	"path/filepath"
	"testing"

	"github.com/the-maldridge/webapp/db"
)

// TestUpgradeFromFreeTextGroups builds the schema as it was before groups
// were a table, then opens it the way the application does and checks the
// old column is gone, existing displays survive, and inserts work.
func TestUpgradeFromFreeTextGroups(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")

	old, err := db.New(db.WithPath(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"CREATE TABLE `displays` (`id` text,`name` text NOT NULL,`display_group` text NOT NULL,`enabled` numeric NOT NULL,`last_seen` datetime,`created_at` datetime,`updated_at` datetime,PRIMARY KEY (`id`))",
		"CREATE INDEX `idx_displays_group` ON `displays`(`display_group`)",
		"INSERT INTO displays (id, name, display_group, enabled) VALUES ('keep-me', 'Keep', 'lobby', 1)",
		"CREATE TABLE `scopes` (`scope_key` text,`mode` text NOT NULL,`playlist_id` integer,`epoch_ms` integer NOT NULL,`page_url` text,`page_navigate` numeric NOT NULL,`blank_asset_id` integer,`fade_ms` integer NOT NULL,`updated_at` datetime,PRIMARY KEY (`scope_key`))",
		"INSERT INTO scopes (scope_key, mode, epoch_ms, page_navigate, fade_ms) VALUES ('group:lobby', 'blank', 0, 0, 0), ('group:7', 'blank', 0, 0, 0), ('all', 'blank', 0, 0, 0)",
	} {
		if err := old.Exec(stmt).Error; err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	old.Close()

	open := func() *db.DB {
		t.Helper()
		d, err := db.New(db.WithPath(path), db.WithAutoMigrate(All()...), db.WithMigrations(Migrations()...))
		if err != nil {
			t.Fatalf("upgrade: %v", err)
		}
		return d
	}
	d := open()
	if d.Migrator().HasColumn(&Display{}, "display_group") {
		t.Error("old display_group column survived")
	}
	var kept Display
	if err := d.Where("id = ?", "keep-me").Take(&kept).Error; err != nil {
		t.Errorf("existing display: %+v, %v", kept, err)
	}
	if err := d.Create(&Display{ID: "new", Name: "New", Enabled: true}).Error; err != nil {
		t.Errorf("insert after upgrade: %v", err)
	}
	var keys []string
	d.Model(&Scope{}).Order("scope_key").Pluck("scope_key", &keys)
	if len(keys) != 2 || keys[0] != "all" || keys[1] != "group:7" {
		t.Errorf("scopes after upgrade %v, want [all group:7]", keys)
	}
	d.Close()

	// A second boot is a no-op.
	open().Close()
}

// TestUpgradeFromSingleGroupID upgrades a database from when a display had
// one group in displays.group_id: memberships are copied, the column goes.
func TestUpgradeFromSingleGroupID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old, err := db.New(db.WithPath(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"CREATE TABLE `display_groups` (`id` integer PRIMARY KEY AUTOINCREMENT,`name` text NOT NULL,`created_at` datetime,`updated_at` datetime)",
		"CREATE UNIQUE INDEX `idx_display_groups_name` ON `display_groups`(`name`)",
		"INSERT INTO display_groups (id, name) VALUES (1, 'Lobby'), (2, 'Cafe')",
		"CREATE TABLE `displays` (`id` text,`name` text NOT NULL,`enabled` numeric NOT NULL,`last_seen` datetime,`created_at` datetime,`updated_at` datetime,`group_id` integer,PRIMARY KEY (`id`))",
		"CREATE INDEX `idx_displays_group_id` ON `displays`(`group_id`)",
		"INSERT INTO displays (id, name, enabled, group_id) VALUES ('a', 'A', 1, 1), ('b', 'B', 1, 2), ('c', 'C', 1, NULL)",
	} {
		if err := old.Exec(stmt).Error; err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	old.Close()

	d, err := db.New(db.WithPath(path), db.WithAutoMigrate(All()...), db.WithMigrations(Migrations()...))
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	defer d.Close()
	if d.Migrator().HasColumn(&Display{}, "group_id") {
		t.Error("old group_id column survived")
	}
	var rows []GroupMember
	d.Order("display_id").Find(&rows)
	if len(rows) != 2 || rows[0] != (GroupMember{"a", 1}) || rows[1] != (GroupMember{"b", 2}) {
		t.Errorf("memberships %+v", rows)
	}
	var n int64
	d.Model(&Display{}).Count(&n)
	if n != 3 {
		t.Errorf("%d displays survived, want 3", n)
	}
}
