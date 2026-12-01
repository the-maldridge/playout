package service

import (
	"errors"
	"testing"

	"github.com/the-maldridge/playout/internal/proto"
)

// TestRefitAsset covers replacing a stored image with a resized one: the
// states showing it change, with a new version, and the upload's hash
// stays so a repeat upload of the original still finds the asset.
func TestRefitAsset(t *testing.T) {
	f := newFixture(t)
	f.display("d1")
	photo := f.readyAsset("photo", proto.KindImage, 0)
	other := f.readyAsset("other", proto.KindImage, 0)
	clip := f.readyAsset("clip", proto.KindVideo, 5000)
	f.set(ScopeAll, ScopeInput{Mode: proto.ModePlaylist, PlaylistID: f.playlist("p", photo)})
	before := f.effective("d1")

	// Measuring only: no new file, no new version.
	changed, err := f.svc.RefitAsset(f.ctx, photo.ID, FinishedAsset{SHA256: sum("photo"), Ext: "jpg", Bytes: 100, Width: 4000, Height: 3000})
	f.must(err)
	if changed {
		t.Error("recording a size reported a changed file")
	}
	if st := f.effective("d1"); st.Version != before.Version {
		t.Errorf("recording a size bumped the version %d -> %d", before.Version, st.Version)
	}
	a, err := f.svc.GetAsset(f.ctx, photo.ID)
	f.must(err)
	if a.Width != 4000 || a.Height != 3000 {
		t.Errorf("size %dx%d", a.Width, a.Height)
	}

	// A new file: the displays get it, with a new version.
	changed, err = f.svc.RefitAsset(f.ctx, photo.ID, FinishedAsset{SHA256: sum("photo, resized"), Ext: "jpg", Bytes: 40, Width: 1440, Height: 1080})
	f.must(err)
	if !changed {
		t.Error("a new file was not reported as a change")
	}
	after := f.effective("d1")
	if after.Version <= before.Version {
		t.Errorf("version %d -> %d, want an increase", before.Version, after.Version)
	}
	if got := after.Playlist.Items[0].AssetID; got != sum("photo, resized") {
		t.Errorf("the playlist plays %s, want the resized file", got)
	}
	if as := after.Playlist.Assets; len(as) != 1 || as[0].Bytes != 40 {
		t.Errorf("manifest %+v", as)
	}
	a, err = f.svc.GetAsset(f.ctx, photo.ID)
	f.must(err)
	if *a.SHA256 != sum("photo, resized") || *a.SourceSHA256 != sum("photo") || a.Width != 1440 || a.Height != 1080 || a.Bytes != 40 {
		t.Errorf("asset %+v", a)
	}

	// Another asset's content is refused, and nothing changes.
	v := f.effective("d1").Version
	_, err = f.svc.RefitAsset(f.ctx, photo.ID, FinishedAsset{SHA256: *other.SHA256, Ext: "jpg", Bytes: 100, Width: 10, Height: 10})
	if !errors.Is(err, ErrContentExists) {
		t.Errorf("another asset's content: %v, want ErrContentExists", err)
	}
	a, err = f.svc.GetAsset(f.ctx, photo.ID)
	f.must(err)
	if *a.SHA256 != sum("photo, resized") || f.effective("d1").Version != v {
		t.Error("a refused refit changed the asset or the version")
	}

	// Only ready images.
	if _, err := f.svc.RefitAsset(f.ctx, clip.ID, FinishedAsset{SHA256: sum("x"), Ext: "jpg", Bytes: 1}); !errors.Is(err, ErrInvalid) {
		t.Errorf("refitting a video: %v, want ErrInvalid", err)
	}
	if _, err := f.svc.RefitAsset(f.ctx, photo.ID, FinishedAsset{SHA256: sum("y"), Ext: "jpg", Bytes: 1, Width: -1}); !errors.Is(err, ErrInvalid) {
		t.Errorf("negative width: %v, want ErrInvalid", err)
	}
}
