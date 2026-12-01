package controller

import (
	"bytes"
	"image/jpeg"
	"testing"

	"github.com/the-maldridge/webapp/blob"
	"github.com/the-maldridge/webapp/webapptest"

	"github.com/the-maldridge/playout/internal/controller/service"
	"github.com/the-maldridge/playout/internal/proto"
)

// TestUploadResizesImages: a photo larger than 1920x1080 is stored resized
// and its size recorded; one that fits is stored as uploaded.
func TestUploadResizesImages(t *testing.T) {
	testClip(t) // skips without ffmpeg
	a := newTestApp(t)
	signInAdmin(t, a)
	big, small := testJPEG(t, 2400, 1600, 30), testJPEG(t, 640, 360, 90)
	webapptest.Body(t, uploadFiles(t, a, upload{"big.jpg", big}, upload{"small.jpg", small}))
	library(t, a).Wait()
	got := assets(t, a)

	b := got["big.jpg"]
	if !b.Ready() || *b.SourceSHA256 != hexSum(big) || *b.SHA256 == hexSum(big) || b.Width != 1620 || b.Height != 1080 {
		t.Errorf("big: %+v", b)
	}
	s := got["small.jpg"]
	if !s.Ready() || *s.SHA256 != hexSum(small) || s.Width != 640 || s.Height != 360 {
		t.Errorf("small: %+v", s)
	}
}

// TestRefitStoredImages: an image stored before ingest resized them (no
// recorded size) is resized on start, and the displays showing it get the
// new file.
func TestRefitStoredImages(t *testing.T) {
	testClip(t) // skips without ffmpeg
	la := newLiveApp(t)

	// Store a large image the way an older controller did: as uploaded,
	// with no size.
	big := testJPEG(t, 3000, 2000, 40)
	lib := library(t, la.App)
	store, err := blob.NewFS(la.cfg.MediaDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.Put(t.Context(), "assets/"+hexSum(big)+".jpg", bytes.NewReader(big), blob.PutOptions{ContentType: "image/jpeg"}); err != nil {
		t.Fatal(err)
	}
	asset, err := la.svc.CreateAsset(t.Context(), "old.jpg", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := la.svc.FinishAsset(t.Context(), asset.ID, service.FinishedAsset{
		SHA256: hexSum(big), SourceSHA256: hexSum(big), Kind: proto.KindImage, Ext: "jpg", Bytes: int64(len(big)),
	}); err != nil {
		t.Fatal(err)
	}
	p, err := la.svc.CreatePlaylist(t.Context(), "Loop")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := la.svc.AddItem(t.Context(), p.ID, asset.ID, 0, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := la.svc.SetScope(t.Context(), "all", service.LayerContent, scopePlaylist(p.ID)); err != nil {
		t.Fatal(err)
	}
	signInAdmin(t, la.App)
	f := la.start(t, "east", createDisplay(t, la.App, "east"), nil)
	if st := f.state(t); st.Playlist.Items[0].AssetID != hexSum(big) {
		t.Fatalf("initial %+v", st.Playlist)
	}

	if n, err := lib.QueueUnmeasured(t.Context()); err != nil || n != 1 {
		t.Fatalf("queued %d, %v", n, err)
	}
	lib.Wait()
	st := f.state(t)
	got, err := la.svc.GetAsset(t.Context(), asset.ID)
	if err != nil {
		t.Fatal(err)
	}
	if *got.SHA256 == hexSum(big) || got.Width != 1620 || got.Height != 1080 || *got.SourceSHA256 != hexSum(big) {
		t.Fatalf("asset %+v", got)
	}
	if st.Playlist.Items[0].AssetID != *got.SHA256 {
		t.Errorf("pushed %s, want %s", st.Playlist.Items[0].AssetID, *got.SHA256)
	}
	resp := la.Get("/media/" + *got.SHA256 + ".jpg")
	body := webapptest.Body(t, resp)
	if c, err := jpeg.DecodeConfig(bytes.NewReader([]byte(body))); err != nil || c.Width != 1620 {
		t.Errorf("served %d: %dx%d (%v)", resp.StatusCode, c.Width, c.Height, err)
	}
	if _, err := store.Stat(t.Context(), "assets/"+hexSum(big)+".jpg"); err == nil {
		t.Error("the original file is still stored")
	}

	// Measured now: nothing to queue on the next start.
	if n, _ := lib.QueueUnmeasured(t.Context()); n != 0 {
		t.Errorf("queued %d again", n)
	}
}
