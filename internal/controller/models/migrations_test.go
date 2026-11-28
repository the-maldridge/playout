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

// TestUpgradeToScopeLayers upgrades scopes from one state per key: playlists
// become content, pages and blanks interventions, an imageless blank stays
// black, and a key can then hold both layers.
func TestUpgradeToScopeLayers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old, err := db.New(db.WithPath(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"CREATE TABLE `scopes` (`scope_key` text,`mode` text NOT NULL,`playlist_id` integer,`epoch_ms` integer NOT NULL,`page_url` text,`page_navigate` numeric NOT NULL,`blank_asset_id` integer,`fade_ms` integer NOT NULL,`set_version` integer NOT NULL DEFAULT 0,`updated_at` datetime,PRIMARY KEY (`scope_key`))",
		"CREATE INDEX `idx_scopes_playlist_id` ON `scopes`(`playlist_id`)",
		"CREATE INDEX `idx_scopes_blank_asset_id` ON `scopes`(`blank_asset_id`)",
		"INSERT INTO scopes (scope_key, mode, playlist_id, epoch_ms, page_url, page_navigate, blank_asset_id, fade_ms, set_version) VALUES " +
			"('all', 'playlist', 4, 1700000000000, '', 0, NULL, 0, 3), " +
			"('group:2', 'page', NULL, 0, 'https://x.example/', 1, NULL, 900, 5), " +
			"('display:a', 'blank', NULL, 0, '', 0, NULL, 0, 6), " +
			"('display:b', 'blank', NULL, 0, '', 0, 8, 0, 7)",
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
	var rows []Scope
	d.Order("scope_key").Find(&rows)
	got := map[string]Scope{}
	for _, r := range rows {
		got[r.Key] = r
	}
	if len(rows) != 4 {
		t.Fatalf("rows %+v", rows)
	}
	if r := got["all"]; r.Layer != "content" || r.PlaylistID == nil || *r.PlaylistID != 4 || r.EpochMS != 1700000000000 || r.SetVersion != 3 {
		t.Errorf("playlist %+v", r)
	}
	if r := got["group:2"]; r.Layer != "intervention" || r.PageID == nil || r.FadeMS != 900 {
		t.Errorf("page %+v", r)
	} else {
		var p Page
		if err := d.Where("id = ?", *r.PageID).Take(&p).Error; err != nil || p.URL != "https://x.example/" || !p.Navigate || p.Name != "x.example" {
			t.Errorf("its saved page %+v, %v", p, err)
		}
	}
	if r := got["display:a"]; r.Layer != "intervention" || !r.BlankBlack {
		t.Errorf("black blank %+v", r)
	}
	if r := got["display:b"]; r.Layer != "intervention" || r.BlankBlack || r.BlankAssetID == nil || *r.BlankAssetID != 8 {
		t.Errorf("image blank %+v", r)
	}
	// Both layers on one key.
	if err := d.Create(&Scope{Key: "group:2", Layer: "content", Mode: "page", PageID: got["group:2"].PageID}).Error; err != nil {
		t.Errorf("second layer: %v", err)
	}
	if !d.Migrator().HasIndex(&Scope{}, "idx_scopes_playlist_id") || d.Migrator().HasTable("scopes_before_layers") {
		t.Error("indexes or the old table are wrong")
	}
	d.Close()
	open().Close() // a second boot is a no-op
}

// TestUpgradeToSavedPages upgrades scopes that kept their own page URL: each
// distinct URL and flag becomes one saved page, named for its host (made
// unique), scopes refer to it, and the old columns go.
func TestUpgradeToSavedPages(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old, err := db.New(db.WithPath(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"CREATE TABLE `scopes` (`scope_key` text,`layer` text NOT NULL DEFAULT \"content\",`mode` text NOT NULL,`playlist_id` integer,`epoch_ms` integer NOT NULL,`page_url` text,`page_navigate` numeric NOT NULL,`blank_asset_id` integer,`blank_black` numeric NOT NULL DEFAULT false,`fade_ms` integer NOT NULL,`set_version` integer NOT NULL DEFAULT 0,`updated_at` datetime,PRIMARY KEY (`scope_key`,`layer`))",
		"INSERT INTO scopes (scope_key, layer, mode, epoch_ms, page_url, page_navigate, fade_ms) VALUES " +
			"('all', 'content', 'page', 0, 'https://dash.example/a', 0, 0), " +
			"('group:1', 'content', 'page', 0, 'https://dash.example/a', 0, 0), " +
			"('group:1', 'intervention', 'page', 0, 'https://dash.example/b', 1, 0), " +
			"('display:x', 'content', 'playlist', 5, '', 0, 0)",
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
	var pages []Page
	d.Order("id").Find(&pages)
	if len(pages) != 2 || pages[0].Name != "dash.example" || pages[0].URL != "https://dash.example/a" || pages[0].Navigate ||
		pages[1].Name != "dash.example 2" || pages[1].URL != "https://dash.example/b" || !pages[1].Navigate {
		t.Fatalf("pages %+v", pages)
	}
	var rows []Scope
	d.Order("scope_key, layer").Find(&rows)
	want := map[string]uint{"all/content": pages[0].ID, "group:1/content": pages[0].ID, "group:1/intervention": pages[1].ID}
	for _, r := range rows {
		id, isPage := want[r.Key+"/"+r.Layer]
		switch {
		case isPage && (r.PageID == nil || *r.PageID != id):
			t.Errorf("%s/%s refers to %v, want page %d", r.Key, r.Layer, r.PageID, id)
		case !isPage && r.PageID != nil:
			t.Errorf("%s/%s has a page", r.Key, r.Layer)
		}
	}
	if d.Migrator().HasColumn(&Scope{}, "page_url") || d.Migrator().HasColumn(&Scope{}, "page_navigate") {
		t.Error("old page columns survived")
	}
	for _, idx := range []string{"idx_scopes_page_id", "idx_scopes_playlist_id", "idx_scopes_blank_asset_id"} {
		if !d.Migrator().HasIndex(&Scope{}, idx) {
			t.Errorf("index %s lost", idx)
		}
	}
	if err := d.Create(&Scope{Key: "display:y", Layer: "content", Mode: "page", PageID: &pages[1].ID}).Error; err != nil {
		t.Errorf("insert after upgrade: %v", err)
	}
	d.Close()
	open().Close() // a second boot is a no-op
}
