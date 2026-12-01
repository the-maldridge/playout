// Package media turns uploads into playable assets: images are checked and
// resized with ffmpeg to fit MaxImageWidth x MaxImageHeight (stored as they
// are if they fit, or without ffmpeg), videos are transcoded with ffmpeg to
// H.264/AAC MP4 and measured with ffprobe.
//
// It imports no framework packages. Storage and bookkeeping arrive through
// the Blobs and Sink interfaces, which the media module adapts from
// webapp/blob and the service.
package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// MaxImageBytes is the largest image accepted (DESIGN §5.5).
const MaxImageBytes = 25 << 20

// DefaultTranscodeTimeout bounds one ffmpeg run.
const DefaultTranscodeTimeout = 2 * time.Hour

// AssetKeyPrefix is where finished assets live in the blob store; an
// asset's key is AssetKeyPrefix + "<sha256>.<ext>".
const AssetKeyPrefix = "assets/"

// UploadKeyPrefix is where uploads wait for processing.
const UploadKeyPrefix = "uploads"

// AssetKey returns the blob key of a finished asset.
func AssetKey(sha, ext string) string { return AssetKeyPrefix + sha + "." + ext }

// Image types accepted, by sniffed content type. A resized image keeps its
// type.
var imageExt = map[string]string{
	"image/jpeg": "jpg",
	"image/png":  "png",
	"image/webp": "webp",
}

// ContentType returns the media type a finished asset is served with.
func ContentType(ext string) string {
	switch ext {
	case "jpg":
		return "image/jpeg"
	case "png":
		return "image/png"
	case "webp":
		return "image/webp"
	case "mp4":
		return "video/mp4"
	}
	return "application/octet-stream"
}

// BlobInfo is what the worker needs to know about a stored object.
type BlobInfo struct {
	Key         string
	SHA256      string
	ContentType string // sniffed from the bytes
	Size        int64
}

// Blobs is the object storage the worker reads uploads from and writes
// assets to.
type Blobs interface {
	Stat(ctx context.Context, key string) (BlobInfo, error) // fs.ErrNotExist when missing
	Open(ctx context.Context, key string) (io.ReadCloser, error)
	Put(ctx context.Context, key string, r io.Reader, contentType string) (BlobInfo, error)
	Delete(ctx context.Context, key string) error
}

// Result describes a finished asset.
type Result struct {
	SHA256       string // of the stored file
	SourceSHA256 string // of the upload
	Kind         string // "image" or "video"
	Ext          string
	Bytes        int64
	DurMS        int64
	// Width and Height are an image's size as shown (after its EXIF
	// orientation); 0 when it could not be measured, and for videos.
	Width, Height int
}

// Sink records the outcome of processing.
type Sink interface {
	// Duplicate reports whether a ready asset was made from an upload
	// with this hash; if so it has removed the processing row.
	Duplicate(ctx context.Context, assetID uint, sourceSHA string) (bool, error)
	Finish(ctx context.Context, assetID uint, r Result) error
	Fail(ctx context.Context, assetID uint, msg string) error
	// Refit records a ready image's size and, if r.SHA256 is not its
	// stored file's, makes r its stored file. It returns
	// ErrContentExists if another asset has r's content.
	Refit(ctx context.Context, assetID uint, r Result) error
}

// Job is one upload to process, or, with Refit set, a ready image in the
// store to measure and resize.
type Job struct {
	AssetID   uint
	UploadKey string
	Refit     *Stored
}

// Config configures processing.
type Config struct {
	FFmpeg  string // binary; empty means "ffmpeg" on PATH
	FFprobe string // binary; empty means "ffprobe" on PATH
	// WorkDir holds temporary files while transcoding. It should be on
	// the same disk as the store, not a tmpfs: videos are large.
	WorkDir          string
	TranscodeTimeout time.Duration
	Logger           *slog.Logger
	// MaxImageWidth and MaxImageHeight bound a stored image; 0 means
	// the package's MaxImageWidth and MaxImageHeight.
	MaxImageWidth, MaxImageHeight int
}

// Processor processes one job at a time.
type Processor struct {
	cfg     Config
	blobs   Blobs
	sink    Sink
	log     *slog.Logger
	noTools sync.Once // the warning that images are not resized
}

// NewProcessor returns a processor. It creates WorkDir.
func NewProcessor(cfg Config, blobs Blobs, sink Sink) (*Processor, error) {
	if cfg.WorkDir == "" {
		return nil, errors.New("media: a work directory is required")
	}
	if err := os.MkdirAll(cfg.WorkDir, 0o750); err != nil {
		return nil, fmt.Errorf("media: work directory: %w", err)
	}
	if cfg.TranscodeTimeout <= 0 {
		cfg.TranscodeTimeout = DefaultTranscodeTimeout
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Processor{cfg: cfg, blobs: blobs, sink: sink, log: log}, nil
}

// failure is an error the operator should read; anything else is reported
// as an internal error.
type failure struct{ msg string }

func (f failure) Error() string { return f.msg }

func failf(format string, args ...any) error { return failure{fmt.Sprintf(format, args...)} }

// Process finishes or fails one job. It returns an error only when the
// outcome could not be recorded or ctx ended: the asset then stays
// processing and is retried when the controller next starts.
func (p *Processor) Process(ctx context.Context, job Job) error {
	if job.Refit != nil {
		// A ready asset stays ready, as it is, whatever happens here.
		if err := p.refit(ctx, job); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			p.log.Warn("could not resize a stored image; it stays as it is", "asset", job.AssetID, "error", err)
		}
		return nil
	}
	err := p.process(ctx, job)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	msg := "internal error while processing; see the controller log"
	var f failure
	if errors.As(err, &f) {
		msg = f.msg
	} else {
		p.log.Error("media processing failed", "asset", job.AssetID, "error", err)
	}
	if ferr := p.sink.Fail(ctx, job.AssetID, msg); ferr != nil {
		return ferr
	}
	if job.UploadKey != "" {
		p.blobs.Delete(ctx, job.UploadKey)
	}
	return nil
}

func (p *Processor) process(ctx context.Context, job Job) error {
	if job.UploadKey == "" {
		return failf("the upload is missing")
	}
	up, err := p.blobs.Stat(ctx, job.UploadKey)
	if errors.Is(err, fs.ErrNotExist) {
		return failf("the upload is missing")
	}
	if err != nil {
		return err
	}
	if up.Size == 0 {
		return failf("the file is empty")
	}
	dup, err := p.sink.Duplicate(ctx, job.AssetID, up.SHA256)
	if err != nil {
		return err
	}
	if dup {
		p.log.Info("upload is a duplicate of an existing asset", "asset", job.AssetID, "sha256", up.SHA256)
		p.blobs.Delete(ctx, job.UploadKey)
		return nil
	}

	var res Result
	if ext, ok := imageExt[mediaType(up.ContentType)]; ok {
		res, err = p.image(ctx, job, up, ext)
	} else {
		res, err = p.video(ctx, job, up)
	}
	if err != nil {
		return err
	}
	if err := p.sink.Finish(ctx, job.AssetID, res); err != nil {
		return err
	}
	p.blobs.Delete(ctx, job.UploadKey)
	p.log.Info("asset ready", "asset", job.AssetID, "kind", res.Kind, "bytes", res.Bytes, "dur_ms", res.DurMS)
	return nil
}

func mediaType(ct string) string {
	t, _, _ := strings.Cut(ct, ";")
	return strings.ToLower(strings.TrimSpace(t))
}

func (p *Processor) image(ctx context.Context, job Job, up BlobInfo, ext string) (Result, error) {
	if up.Size > MaxImageBytes {
		return Result{}, failf("the image is %s; images may be at most %s", humanBytes(up.Size), humanBytes(MaxImageBytes))
	}
	f, err := p.fitImage(ctx, job.AssetID, up.Key, ext)
	defer f.cleanup()
	if err != nil {
		return Result{}, err
	}
	if f.path != "" {
		sum, size, err := p.storeFile(ctx, f.path, ext)
		if err != nil {
			return Result{}, err
		}
		p.log.Info("image resized", "asset", job.AssetID,
			"from", fmt.Sprintf("%dx%d", f.origW, f.origH), "to", fmt.Sprintf("%dx%d", f.w, f.h),
			"bytes_before", up.Size, "bytes_after", size)
		return Result{SHA256: sum, SourceSHA256: up.SHA256, Kind: "image", Ext: ext, Bytes: size, Width: f.w, Height: f.h}, nil
	}
	r, err := p.blobs.Open(ctx, up.Key)
	if err != nil {
		return Result{}, err
	}
	defer r.Close()
	stored, err := p.blobs.Put(ctx, AssetKey(up.SHA256, ext), r, ContentType(ext))
	if err != nil {
		return Result{}, err
	}
	if stored.SHA256 != up.SHA256 {
		return Result{}, fmt.Errorf("media: copied image hash %s differs from upload %s", stored.SHA256, up.SHA256)
	}
	return Result{SHA256: stored.SHA256, SourceSHA256: up.SHA256, Kind: "image", Ext: ext, Bytes: stored.Size, Width: f.w, Height: f.h}, nil
}

// tool finds ffmpeg or ffprobe. ct is the upload's type, for the message
// an operator sees when the tool is missing.
func (p *Processor) tool(name, configured, ct string) (string, error) {
	bin := orDefault(configured, name)
	path, err := exec.LookPath(bin)
	if err != nil {
		return "", failf("this is not a JPEG, PNG, or WebP image (it looks like %s), and video uploads need %s, which was not found (%q). Install ffmpeg or set PLAYOUT_%s",
			describeType(ct), name, bin, strings.ToUpper(name))
	}
	return path, nil
}

func describeType(ct string) string {
	if ct == "" {
		return "something else"
	}
	return ct
}

func (p *Processor) video(ctx context.Context, job Job, up BlobInfo) (Result, error) {
	ffmpeg, err := p.tool("ffmpeg", p.cfg.FFmpeg, up.ContentType)
	if err != nil {
		return Result{}, err
	}
	ffprobe, err := p.tool("ffprobe", p.cfg.FFprobe, up.ContentType)
	if err != nil {
		return Result{}, err
	}

	dir, err := os.MkdirTemp(p.cfg.WorkDir, fmt.Sprintf("asset-%d-", job.AssetID))
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(dir)
	in, out := filepath.Join(dir, "in"), filepath.Join(dir, "out.mp4")
	if err := p.download(ctx, up.Key, in); err != nil {
		return Result{}, err
	}

	streams, err := run(ctx, time.Minute, ffprobe, "-v", "error", "-select_streams", "v",
		"-show_entries", "stream=codec_type", "-of", "csv=p=0", in)
	if err != nil || !strings.Contains(streams, "video") {
		return Result{}, failf("this is not a supported image (JPEG, PNG, WebP) or a video ffmpeg can read (detected type: %s)", describeType(up.ContentType))
	}

	if _, err := run(ctx, p.cfg.TranscodeTimeout, ffmpeg, transcodeArgs(in, out)...); err != nil {
		var f failure
		if errors.As(err, &f) {
			return Result{}, failf("transcoding failed: %s", f.msg)
		}
		return Result{}, err
	}

	durOut, err := run(ctx, time.Minute, ffprobe, "-v", "error", "-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1", out)
	if err != nil {
		return Result{}, failf("could not measure the transcoded video: %v", err)
	}
	secs, err := strconv.ParseFloat(strings.TrimSpace(durOut), 64)
	if err != nil || secs <= 0 {
		return Result{}, failf("the transcoded video has no duration (ffprobe said %q)", strings.TrimSpace(durOut))
	}

	sum, size, err := p.storeFile(ctx, out, "mp4")
	if err != nil {
		return Result{}, err
	}
	return Result{
		SHA256: sum, SourceSHA256: up.SHA256, Kind: "video", Ext: "mp4",
		Bytes: size, DurMS: int64(secs*1000 + 0.5),
	}, nil
}

// transcodeArgs is DESIGN §5.5's command, plus: no stdin, overwrite, the
// first video and (if any) first audio stream only, and an even height,
// which yuv420p requires.
func transcodeArgs(in, out string) []string {
	return []string{
		"-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-i", in,
		"-map", "0:v:0", "-map", "0:a:0?",
		"-c:v", "libx264", "-profile:v", "high", "-pix_fmt", "yuv420p",
		"-vf", "scale=-2:'min(1080,trunc(ih/2)*2)'",
		"-c:a", "aac", "-b:a", "128k",
		"-movflags", "+faststart",
		out,
	}
}

func (p *Processor) download(ctx context.Context, key, path string) error {
	r, err := p.blobs.Open(ctx, key)
	if err != nil {
		return err
	}
	defer r.Close()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// run executes a tool and returns its stdout. A non-zero exit is a failure
// carrying the end of stderr.
func run(ctx context.Context, timeout time.Duration, bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &limited{w: &stderr, n: 64 << 10}
	err := cmd.Run()
	if err == nil {
		return stdout.String(), nil
	}
	if ctx.Err() == context.DeadlineExceeded {
		return "", failf("%s took longer than %s", filepath.Base(bin), timeout)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 400 {
			msg = "…" + msg[len(msg)-400:]
		}
		if msg == "" {
			msg = exit.String()
		}
		return "", failure{msg}
	}
	return "", err
}

// limited keeps at most n bytes and discards the rest.
type limited struct {
	w io.Writer
	n int
}

func (l *limited) Write(p []byte) (int, error) {
	k := min(len(p), l.n)
	if k > 0 {
		l.w.Write(p[:k])
		l.n -= k
	}
	return len(p), nil
}

func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func humanBytes(n int64) string {
	const mb = 1 << 20
	if n >= mb {
		return fmt.Sprintf("%.1f MB", float64(n)/mb)
	}
	return fmt.Sprintf("%d KB", (n+1023)/1024)
}
