// Package proto is the wire protocol between the Playout controller and its
// players: the state a display should show, the messages that carry it, and
// the playlist position function both sides (and the shell page) agree on.
//
// It imports only the standard library, because the player must build
// without CGo and must never link the controller's dependencies.
package proto

import (
	"fmt"
	"net/url"
	"reflect"
)

// Display modes.
const (
	ModePlaylist = "playlist"
	ModePage     = "page"
	ModeBlank    = "blank"
)

// Layers say where a state came from, which decides what a player does
// when it cannot show it.
const (
	// LayerContent is what the display normally shows: a playlist or a
	// page. If it fails, the player shows the fallback graphic and retries.
	LayerContent = "content"
	// LayerIntervention is a temporary state over the content: a playlist,
	// a page, or blank. If it fails, the player shows the Content it covers
	// (or the fallback graphic, if there is none) and retries.
	LayerIntervention = "intervention"
	// LayerFallback is the state of a display nothing is set for: blank,
	// showing the fallback graphic.
	LayerFallback = "fallback"
)

// Asset kinds.
const (
	KindImage = "image"
	KindVideo = "video"
)

// Item fits, mapped to CSS object-fit by the shell.
const (
	FitCover   = "cover"
	FitContain = "contain"
)

// DefaultFadeMS is the transition duration used when a state names none.
const DefaultFadeMS = 600

// MinItemDurMS is the shortest on-screen time an item may have.
const MinItemDurMS = 1000

// WebSocket close codes the controller uses beyond the standard ones, in
// the 4000-4999 range RFC 6455 reserves for applications. A player
// reconnects with backoff after any close; these tell it (and its log) why.
const (
	// CloseReplaced: a newer connection for the same display took over.
	CloseReplaced = 4000
	// CloseRevoked: the display was disabled or deleted, or its token was
	// replaced. Reconnecting with the same token will be refused.
	CloseRevoked = 4001
	// CloseBadHello: the first message was not a hello, or its display ID
	// does not match the token's.
	CloseBadHello = 4002
	// CloseTooSlow: the player fell too far behind reading its messages.
	CloseTooSlow = 4003
)

// Asset is a media file a player downloads and caches.
type Asset struct {
	ID    string `json:"id"`     // sha256 hex of the stored file
	Kind  string `json:"kind"`   // KindImage or KindVideo
	Ext   string `json:"ext"`    // "jpg", "png", "webp", "mp4"
	Bytes int64  `json:"bytes"`  // size of the stored file
	DurMS int64  `json:"dur_ms"` // videos: from ffprobe; images: 0
}

// FileName is the asset's name in a cache or store: "<id>.<ext>".
func (a Asset) FileName() string { return a.ID + "." + a.Ext }

// Item is one slide of a playlist.
type Item struct {
	AssetID string `json:"asset_id"`
	DurMS   int64  `json:"dur_ms"` // on-screen time, >= MinItemDurMS
	Fit     string `json:"fit"`    // FitCover or FitContain
}

// Playlist is a looping slideshow anchored to a point in server time.
type Playlist struct {
	// EpochMS is the server time (ms since the Unix epoch) at which
	// Items[0] starts cycle 0. It is fixed when the operator starts the
	// playlist, so every display, including one that reconnects later,
	// computes the same position.
	EpochMS int64   `json:"epoch_ms"`
	Items   []Item  `json:"items"`
	Assets  []Asset `json:"assets"` // every referenced asset, once
}

// Page is a web page: a display's content (a dashboard, say) or an
// intervention.
type Page struct {
	URL      string `json:"url"`      // http or https only
	Navigate bool   `json:"navigate"` // full WebView navigation instead of an iframe
}

// State is the complete effective state of one display. It is level
// triggered: applying the same state twice is harmless, and a player that
// reconnects simply receives the current one.
type State struct {
	// Version is the controller's global change counter at push time.
	Version    int64     `json:"version"`
	Mode       string    `json:"mode"`
	Playlist   *Playlist `json:"playlist,omitempty"`
	Page       *Page     `json:"page,omitempty"`
	BlankAsset *Asset    `json:"blank_asset,omitempty"` // nil means black
	FadeMS     int       `json:"fade_ms"`

	// Layer is LayerContent, LayerIntervention, or LayerFallback.
	Layer string `json:"layer"`
	// Content is the content an intervention covers, for the player to
	// show if the intervention fails. It is set only on an intervention,
	// and only when the display has content; its Layer is LayerContent and
	// its Version, Content, and Fallback are empty.
	Content *State `json:"content,omitempty"`
	// Fallback is the organization's fallback graphic, shown when nothing
	// is set and when content fails. Nil means black. It is on every
	// state, so the player always has it cached.
	Fallback *Asset `json:"fallback,omitempty"`
}

// Fade returns the transition duration, substituting the default for zero.
func (s State) Fade() int {
	if s.FadeMS <= 0 {
		return DefaultFadeMS
	}
	return s.FadeMS
}

// SameContent reports whether two states would show the same thing, ignoring
// Version. Re-applying a state for which this is true must be a no-op.
func SameContent(a, b State) bool {
	a.Version, b.Version = 0, 0
	a.FadeMS, b.FadeMS = a.Fade(), b.Fade()
	return reflect.DeepEqual(a, b)
}

// Assets returns every asset the state needs cached: what it shows, the
// content it covers, and the fallback graphic, each once.
func (s State) Assets() []Asset {
	var out []Asset
	seen := map[string]bool{}
	add := func(as ...Asset) {
		for _, a := range as {
			if !seen[a.ID] {
				seen[a.ID] = true
				out = append(out, a)
			}
		}
	}
	var walk func(State)
	walk = func(s State) {
		if s.Mode == ModePlaylist && s.Playlist != nil {
			add(s.Playlist.Assets...)
		}
		if s.Mode == ModeBlank && s.BlankAsset != nil {
			add(*s.BlankAsset)
		}
	}
	walk(s)
	if s.Content != nil {
		walk(*s.Content)
	}
	if s.Fallback != nil {
		add(*s.Fallback)
	}
	return out
}

// Validate reports a state a player cannot show.
func (s State) Validate() error {
	if err := s.validateShown(); err != nil {
		return err
	}
	if s.Fallback != nil && s.Fallback.Kind != KindImage {
		return fmt.Errorf("fallback asset %s is a %s, not an image", s.Fallback.ID, s.Fallback.Kind)
	}
	switch s.Layer {
	case LayerContent:
		if s.Mode == ModeBlank {
			return fmt.Errorf("content cannot be blank")
		}
	case LayerIntervention:
	case LayerFallback:
		if s.Mode != ModeBlank {
			return fmt.Errorf("the fallback layer must be blank, not %q", s.Mode)
		}
	default:
		return fmt.Errorf("unknown layer %q", s.Layer)
	}
	if s.Content != nil {
		c := s.Content
		switch {
		case s.Layer != LayerIntervention:
			return fmt.Errorf("only an intervention covers content")
		case c.Layer != LayerContent || c.Mode == ModeBlank:
			return fmt.Errorf("covered content must be a content playlist or page")
		case c.Content != nil || c.Fallback != nil || c.Version != 0:
			return fmt.Errorf("covered content must not carry content, a fallback, or a version")
		}
		if err := c.validateShown(); err != nil {
			return fmt.Errorf("covered content: %w", err)
		}
	}
	return nil
}

// validateShown checks the mode and what it shows.
func (s State) validateShown() error {
	if s.FadeMS < 0 {
		return fmt.Errorf("fade_ms %d is negative", s.FadeMS)
	}
	switch s.Mode {
	case ModePlaylist:
		if s.Playlist == nil {
			return fmt.Errorf("mode %q without a playlist", s.Mode)
		}
		return s.Playlist.Validate()
	case ModePage:
		if s.Page == nil {
			return fmt.Errorf("mode %q without a page", s.Mode)
		}
		return ValidatePageURL(s.Page.URL)
	case ModeBlank:
		if s.BlankAsset != nil && s.BlankAsset.Kind != KindImage {
			return fmt.Errorf("blank asset %s is a %s, not an image", s.BlankAsset.ID, s.BlankAsset.Kind)
		}
		return nil
	default:
		return fmt.Errorf("unknown mode %q", s.Mode)
	}
}

// Validate reports a playlist that is empty, has an item shorter than
// MinItemDurMS or with an unknown fit, or references an asset missing from
// its manifest.
func (p Playlist) Validate() error {
	if len(p.Items) == 0 {
		return fmt.Errorf("playlist has no items")
	}
	have := make(map[string]bool, len(p.Assets))
	for _, a := range p.Assets {
		if have[a.ID] {
			return fmt.Errorf("asset %s appears twice in the manifest", a.ID)
		}
		have[a.ID] = true
	}
	for i, it := range p.Items {
		if it.DurMS < MinItemDurMS {
			return fmt.Errorf("item %d: duration %dms is under %dms", i, it.DurMS, MinItemDurMS)
		}
		if it.Fit != FitCover && it.Fit != FitContain {
			return fmt.Errorf("item %d: unknown fit %q", i, it.Fit)
		}
		if !have[it.AssetID] {
			return fmt.Errorf("item %d: asset %s is not in the manifest", i, it.AssetID)
		}
	}
	return nil
}

// ValidatePageURL accepts only absolute http and https URLs with a host.
// Anything else (javascript:, file:, data:, a relative path) is refused,
// because a takeover URL is loaded into a window that is otherwise trusted.
func ValidatePageURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("page url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("page url scheme %q is not http or https", u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("page url %q has no host", raw)
	}
	return nil
}

// Position returns which item of p is on screen at server time nowMS and how
// far into it, in milliseconds.
//
// The playlist loops from p.EpochMS, in both directions: a time before the
// epoch is that far back in the cycle, so a display whose clock is behind
// (a board without a real-time clock, booted offline) still advances
// instead of holding the first item. A playlist with no positive total duration returns (0, 0)
// rather than dividing by zero, and items with a non-positive duration are
// never on screen.
//
// shell.js implements the same function; the test vectors in this package's
// tests are the contract between the two.
func Position(p Playlist, nowMS int64) (idx int, offsetMS int64) {
	var total int64
	for _, it := range p.Items {
		if it.DurMS > 0 {
			total += it.DurMS
		}
	}
	if total <= 0 {
		return 0, 0
	}
	t := (nowMS - p.EpochMS) % total
	if t < 0 {
		t += total
	}
	for i, it := range p.Items {
		if it.DurMS <= 0 {
			continue
		}
		if t < it.DurMS {
			return i, t
		}
		t -= it.DurMS
	}
	// Unreachable: t < total and the loop consumed total.
	return 0, 0
}
