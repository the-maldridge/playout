package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// memBlobs is an in-memory Blobs.
type memBlobs struct {
	mu   sync.Mutex
	objs map[string][]byte
	ct   map[string]string
}

func newMem() *memBlobs { return &memBlobs{objs: map[string][]byte{}, ct: map[string]string{}} }

func sum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func (m *memBlobs) add(key string, b []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objs[key] = b
	m.ct[key] = http.DetectContentType(b)
}

func (m *memBlobs) Stat(_ context.Context, key string) (BlobInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objs[key]
	if !ok {
		return BlobInfo{}, fs.ErrNotExist
	}
	return BlobInfo{Key: key, SHA256: sum(b), ContentType: m.ct[key], Size: int64(len(b))}, nil
}

func (m *memBlobs) Open(_ context.Context, key string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objs[key]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (m *memBlobs) Put(_ context.Context, key string, r io.Reader, ct string) (BlobInfo, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return BlobInfo{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objs[key], m.ct[key] = b, ct
	return BlobInfo{Key: key, SHA256: sum(b), ContentType: ct, Size: int64(len(b))}, nil
}

func (m *memBlobs) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objs, key)
	return nil
}

func (m *memBlobs) has(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.objs[key]
	return ok
}

// recSink records outcomes; sources it has "seen" count as duplicates.
type recSink struct {
	mu       sync.Mutex
	finished map[uint]Result
	failed   map[uint]string
	known    map[string]bool
	refits   map[uint][]Result
	refitErr error // returned by the next Refit, once
}

func newSink() *recSink {
	return &recSink{finished: map[uint]Result{}, failed: map[uint]string{}, known: map[string]bool{}, refits: map[uint][]Result{}}
}

func (s *recSink) Refit(_ context.Context, id uint, r Result) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refitErr; err != nil {
		s.refitErr = nil
		return err
	}
	s.refits[id] = append(s.refits[id], r)
	return nil
}

func (s *recSink) Duplicate(_ context.Context, _ uint, src string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.known[src], nil
}

func (s *recSink) Finish(_ context.Context, id uint, r Result) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finished[id] = r
	s.known[r.SourceSHA256] = true
	return nil
}

func (s *recSink) Fail(_ context.Context, id uint, msg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed[id] = msg
	return nil
}

func jpegBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := range w {
		for y := range h {
			img.Set(x, y, color.RGBA{uint8(x), uint8(y), 128, 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// needFFmpeg skips a test that needs ffmpeg and ffprobe on PATH.
func needFFmpeg(t *testing.T) {
	t.Helper()
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("SKIP: %s not on PATH; install ffmpeg to run the video ingest tests", bin)
		}
	}
}

// clip makes a short test video with ffmpeg. Its height is odd on purpose:
// yuv420p needs an even one, which the transcode must produce.
func clip(t *testing.T, secs string) []byte {
	t.Helper()
	needFFmpeg(t)
	out := filepath.Join(t.TempDir(), "clip.mkv")
	cmd := exec.Command("ffmpeg", "-nostdin", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=duration="+secs+":size=321x241:rate=10",
		"-f", "lavfi", "-i", "sine=duration="+secs,
		"-c:v", "mpeg4", "-c:a", "pcm_s16le", out)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("making test clip: %v\n%s", err, b)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func newProc(t *testing.T, cfg Config) (*Processor, *memBlobs, *recSink) {
	t.Helper()
	cfg.WorkDir = t.TempDir()
	blobs, sink := newMem(), newSink()
	p, err := NewProcessor(cfg, blobs, sink)
	if err != nil {
		t.Fatal(err)
	}
	return p, blobs, sink
}

func TestImage(t *testing.T) {
	p, blobs, sink := newProc(t, Config{})
	img := jpegBytes(t, 32, 16)
	blobs.add("uploads/a", img)
	if err := p.Process(t.Context(), Job{AssetID: 1, UploadKey: "uploads/a"}); err != nil {
		t.Fatal(err)
	}
	r, ok := sink.finished[1]
	if !ok {
		t.Fatalf("not finished; failed with %q", sink.failed[1])
	}
	if r.Kind != "image" || r.Ext != "jpg" || r.SHA256 != sum(img) || r.SourceSHA256 != sum(img) || r.Bytes != int64(len(img)) || r.DurMS != 0 {
		t.Errorf("result %+v", r)
	}
	if !blobs.has(AssetKey(sum(img), "jpg")) || blobs.has("uploads/a") {
		t.Error("asset not stored or upload not removed")
	}

	// The same file again is a duplicate: no new asset, upload removed.
	blobs.add("uploads/b", img)
	if err := p.Process(t.Context(), Job{AssetID: 2, UploadKey: "uploads/b"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := sink.finished[2]; ok || sink.failed[2] != "" || blobs.has("uploads/b") {
		t.Errorf("duplicate: finished=%v failed=%q upload kept=%v", ok, sink.failed[2], blobs.has("uploads/b"))
	}
}

func TestImageTooLarge(t *testing.T) {
	p, blobs, sink := newProc(t, Config{})
	big := append(jpegBytes(t, 8, 8), make([]byte, MaxImageBytes)...)
	blobs.add("uploads/big", big)
	if err := p.Process(t.Context(), Job{AssetID: 1, UploadKey: "uploads/big"}); err != nil {
		t.Fatal(err)
	}
	if msg := sink.failed[1]; !strings.Contains(msg, "at most 25.0 MB") {
		t.Errorf("failure %q", msg)
	}
	if blobs.has("uploads/big") {
		t.Error("a failed upload was kept")
	}
}

func TestVideoWithoutFFmpeg(t *testing.T) {
	p, blobs, sink := newProc(t, Config{FFmpeg: "/nonexistent/ffmpeg", FFprobe: "/nonexistent/ffprobe"})
	// Bytes that sniff as video/mp4 without needing ffmpeg to make them.
	mp4 := append([]byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"), make([]byte, 64)...)
	blobs.add("uploads/v", mp4)
	if err := p.Process(t.Context(), Job{AssetID: 1, UploadKey: "uploads/v"}); err != nil {
		t.Fatal(err)
	}
	msg := sink.failed[1]
	if !strings.Contains(msg, "video uploads need ffmpeg") || !strings.Contains(msg, "video/mp4") || !strings.Contains(msg, "PLAYOUT_FFMPEG") {
		t.Errorf("failure %q", msg)
	}

	// Images still work.
	blobs.add("uploads/i", jpegBytes(t, 4, 4))
	if err := p.Process(t.Context(), Job{AssetID: 2, UploadKey: "uploads/i"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := sink.finished[2]; !ok {
		t.Errorf("image without ffmpeg failed: %q", sink.failed[2])
	}
}

func TestVideo(t *testing.T) {
	src := clip(t, "2")
	p, blobs, sink := newProc(t, Config{})
	blobs.add("uploads/v", src)
	if err := p.Process(t.Context(), Job{AssetID: 1, UploadKey: "uploads/v"}); err != nil {
		t.Fatal(err)
	}
	r, ok := sink.finished[1]
	if !ok {
		t.Fatalf("not finished; failed with %q", sink.failed[1])
	}
	if r.Kind != "video" || r.Ext != "mp4" || r.SourceSHA256 != sum(src) || r.SHA256 == r.SourceSHA256 {
		t.Errorf("result %+v", r)
	}
	if r.DurMS < 1900 || r.DurMS > 2200 {
		t.Errorf("duration %dms, want about 2000", r.DurMS)
	}
	key := AssetKey(r.SHA256, "mp4")
	if !blobs.has(key) || blobs.has("uploads/v") {
		t.Fatal("asset not stored or upload not removed")
	}
	info, _ := blobs.Stat(t.Context(), key)
	if info.ContentType != "video/mp4" || info.Size != r.Bytes {
		t.Errorf("stored %+v", info)
	}

	// The output really is H.264 in yuv420p with an even height.
	out := filepath.Join(t.TempDir(), "out.mp4")
	rc, _ := blobs.Open(t.Context(), key)
	b, _ := io.ReadAll(rc)
	os.WriteFile(out, b, 0o600)
	probe, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=codec_name,pix_fmt,height", "-of", "csv=p=0", out).Output()
	if err != nil || strings.TrimSpace(string(probe)) != "h264,240,yuv420p" {
		t.Errorf("transcoded stream %q (%v), want h264,240,yuv420p", probe, err)
	}

	// The same upload again is recognised before transcoding.
	blobs.add("uploads/v2", src)
	if err := p.Process(t.Context(), Job{AssetID: 2, UploadKey: "uploads/v2"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := sink.finished[2]; ok || sink.failed[2] != "" {
		t.Error("repeat video upload was processed again")
	}
}

func TestNotMedia(t *testing.T) {
	needFFmpeg(t)
	p, blobs, sink := newProc(t, Config{})
	blobs.add("uploads/t", []byte("hello, this is a text file and not a video\n"))
	if err := p.Process(t.Context(), Job{AssetID: 1, UploadKey: "uploads/t"}); err != nil {
		t.Fatal(err)
	}
	if msg := sink.failed[1]; !strings.Contains(msg, "not a supported image") || !strings.Contains(msg, "text/plain") {
		t.Errorf("failure %q", msg)
	}
}

func TestMissingUpload(t *testing.T) {
	p, _, sink := newProc(t, Config{})
	if err := p.Process(t.Context(), Job{AssetID: 1, UploadKey: "uploads/gone"}); err != nil {
		t.Fatal(err)
	}
	if sink.failed[1] != "the upload is missing" {
		t.Errorf("failure %q", sink.failed[1])
	}
}

func TestWorker(t *testing.T) {
	p, blobs, sink := newProc(t, Config{})
	blobs.add("uploads/1", jpegBytes(t, 3, 3))
	blobs.add("uploads/2", jpegBytes(t, 5, 5))
	w := NewWorker(p)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	w.Enqueue(Job{AssetID: 1, UploadKey: "uploads/1"}, Job{AssetID: 2, UploadKey: "uploads/2"})
	w.Wait()
	if len(sink.finished) != 2 {
		t.Errorf("finished %v, failed %v", sink.finished, sink.failed)
	}
	cancel()
	<-done
}
