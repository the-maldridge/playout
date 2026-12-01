package media

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"testing"
)

// withOrientation returns a JPEG with an EXIF block holding orientation o,
// in the given byte order, inserted after SOI.
func withOrientation(t *testing.T, jpg []byte, o int, bo binary.ByteOrder) []byte {
	t.Helper()
	var tiff bytes.Buffer
	if bo == binary.LittleEndian {
		tiff.WriteString("II")
	} else {
		tiff.WriteString("MM")
	}
	put := func(v any) { binary.Write(&tiff, bo, v) }
	put(uint16(42))
	put(uint32(8)) // IFD0 offset
	put(uint16(2)) // entries: one before Orientation, to be skipped
	put(uint16(0x010F))
	put(uint16(2)) // ASCII
	put(uint32(4))
	tiff.WriteString("cam\x00")
	put(uint16(0x0112))
	put(uint16(3)) // SHORT
	put(uint32(1))
	put(uint16(o))
	put(uint16(0))
	put(uint32(0)) // no next IFD
	app1 := append([]byte("Exif\x00\x00"), tiff.Bytes()...)
	seg := []byte{0xFF, 0xE1, 0, 0}
	binary.BigEndian.PutUint16(seg[2:], uint16(len(app1)+2))
	out := append([]byte{}, jpg[:2]...)
	out = append(out, seg...)
	out = append(out, app1...)
	return append(out, jpg[2:]...)
}

// markedJPEG is w x h black with a white square in the top-left corner,
// so where that corner ends up shows how the image was turned.
func markedJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := range w {
		for y := range h {
			c := color.RGBA{0, 0, 0, 255}
			if x < w/4 && y < h/4 {
				c = color.RGBA{255, 255, 255, 255}
			}
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func stored(t *testing.T, blobs *memBlobs, key string) []byte {
	t.Helper()
	rc, err := blobs.Open(t.Context(), key)
	if err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	b, _ := io.ReadAll(rc)
	return b
}

func TestJPEGOrientation(t *testing.T) {
	base := markedJPEG(t, 8, 8)
	if o := jpegOrientation(bytes.NewReader(base)); o != 1 {
		t.Errorf("no EXIF: %d, want 1", o)
	}
	for _, bo := range []binary.ByteOrder{binary.BigEndian, binary.LittleEndian} {
		for o := 1; o <= 8; o++ {
			if got := jpegOrientation(bytes.NewReader(withOrientation(t, base, o, bo))); got != o {
				t.Errorf("%v orientation %d read as %d", bo, o, got)
			}
		}
	}
	for name, b := range map[string][]byte{
		"empty":        nil,
		"not a JPEG":   []byte("hello"),
		"truncated":    withOrientation(t, base, 6, binary.BigEndian)[:20],
		"out of range": withOrientation(t, base, 9, binary.BigEndian),
	} {
		if o := jpegOrientation(bytes.NewReader(b)); o != 1 {
			t.Errorf("%s: %d, want 1", name, o)
		}
	}
}

// TestImageResize: an image larger than the bounds is stored resized, in
// its own format, keeping its aspect; the upload's hash is kept as the
// source.
func TestImageResize(t *testing.T) {
	needFFmpeg(t)
	p, blobs, sink := newProc(t, Config{MaxImageWidth: 64, MaxImageHeight: 36})

	src := jpegBytes(t, 160, 80)
	blobs.add("uploads/j", src)
	if err := p.Process(t.Context(), Job{AssetID: 1, UploadKey: "uploads/j"}); err != nil {
		t.Fatal(err)
	}
	r, ok := sink.finished[1]
	if !ok {
		t.Fatalf("not finished; failed with %q", sink.failed[1])
	}
	if r.Kind != "image" || r.Ext != "jpg" || r.SourceSHA256 != sum(src) || r.SHA256 == r.SourceSHA256 || r.Width != 64 || r.Height != 32 {
		t.Errorf("result %+v", r)
	}
	out := stored(t, blobs, AssetKey(r.SHA256, "jpg"))
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(out))
	if err != nil || cfg.Width != 64 || cfg.Height != 32 || int64(len(out)) != r.Bytes {
		t.Errorf("stored JPEG %dx%d, %d bytes (%v)", cfg.Width, cfg.Height, len(out), err)
	}
	if blobs.has(AssetKey(sum(src), "jpg")) || blobs.has("uploads/j") {
		t.Error("the original was stored, or the upload kept")
	}

	// A PNG stays a PNG.
	img := image.NewNRGBA(image.Rect(0, 0, 100, 100))
	var buf bytes.Buffer
	png.Encode(&buf, img)
	blobs.add("uploads/p", buf.Bytes())
	if err := p.Process(t.Context(), Job{AssetID: 2, UploadKey: "uploads/p"}); err != nil {
		t.Fatal(err)
	}
	r = sink.finished[2]
	if r.Ext != "png" || r.Width != 36 || r.Height != 36 {
		t.Fatalf("PNG result %+v (failed %q)", r, sink.failed[2])
	}
	pc, err := png.DecodeConfig(bytes.NewReader(stored(t, blobs, AssetKey(r.SHA256, "png"))))
	if err != nil || pc.Width != 36 || pc.Height != 36 {
		t.Errorf("stored PNG %dx%d (%v)", pc.Width, pc.Height, err)
	}

	// The original uploaded again is recognised by its hash.
	blobs.add("uploads/j2", src)
	if err := p.Process(t.Context(), Job{AssetID: 3, UploadKey: "uploads/j2"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := sink.finished[3]; ok {
		t.Error("a repeat upload of a resized image was processed again")
	}
}

// TestImageThatFits is stored as uploaded, EXIF and all, and measured.
func TestImageThatFits(t *testing.T) {
	needFFmpeg(t)
	p, blobs, sink := newProc(t, Config{MaxImageWidth: 64, MaxImageHeight: 36})
	src := withOrientation(t, markedJPEG(t, 20, 40), 6, binary.BigEndian) // 40x20 as shown
	blobs.add("uploads/s", src)
	if err := p.Process(t.Context(), Job{AssetID: 1, UploadKey: "uploads/s"}); err != nil {
		t.Fatal(err)
	}
	r := sink.finished[1]
	if r.SHA256 != sum(src) || r.Width != 40 || r.Height != 20 {
		t.Errorf("result %+v (failed %q)", r, sink.failed[1])
	}
}

// TestImageOrientation: a resized JPEG is turned upright as its EXIF
// orientation says (the re-encoded file has no EXIF left to do it).
func TestImageOrientation(t *testing.T) {
	needFFmpeg(t)
	// Where the stored top-left corner is shown, for each orientation
	// (checked against ImageMagick's -auto-orient).
	corner := map[int]string{1: "TL", 2: "TR", 3: "BR", 4: "BL", 5: "TL", 6: "TR", 7: "BR", 8: "BL"}
	base := markedJPEG(t, 160, 80)
	for o := 1; o <= 8; o++ {
		p, blobs, sink := newProc(t, Config{MaxImageWidth: 40, MaxImageHeight: 40})
		blobs.add("uploads/o", withOrientation(t, base, o, binary.LittleEndian))
		if err := p.Process(t.Context(), Job{AssetID: 1, UploadKey: "uploads/o"}); err != nil {
			t.Fatal(err)
		}
		r, ok := sink.finished[1]
		if !ok {
			t.Fatalf("orientation %d: failed %q", o, sink.failed[1])
		}
		img, err := jpeg.Decode(bytes.NewReader(stored(t, blobs, AssetKey(r.SHA256, "jpg"))))
		if err != nil {
			t.Fatal(err)
		}
		b := img.Bounds()
		wantW, wantH := 40, 20
		if o >= 5 {
			wantW, wantH = 20, 40
		}
		if b.Dx() != wantW || b.Dy() != wantH || r.Width != wantW || r.Height != wantH {
			t.Errorf("orientation %d: stored %dx%d, result %dx%d, want %dx%d", o, b.Dx(), b.Dy(), r.Width, r.Height, wantW, wantH)
			continue
		}
		white := func(x, y int) bool {
			r, g, b, _ := img.At(x, y).RGBA()
			return r > 0xC000 && g > 0xC000 && b > 0xC000
		}
		at := map[string]bool{
			"TL": white(1, 1), "TR": white(b.Dx()-2, 1),
			"BL": white(1, b.Dy()-2), "BR": white(b.Dx()-2, b.Dy()-2),
		}
		for c, w := range at {
			if w != (c == corner[o]) {
				t.Errorf("orientation %d: white corners %v, want only %s", o, at, corner[o])
				break
			}
		}
	}
}

// TestRefit: a ready image already in the store is measured, and resized
// if it is too large; its old file goes once the new one is recorded.
func TestRefit(t *testing.T) {
	needFFmpeg(t)
	p, blobs, sink := newProc(t, Config{MaxImageWidth: 64, MaxImageHeight: 36})
	big, small := jpegBytes(t, 160, 80), jpegBytes(t, 32, 16)
	blobs.add(AssetKey(sum(big), "jpg"), big)
	blobs.add(AssetKey(sum(small), "jpg"), small)

	if err := p.Process(t.Context(), Job{AssetID: 1, Refit: &Stored{SHA256: sum(big), Ext: "jpg"}}); err != nil {
		t.Fatal(err)
	}
	rs := sink.refits[1]
	if len(rs) != 1 || rs[0].SHA256 == sum(big) || rs[0].Width != 64 || rs[0].Height != 32 || rs[0].Ext != "jpg" {
		t.Fatalf("refits %+v", rs)
	}
	if blobs.has(AssetKey(sum(big), "jpg")) || !blobs.has(AssetKey(rs[0].SHA256, "jpg")) {
		t.Error("the old file was kept or the new one not stored")
	}

	// One that fits is only measured.
	if err := p.Process(t.Context(), Job{AssetID: 2, Refit: &Stored{SHA256: sum(small), Ext: "jpg"}}); err != nil {
		t.Fatal(err)
	}
	if rs := sink.refits[2]; len(rs) != 1 || rs[0].SHA256 != sum(small) || rs[0].Width != 32 || rs[0].Height != 16 || rs[0].Bytes != int64(len(small)) {
		t.Errorf("refits %+v", rs)
	}
	if !blobs.has(AssetKey(sum(small), "jpg")) {
		t.Error("an image that fits lost its file")
	}

	// A resized file identical to another asset's: this one keeps its own
	// file, measured.
	other := jpegBytes(t, 200, 100)
	blobs.add(AssetKey(sum(other), "jpg"), other)
	sink.refitErr = ErrContentExists
	if err := p.Process(t.Context(), Job{AssetID: 3, Refit: &Stored{SHA256: sum(other), Ext: "jpg"}}); err != nil {
		t.Fatal(err)
	}
	if rs := sink.refits[3]; len(rs) != 1 || rs[0].SHA256 != sum(other) || rs[0].Width != 200 || rs[0].Height != 100 {
		t.Errorf("refits %+v", rs)
	}
	if !blobs.has(AssetKey(sum(other), "jpg")) {
		t.Error("the original was deleted after a conflict")
	}

	// A missing file is left alone.
	if err := p.Process(t.Context(), Job{AssetID: 4, Refit: &Stored{SHA256: sum([]byte("gone")), Ext: "jpg"}}); err != nil {
		t.Fatal(err)
	}
	if len(sink.refits[4]) != 0 || sink.failed[4] != "" {
		t.Error("a missing file was recorded")
	}
}

// TestImageWithoutFFmpeg is stored as uploaded, unmeasured.
func TestImageWithoutFFmpeg(t *testing.T) {
	p, blobs, sink := newProc(t, Config{FFmpeg: "/nonexistent/ffmpeg", FFprobe: "/nonexistent/ffprobe", MaxImageWidth: 8, MaxImageHeight: 8})
	src := jpegBytes(t, 32, 16)
	blobs.add("uploads/i", src)
	if err := p.Process(t.Context(), Job{AssetID: 1, UploadKey: "uploads/i"}); err != nil {
		t.Fatal(err)
	}
	if r := sink.finished[1]; r.SHA256 != sum(src) || r.Width != 0 || r.Height != 0 {
		t.Errorf("result %+v (failed %q)", r, sink.failed[1])
	}
	if p.CanFit() {
		t.Error("CanFit without ffmpeg")
	}
}
