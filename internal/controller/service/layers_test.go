package service

import (
	"errors"
	"testing"

	"github.com/the-maldridge/playout/internal/controller/models"
	"github.com/the-maldridge/playout/internal/proto"
)

func (f *fixture) valid(id string) proto.State {
	f.t.Helper()
	st := f.effective(id)
	if err := st.Validate(); err != nil {
		f.t.Fatalf("%s: invalid state %+v: %v", id, st, err)
	}
	return st
}

func (f *fixture) clearOn(key, layer string) bool {
	f.t.Helper()
	_, cleared, err := f.svc.ClearScope(f.ctx, key, layer)
	f.must(err)
	return cleared
}

// TestLayers checks that any intervention beats any content, that an
// intervention carries the content it covers, and that clearing either layer
// reveals what is under it.
func TestLayers(t *testing.T) {
	f := newFixture(t)
	f.display("hall", "lobby")
	f.display("door", "lobby")
	f.display("cafe", "")
	a, b := f.readyAsset("a", proto.KindImage, 0), f.readyAsset("b", proto.KindImage, 0)
	loop := f.playlist("Loop", a, b)
	alert := f.playlist("Alert", b)

	// Content: a slideshow everywhere, a dashboard on hall.
	f.setOn(ScopeAll, LayerContent, ScopeInput{Mode: proto.ModePlaylist, PlaylistID: loop})
	f.setOn(DisplayScope("hall"), LayerContent, f.page("https://dash.example/"))
	if st := f.valid("hall"); st.Layer != proto.LayerContent || pageOf(st) != "https://dash.example/" || st.Content != nil {
		t.Fatalf("hall content %+v", st)
	}
	loopState := f.valid("door")
	if loopState.Layer != proto.LayerContent || loopState.Mode != proto.ModePlaylist {
		t.Fatalf("door content %+v", loopState)
	}

	// A group takeover covers its members, the dashboard display included,
	// and carries each one's own content.
	f.setOn(f.gscope("lobby"), LayerIntervention, f.page("https://news.example/"))
	hall := f.valid("hall")
	if hall.Layer != proto.LayerIntervention || pageOf(hall) != "https://news.example/" ||
		hall.Content == nil || pageOf(*hall.Content) != "https://dash.example/" {
		t.Errorf("hall under takeover %+v", hall)
	}
	door := f.valid("door")
	if door.Content == nil || door.Content.Mode != proto.ModePlaylist || door.Content.Playlist.EpochMS != loopState.Playlist.EpochMS {
		t.Errorf("door under takeover %+v", door)
	}
	if st := f.valid("cafe"); st.Layer != proto.LayerContent {
		t.Errorf("cafe is not in the group: %+v", st)
	}

	// An intervention on all covers even a display's own content; the
	// narrower (group) intervention still wins over it.
	f.setOn(ScopeAll, LayerIntervention, ScopeInput{Mode: proto.ModePlaylist, PlaylistID: alert})
	if st := f.valid("cafe"); st.Layer != proto.LayerIntervention || st.Mode != proto.ModePlaylist || len(st.Playlist.Items) != 1 ||
		st.Content == nil || len(st.Content.Playlist.Items) != 2 {
		t.Errorf("cafe under an all intervention %+v", st)
	}
	if st := f.valid("hall"); pageOf(st) != "https://news.example/" {
		t.Errorf("the group intervention should beat the all one: %+v", st)
	}

	// Clearing the group intervention: the all intervention shows, covering
	// hall's dashboard.
	if !f.clearOn(f.gscope("lobby"), LayerIntervention) {
		t.Fatal("nothing cleared")
	}
	if st := f.valid("hall"); st.Layer != proto.LayerIntervention || st.Mode != proto.ModePlaylist || pageOf(*st.Content) != "https://dash.example/" {
		t.Errorf("hall under the all intervention %+v", st)
	}
	// Clearing it: back to each display's content, the epoch unchanged.
	f.clearOn(ScopeAll, LayerIntervention)
	if st := f.valid("hall"); st.Layer != proto.LayerContent || pageOf(st) != "https://dash.example/" {
		t.Errorf("hall after the interventions %+v", st)
	}
	if st := f.valid("door"); !proto.SameContent(st, loopState) {
		t.Errorf("door after the interventions %+v, want %+v", st, loopState)
	}

	// Clearing one layer leaves the other.
	f.setOn(DisplayScope("hall"), LayerIntervention, ScopeInput{Mode: proto.ModeBlank, BlankBlack: true})
	f.clearOn(DisplayScope("hall"), LayerContent)
	if st := f.valid("hall"); st.Mode != proto.ModeBlank || st.Content == nil || st.Content.Mode != proto.ModePlaylist {
		t.Errorf("hall with its content cleared %+v", st)
	}
	if f.clearOn(DisplayScope("hall"), LayerContent) {
		t.Error("cleared the content twice")
	}

	// An intervention with no content anywhere covers nothing.
	f.clearOn(ScopeAll, LayerContent)
	if st := f.valid("hall"); st.Content != nil {
		t.Errorf("covers %+v", st.Content)
	}
	// And nothing at all: the fallback.
	f.clearOn(DisplayScope("hall"), LayerIntervention)
	if st := f.valid("hall"); st.Layer != proto.LayerFallback || st.Mode != proto.ModeBlank || st.BlankAsset != nil {
		t.Errorf("hall with nothing set %+v", st)
	}

	// A playlist on both layers of one key is one key to push.
	f.setOn(ScopeAll, LayerContent, ScopeInput{Mode: proto.ModePlaylist, PlaylistID: loop})
	f.setOn(ScopeAll, LayerIntervention, ScopeInput{Mode: proto.ModePlaylist, PlaylistID: loop})
	if keys, err := f.svc.PlaylistScopes(f.ctx, loop); err != nil || len(keys) != 1 {
		t.Errorf("playlist scopes %v %v", keys, err)
	}
}

func TestLayerValidation(t *testing.T) {
	f := newFixture(t)
	f.display("a", "")
	img := f.readyAsset("img", proto.KindImage, 0)
	for name, tc := range map[string]struct {
		layer string
		in    ScopeInput
	}{
		"blank content":   {LayerContent, ScopeInput{Mode: proto.ModeBlank}},
		"unknown layer":   {"base", f.page("https://x.example/")},
		"black and image": {LayerIntervention, ScopeInput{Mode: proto.ModeBlank, BlankBlack: true, BlankAssetID: img.ID}},
	} {
		if _, err := f.svc.SetScope(f.ctx, ScopeAll, tc.layer, tc.in); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
	if _, _, err := f.svc.ClearScope(f.ctx, ScopeAll, "base"); !errors.Is(err, ErrInvalid) {
		t.Errorf("clear unknown layer: %v", err)
	}
}

func TestFallback(t *testing.T) {
	f := newFixture(t)
	f.display("a", "")
	logo := f.readyAsset("logo", proto.KindImage, 0)
	other := f.readyAsset("other", proto.KindImage, 0)
	clip := f.readyAsset("clip", proto.KindVideo, 3000)

	before := f.valid("a").Version
	v, err := f.svc.SetFallback(f.ctx, logo.ID)
	f.must(err)
	if v <= before {
		t.Errorf("setting the fallback did not bump: %d -> %d", before, v)
	}
	st := f.valid("a")
	if st.Layer != proto.LayerFallback || st.BlankAsset == nil || st.BlankAsset.ID != *logo.SHA256 || st.Fallback == nil || st.Version != v {
		t.Errorf("nothing set, with a fallback %+v", st)
	}
	if fa, err := f.svc.Fallback(f.ctx); err != nil || fa == nil || fa.ID != logo.ID {
		t.Errorf("Fallback() = %+v, %v", fa, err)
	}

	// A blank naming no image shows the fallback; black is black; an image
	// is that image. Every state carries the fallback.
	for name, tc := range map[string]struct {
		in   ScopeInput
		want *models.Asset
	}{
		"default": {ScopeInput{Mode: proto.ModeBlank}, logo},
		"black":   {ScopeInput{Mode: proto.ModeBlank, BlankBlack: true}, nil},
		"image":   {ScopeInput{Mode: proto.ModeBlank, BlankAssetID: other.ID}, other},
	} {
		f.setOn(ScopeAll, LayerIntervention, tc.in)
		st := f.valid("a")
		switch {
		case tc.want == nil && st.BlankAsset != nil,
			tc.want != nil && (st.BlankAsset == nil || st.BlankAsset.ID != *tc.want.SHA256):
			t.Errorf("%s: blank asset %+v", name, st.BlankAsset)
		}
		if st.Fallback == nil || st.Fallback.ID != *logo.SHA256 {
			t.Errorf("%s: fallback %+v", name, st.Fallback)
		}
	}
	f.setOn(ScopeAll, LayerIntervention, ScopeInput{Mode: proto.ModeBlank, BlankAssetID: other.ID})
	f.setOn(ScopeAll, LayerContent, f.page("https://x.example/"))
	if st := f.valid("a"); st.Fallback == nil || st.Content.Fallback != nil {
		t.Errorf("the fallback belongs on the outer state only: %+v", st)
	}
	if ids := len(f.valid("a").Assets()); ids != 2 {
		t.Errorf("a blank over a page with a fallback needs 2 assets, got %d", ids)
	}

	// The fallback cannot be deleted, and must be a ready image.
	if _, err := f.svc.DeleteAsset(f.ctx, logo.ID); !errors.Is(err, ErrInUse) {
		t.Errorf("delete the fallback: %v", err)
	}
	if _, err := f.svc.SetFallback(f.ctx, clip.ID); !errors.Is(err, ErrInvalid) {
		t.Errorf("video fallback: %v", err)
	}
	if _, err := f.svc.SetFallback(f.ctx, 9999); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing fallback: %v", err)
	}

	// Back to black.
	f.must(func() error { _, err := f.svc.SetFallback(f.ctx, 0); return err }())
	f.clearOn(ScopeAll, LayerIntervention)
	f.clearOn(ScopeAll, LayerContent)
	if st := f.valid("a"); st.BlankAsset != nil || st.Fallback != nil {
		t.Errorf("black fallback %+v", st)
	}
	if _, err := f.svc.DeleteAsset(f.ctx, logo.ID); err != nil {
		t.Errorf("delete the former fallback: %v", err)
	}
}

// TestBrokenInterventionShowsContent: an intervention that cannot be shown
// (reached by editing rows by hand) leaves the content showing.
func TestBrokenInterventionShowsContent(t *testing.T) {
	f := newFixture(t)
	f.display("a", "")
	f.setOn(ScopeAll, LayerContent, f.page("https://dash.example/"))
	f.setOn(ScopeAll, LayerIntervention, f.page("https://news.example/"))
	f.must(f.svc.db.Model(&models.Scope{}).Where("layer = ?", LayerIntervention).
		Updates(map[string]any{"mode": proto.ModePlaylist, "playlist_id": 9999}).Error)
	if st := f.valid("a"); st.Layer != proto.LayerContent || pageOf(st) != "https://dash.example/" {
		t.Errorf("got %+v", st)
	}
	// Broken content with no intervention shows the fallback.
	f.clearOn(ScopeAll, LayerIntervention)
	f.must(f.svc.db.Model(&models.Scope{}).Where("layer = ?", LayerContent).
		Updates(map[string]any{"mode": proto.ModePlaylist, "playlist_id": 9999}).Error)
	if st := f.valid("a"); st.Layer != proto.LayerFallback {
		t.Errorf("got %+v", st)
	}
}
