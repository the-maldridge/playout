// Package models holds the controller's gorm models. They are plain structs,
// registered with the application as components (see All), and contain no
// behaviour beyond table naming.
package models

import "time"

// Asset statuses.
const (
	AssetProcessing = "processing"
	AssetReady      = "ready"
	AssetFailed     = "failed"
)

// Display is one physical screen running a player.
type Display struct {
	// ID is the display's slug, lower case, and the suffix of its
	// authentication identity.
	ID       string `gorm:"primaryKey;size:63"`
	Name     string `gorm:"size:255;not null"`
	Enabled  bool   `gorm:"not null"`
	LastSeen *time.Time
	// AllowReprovision lets the provisioning token replace this
	// display's token once, though it has connected before.
	AllowReprovision bool `gorm:"not null;default:false"`
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// TableName pins the table name.
func (Display) TableName() string { return "displays" }

// Group is a named set of displays that can be controlled together. A
// display may be in any number of groups (see GroupMember). Its scope key is
// "group:<id>", so renaming a group keeps its stored state.
type Group struct {
	ID        uint   `gorm:"primaryKey"`
	Name      string `gorm:"size:255;not null;uniqueIndex"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

// TableName pins the table name. "groups" is a reserved word in some SQL
// dialects, so the table is named for what it holds.
func (Group) TableName() string { return "display_groups" }

// GroupMember puts a display in a group.
type GroupMember struct {
	DisplayID string `gorm:"primaryKey;size:63"`
	GroupID   uint   `gorm:"primaryKey;index"`
}

// TableName pins the table name.
func (GroupMember) TableName() string { return "display_group_members" }

// Asset is an uploaded image or video.
//
// The row has its own numeric key because an asset's content hash is not
// known when the row is created: a video's stored file is the transcoder's
// output, which exists only after processing. SHA256 is set when the asset
// becomes ready, and is what players see as the asset ID.
type Asset struct {
	ID     uint    `gorm:"primaryKey"`
	SHA256 *string `gorm:"column:sha256;size:64;uniqueIndex"`
	Kind   string  `gorm:"size:16"`  // proto.KindImage or proto.KindVideo; may be empty while processing
	Ext    string  `gorm:"size:8"`   // stored file extension, set when ready
	Bytes  int64   `gorm:"not null"` // stored file size
	DurMS  int64   `gorm:"not null"` // videos: from ffprobe; images: 0
	// Width and Height are an image's stored size as shown; 0 for
	// videos, and for an image not measured yet (one uploaded before
	// images were resized, until the next start measures it).
	Width  int    `gorm:"not null;default:0"`
	Height int    `gorm:"not null;default:0"`
	Name   string `gorm:"size:255;not null"`
	Status string `gorm:"size:16;not null;index"`
	Error  string `gorm:"size:1024"`
	// SourceSHA256 is the hash of the file as uploaded. SHA256 is the
	// stored file's: the same for an image stored as uploaded, different
	// for a resized image or a transcoded video. A repeat upload is
	// recognised by it before any processing.
	SourceSHA256 *string `gorm:"column:source_sha256;size:64;index"`
	// UploadKey is the blob key of the original upload while it is being
	// processed.
	UploadKey string `gorm:"size:255"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

// TableName pins the table name.
func (Asset) TableName() string { return "assets" }

// Ready reports whether the asset can be played.
func (a Asset) Ready() bool { return a.Status == AssetReady && a.SHA256 != nil }

// Playlist is a named, ordered list of items.
type Playlist struct {
	ID        uint   `gorm:"primaryKey"`
	Name      string `gorm:"size:255;not null;uniqueIndex"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

// TableName pins the table name.
func (Playlist) TableName() string { return "playlists" }

// PlaylistItem is one entry of a playlist.
type PlaylistItem struct {
	ID         uint `gorm:"primaryKey"`
	PlaylistID uint `gorm:"not null;index:playlist_items_order,priority:1"`
	// Position orders items within a playlist, from 0. The column is not
	// called "position", which is a keyword in SQL.
	Position int    `gorm:"column:sort_order;not null;index:playlist_items_order,priority:2"`
	AssetID  uint   `gorm:"not null;index"`
	DurMS    int64  `gorm:"not null"`
	Fit      string `gorm:"size:16;not null"`
}

// TableName pins the table name.
func (PlaylistItem) TableName() string { return "playlist_items" }

// Page is a saved web page: a URL with a name, shown as a target's content
// or as an intervention. Scopes refer to it by ID, so a change to its URL
// reaches every display showing it.
type Page struct {
	ID   uint   `gorm:"primaryKey"`
	Name string `gorm:"size:255;not null;uniqueIndex"`
	URL  string `gorm:"size:2048;not null"`
	// Navigate shows the page by navigating the player's window to it
	// rather than in a frame, for sites that refuse to be framed.
	Navigate  bool `gorm:"not null;default:false"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

// TableName pins the table name.
func (Page) TableName() string { return "pages" }

// Scope is the desired state stored for one layer of one scope key: "all",
// "group:<group id>", or "display:<display id>". Each key has a content
// layer (a playlist or a page: what its displays normally show) and an
// intervention layer (a playlist, page, or blank over the content until
// cleared). A missing row means that layer of the scope is not set.
type Scope struct {
	Key        string `gorm:"column:scope_key;primaryKey;size:80"`
	Layer      string `gorm:"primaryKey;size:16;not null;default:content"`
	Mode       string `gorm:"size:16;not null"`
	PlaylistID *uint  `gorm:"index"`
	EpochMS    int64  `gorm:"not null"`
	PageID     *uint  `gorm:"index"`
	// BlankAssetID is a blank's image. When it is nil, the blank shows
	// the fallback graphic, or black if BlankBlack is set.
	BlankAssetID *uint `gorm:"index"`
	BlankBlack   bool  `gorm:"not null;default:false"`
	FadeMS       int   `gorm:"not null"`
	// SetVersion is the global state version this scope was last set at.
	// When a display is in several groups with scopes set, the scope with
	// the highest SetVersion (the most recent action) wins. The counter is
	// used rather than a timestamp because it cannot tie or go backwards.
	SetVersion int64 `gorm:"not null;default:0"`
	UpdatedAt  time.Time
}

// TableName pins the table name.
func (Scope) TableName() string { return "scopes" }

// MetaID is the primary key of the single Meta row.
const MetaID = 1

// Meta is a single row of global counters.
type Meta struct {
	ID uint `gorm:"primaryKey"`
	// StateVersion is the global change counter. It is incremented in the
	// same transaction as every write that can change some display's
	// effective state, and is the Version of every pushed State.
	StateVersion int64 `gorm:"not null"`
	// FallbackAssetID is the organization's fallback graphic: shown on a
	// display nothing is set for, when content fails, and by a blank that
	// names no image. Nil means black.
	FallbackAssetID *uint
}

// TableName pins the table name.
func (Meta) TableName() string { return "meta" }

// All returns every model, parents before children, for registration with
// webapp.WithComponent.
func All() []any {
	return []any{
		&Meta{},
		&Group{},
		&Display{},
		&GroupMember{},
		&Asset{},
		&Playlist{},
		&PlaylistItem{},
		&Page{},
		&Scope{},
	}
}
