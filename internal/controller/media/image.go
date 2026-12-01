package media

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Images are stored to fit within MaxImageWidth x MaxImageHeight, as they
// are shown. A camera photo is several times that, and a display's first
// draw of one (decoding and scaling it) stalls a slow display host for
// most of a second, while a 2 MB photo takes 40 MB decoded (NOTES, "Fades
// and large images").
const (
	MaxImageWidth  = 1920
	MaxImageHeight = 1080
)

// ErrContentExists is returned by Sink.Refit when another asset already
// has the resized file's content.
var ErrContentExists = errors.New("media: another asset has this content")

// Stored names an asset's file in the store.
type Stored struct {
	SHA256 string
	Ext    string
}

// fitted is what fitImage made of an image.
type fitted struct {
	path      string // the resized file; empty to keep the image as it is
	w, h      int    // the size of what is stored, as shown; 0 if unknown
	origW     int    // the image's own size, as shown; 0 if unknown
	origH     int
	cleanupFn func()
}

func (f fitted) cleanup() {
	if f.cleanupFn != nil {
		f.cleanupFn()
	}
}

// fitTools returns ffmpeg and ffprobe, or ok false if either is missing:
// images are then stored as uploaded (DESIGN 5.5: images work without
// ffmpeg).
func (p *Processor) fitTools() (ffmpeg, ffprobe string, ok bool) {
	ffmpeg, err := exec.LookPath(orDefault(p.cfg.FFmpeg, "ffmpeg"))
	if err != nil {
		return "", "", false
	}
	ffprobe, err = exec.LookPath(orDefault(p.cfg.FFprobe, "ffprobe"))
	if err != nil {
		return "", "", false
	}
	return ffmpeg, ffprobe, true
}

// CanFit reports whether images can be measured and resized (ffmpeg and
// ffprobe are available).
func (p *Processor) CanFit() bool {
	_, _, ok := p.fitTools()
	return ok
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// fitImage measures the image at key and, if it is larger than the
// configured bounds as shown (after its EXIF orientation), writes a copy
// resized to fit, in the same format, with the orientation applied. When
// it cannot (no ffmpeg, an image ffmpeg cannot read), the image is kept as
// it is and the reason logged: a large image still plays, only slowly.
// The error is for what the caller cannot recover from (the store, ctx).
func (p *Processor) fitImage(ctx context.Context, id uint, key, ext string) (fitted, error) {
	ffmpeg, ffprobe, ok := p.fitTools()
	if !ok {
		p.noTools.Do(func() {
			p.log.Warn("images are stored at full size: ffmpeg or ffprobe not found", "ffmpeg", orDefault(p.cfg.FFmpeg, "ffmpeg"))
		})
		return fitted{}, nil
	}
	dir, err := os.MkdirTemp(p.cfg.WorkDir, fmt.Sprintf("image-%d-", id))
	if err != nil {
		return fitted{}, err
	}
	f := fitted{cleanupFn: func() { os.RemoveAll(dir) }}
	in := filepath.Join(dir, "in."+ext)
	if err := p.download(ctx, key, in); err != nil {
		return f, err
	}

	dims, err := run(ctx, time.Minute, ffprobe, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=width,height", "-of", "csv=p=0", in)
	w, h, perr := parseDims(dims)
	if err != nil || perr != nil {
		if ctx.Err() != nil {
			return f, ctx.Err()
		}
		p.log.Warn("cannot measure an image; storing it as it is", "asset", id, "error", errors.Join(err, perr))
		return f, nil
	}
	orient := 1
	if ext == "jpg" {
		if fh, err := os.Open(in); err == nil {
			orient = jpegOrientation(fh)
			fh.Close()
		}
	}
	if orient >= 5 { // a quarter turn: shown on its side
		w, h = h, w
	}
	f.w, f.h, f.origW, f.origH = w, h, w, h
	maxW, maxH := p.maxImage()
	if w <= maxW && h <= maxH {
		return f, nil // fits: keep it as it is, EXIF and all
	}

	out := filepath.Join(dir, "out."+ext)
	if _, err := run(ctx, p.cfg.TranscodeTimeout, ffmpeg, fitArgs(in, out, ext, orient, maxW, maxH)...); err != nil {
		if ctx.Err() != nil {
			return f, ctx.Err()
		}
		p.log.Warn("cannot resize an image; storing it at full size", "asset", id, "size", fmt.Sprintf("%dx%d", w, h), "error", err)
		return f, nil
	}
	dims, err = run(ctx, time.Minute, ffprobe, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=width,height", "-of", "csv=p=0", out)
	ow, oh, perr := parseDims(dims)
	if err != nil || perr != nil {
		if ctx.Err() != nil {
			return f, ctx.Err()
		}
		p.log.Warn("cannot measure a resized image; storing the original", "asset", id, "error", errors.Join(err, perr))
		return f, nil
	}
	f.path, f.w, f.h = out, ow, oh
	return f, nil
}

func (p *Processor) maxImage() (int, int) {
	w, h := p.cfg.MaxImageWidth, p.cfg.MaxImageHeight
	if w <= 0 {
		w = MaxImageWidth
	}
	if h <= 0 {
		h = MaxImageHeight
	}
	return w, h
}

func parseDims(s string) (int, int, error) {
	a, b, ok := strings.Cut(strings.TrimSpace(s), ",")
	w, err1 := strconv.Atoi(a)
	h, err2 := strconv.Atoi(strings.TrimSpace(strings.Split(b, "\n")[0]))
	if !ok || err1 != nil || err2 != nil || w <= 0 || h <= 0 {
		return 0, 0, fmt.Errorf("ffprobe gave the size %q", strings.TrimSpace(s))
	}
	return w, h, nil
}

// fitArgs resizes in to fit maxW x maxH, keeping its aspect, after turning
// it upright. ffmpeg's own EXIF handling differs between versions (6.1
// applies it, 5.x does not), so it is turned off and the orientation
// applied here; a re-encoded file has no EXIF to rotate it again.
func fitArgs(in, out, ext string, orient, maxW, maxH int) []string {
	vf := fmt.Sprintf("scale=w=%d:h=%d:force_original_aspect_ratio=decrease:flags=lanczos", maxW, maxH)
	if o := orientFilter(orient); o != "" {
		vf = o + "," + vf
	}
	args := []string{
		"-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-noautorotate", "-i", in,
		"-map", "0:v:0", "-frames:v", "1", "-vf", vf,
	}
	switch ext {
	case "jpg":
		args = append(args, "-c:v", "mjpeg", "-q:v", "2")
	case "png":
		args = append(args, "-c:v", "png")
	case "webp":
		args = append(args, "-c:v", "libwebp", "-quality", "90")
	}
	return append(args, "-update", "1", out)
}

// orientFilter is the ffmpeg filter that shows an image with EXIF
// orientation o upright (checked against ImageMagick's -auto-orient).
func orientFilter(o int) string {
	switch o {
	case 2:
		return "hflip"
	case 3:
		return "hflip,vflip"
	case 4:
		return "vflip"
	case 5:
		return "transpose=0"
	case 6:
		return "transpose=1"
	case 7:
		return "transpose=3"
	case 8:
		return "transpose=2"
	}
	return ""
}

// jpegOrientation returns a JPEG's EXIF orientation, 1 to 8, or 1 when it
// has none or it cannot be read. EXIF comes before the image data, so at
// most the headers are read.
func jpegOrientation(r io.Reader) int {
	br := bufio.NewReader(io.LimitReader(r, 1<<20))
	var soi [2]byte
	if _, err := io.ReadFull(br, soi[:]); err != nil || soi != [2]byte{0xFF, 0xD8} {
		return 1
	}
	for {
		b, err := br.ReadByte()
		if err != nil || b != 0xFF {
			return 1
		}
		marker, err := br.ReadByte()
		for err == nil && marker == 0xFF { // fill bytes
			marker, err = br.ReadByte()
		}
		switch {
		case err != nil, marker == 0xD9, marker == 0xDA: // end, or the image data
			return 1
		case marker == 0x01, marker >= 0xD0 && marker <= 0xD7: // no length
			continue
		}
		var lb [2]byte
		if _, err := io.ReadFull(br, lb[:]); err != nil {
			return 1
		}
		n := int(binary.BigEndian.Uint16(lb[:])) - 2
		if n < 0 {
			return 1
		}
		seg := make([]byte, n)
		if _, err := io.ReadFull(br, seg); err != nil {
			return 1
		}
		if marker == 0xE1 && len(seg) >= 6 && string(seg[:6]) == "Exif\x00\x00" {
			return tiffOrientation(seg[6:])
		}
	}
}

// tiffOrientation reads the Orientation tag (0x0112) from the first IFD of
// an EXIF TIFF block.
func tiffOrientation(t []byte) int {
	if len(t) < 8 {
		return 1
	}
	var bo binary.ByteOrder
	switch string(t[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 1
	}
	if bo.Uint16(t[2:]) != 42 {
		return 1
	}
	off := uint64(bo.Uint32(t[4:]))
	if off < 8 || off+2 > uint64(len(t)) {
		return 1
	}
	n := uint64(bo.Uint16(t[off:]))
	for i := uint64(0); i < n; i++ {
		e := off + 2 + 12*i
		if e+12 > uint64(len(t)) {
			return 1
		}
		if bo.Uint16(t[e:]) != 0x0112 {
			continue
		}
		if bo.Uint16(t[e+2:]) != 3 { // SHORT
			return 1
		}
		if v := int(bo.Uint16(t[e+8:])); v >= 1 && v <= 8 {
			return v
		}
		return 1
	}
	return 1
}

// storeFile puts a finished file into the store under its hash.
func (p *Processor) storeFile(ctx context.Context, path, ext string) (sum string, size int64, err error) {
	sum, size, err = hashFile(path)
	if err != nil {
		return "", 0, err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	stored, err := p.blobs.Put(ctx, AssetKey(sum, ext), f, ContentType(ext))
	if err != nil {
		return "", 0, err
	}
	if stored.SHA256 != sum || stored.Size != size {
		return "", 0, fmt.Errorf("media: stored %s/%d differs from %s/%d", stored.SHA256, stored.Size, sum, size)
	}
	return sum, size, nil
}

// refit measures a ready image already in the store and, if it is too
// large, replaces its file with a resized one (Sink.Refit). Images
// uploaded before ingest resized them are refitted once, on the next
// start.
func (p *Processor) refit(ctx context.Context, job Job) error {
	st := *job.Refit
	key := AssetKey(st.SHA256, st.Ext)
	info, err := p.blobs.Stat(ctx, key)
	if errors.Is(err, fs.ErrNotExist) {
		p.log.Warn("a ready image's file is missing from the store", "asset", job.AssetID, "key", key)
		return nil
	}
	if err != nil {
		return err
	}
	f, err := p.fitImage(ctx, job.AssetID, key, st.Ext)
	defer f.cleanup()
	if err != nil {
		return err
	}
	if f.origW == 0 {
		return nil // not measured; tried again on the next start
	}
	if f.path != "" {
		sum, size, err := p.storeFile(ctx, f.path, st.Ext)
		if err != nil {
			return err
		}
		err = p.sink.Refit(ctx, job.AssetID, Result{SHA256: sum, Kind: "image", Ext: st.Ext, Bytes: size, Width: f.w, Height: f.h})
		switch {
		case err == nil:
			p.blobs.Delete(ctx, key)
			p.log.Info("stored image resized", "asset", job.AssetID,
				"from", fmt.Sprintf("%dx%d", f.origW, f.origH), "to", fmt.Sprintf("%dx%d", f.w, f.h),
				"bytes_before", info.Size, "bytes_after", size)
			return nil
		case errors.Is(err, ErrContentExists):
			// The resized file is another asset's (and its blob): keep
			// this one as it is.
			p.log.Warn("a resized image is identical to another asset; keeping it at full size", "asset", job.AssetID, "sha256", sum)
		default:
			p.blobs.Delete(ctx, AssetKey(sum, st.Ext))
			return err
		}
	}
	return p.sink.Refit(ctx, job.AssetID, Result{SHA256: st.SHA256, Kind: "image", Ext: st.Ext, Bytes: info.Size, Width: f.origW, Height: f.origH})
}
