package player

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/the-maldridge/playout/internal/proto"
)

// DefaultCacheLimit is the size above which unreferenced assets are removed
// (DESIGN 6.3).
const DefaultCacheLimit = 2 << 30

// cacheFile matches a cached asset's file name.
var cacheFile = regexp.MustCompile(`^([0-9a-f]{64})\.(jpg|png|webp|mp4)$`)

// Cache keeps the controller's assets on disk, as <dir>/<sha256>.<ext>,
// where the loopback server serves them from (DESIGN 6.3).
//
// A download goes to a .part file next to its destination, is checked
// against the asset's size and sha256, and is renamed into place only if it
// matches, so a file under its final name is always complete and correct.
// At most two downloads run at once; each is tried a few times before the
// fetch reports an error. Downloads run under the cache's own context, so a
// caller that stops waiting (its state was superseded) does not cancel one
// that another state may need.
type Cache struct {
	dir   string
	base  string // controller base URL, http(s)://host[:port][/prefix]
	token string
	hc    *http.Client
	log   *slog.Logger

	// Limit is the size above which GC removes unreferenced assets.
	Limit int64
	// Attempts per download, and the wait before the first retry (doubled
	// after each). Tests shorten them.
	Attempts  int
	RetryWait time.Duration

	ctx  context.Context
	stop context.CancelFunc
	sem  chan struct{}

	mu       sync.Mutex
	inflight map[string]*download // by file name
}

type download struct {
	done chan struct{}
	err  error
}

// NewCache returns a cache in dir that downloads from the controller at
// base with the display's token. hc may be nil.
func NewCache(dir, base, token string, hc *http.Client, log *slog.Logger) (*Cache, error) {
	if log == nil {
		log = slog.Default()
	}
	if hc == nil {
		hc = &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       90 * time.Second,
		}}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	ctx, stop := context.WithCancel(context.Background())
	c := &Cache{
		dir: dir, base: strings.TrimSuffix(base, "/"), token: token, hc: hc, log: log,
		Limit: DefaultCacheLimit, Attempts: 4, RetryWait: time.Second,
		ctx: ctx, stop: stop, sem: make(chan struct{}, 2),
		inflight: make(map[string]*download),
	}
	return c, nil
}

// Close cancels downloads in progress.
func (c *Cache) Close() { c.stop() }

// Dir is where cached assets live.
func (c *Cache) Dir() string { return c.dir }

// CleanParts removes .part files left by a previous run. Call it at
// startup, before any fetch.
func (c *Cache) CleanParts() {
	parts, _ := filepath.Glob(filepath.Join(c.dir, "*.part"))
	for _, p := range parts {
		os.Remove(p)
	}
	if len(parts) > 0 {
		c.log.Info("removed partial downloads", "count", len(parts))
	}
}

// Has reports whether an asset is cached.
func (c *Cache) Has(a proto.Asset) bool {
	st, err := os.Stat(filepath.Join(c.dir, a.FileName()))
	return err == nil && st.Mode().IsRegular()
}

// Pending is the number of downloads in progress or waiting.
func (c *Cache) Pending() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.inflight)
}

// Fetch makes sure every asset is cached, downloading the missing ones. It
// returns when all are cached, when one has failed every attempt, or when
// ctx is done; in the last case downloads carry on.
func (c *Cache) Fetch(ctx context.Context, assets []proto.Asset) error {
	var waits []*download
	for _, a := range assets {
		if d := c.start(a); d != nil {
			waits = append(waits, d)
		}
	}
	var errs []error
	for _, d := range waits {
		select {
		case <-d.done:
			if d.err != nil {
				errs = append(errs, d.err)
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return errors.Join(errs...)
}

// Prefetch starts downloading any missing assets without waiting.
func (c *Cache) Prefetch(assets []proto.Asset) {
	for _, a := range assets {
		c.start(a)
	}
}

// start returns the download for a missing asset, starting it if none is
// running, or nil if the asset is cached.
func (c *Cache) start(a proto.Asset) *download {
	if !cacheFile.MatchString(a.FileName()) {
		d := &download{done: make(chan struct{}), err: fmt.Errorf("asset %q: not a valid asset name", a.FileName())}
		close(d.done)
		return d
	}
	name := a.FileName()
	c.mu.Lock()
	defer c.mu.Unlock()
	if d, ok := c.inflight[name]; ok {
		return d
	}
	if c.Has(a) {
		return nil
	}
	d := &download{done: make(chan struct{})}
	c.inflight[name] = d
	go func() {
		d.err = c.download(a)
		c.mu.Lock()
		delete(c.inflight, name)
		c.mu.Unlock()
		close(d.done)
	}()
	return d
}

// download fetches one asset, with retries.
func (c *Cache) download(a proto.Asset) error {
	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-c.ctx.Done():
		return c.ctx.Err()
	}
	wait := c.RetryWait
	var err error
	for i := 0; i < c.Attempts; i++ {
		if i > 0 {
			c.log.Warn("download failed; retrying", "asset", a.FileName(), "attempt", i, "error", err, "wait", wait)
			select {
			case <-time.After(wait):
			case <-c.ctx.Done():
				return c.ctx.Err()
			}
			wait *= 2
		}
		start := time.Now()
		if err = c.downloadOnce(a); err == nil {
			c.log.Info("downloaded", "asset", a.FileName(), "bytes", a.Bytes, "took", time.Since(start).Round(time.Millisecond))
			return nil
		}
		if c.ctx.Err() != nil {
			return c.ctx.Err()
		}
	}
	return fmt.Errorf("download %s: %w", a.FileName(), err)
}

// errMismatch is a download whose bytes are not the asset's.
var errMismatch = errors.New("content does not match the asset")

func (c *Cache) downloadOnce(a proto.Asset) error {
	req, err := http.NewRequestWithContext(c.ctx, http.MethodGet, c.base+"/media/"+a.FileName(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	final := filepath.Join(c.dir, a.FileName())
	part := final + ".part"
	f, err := os.OpenFile(part, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(part)
		}
	}()
	h := sha256.New()
	// Read one byte past the expected size, to notice a longer body.
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, a.Bytes+1))
	if err != nil {
		return err
	}
	if n != a.Bytes {
		return fmt.Errorf("%w: %d bytes, want %d", errMismatch, n, a.Bytes)
	}
	if sum := hex.EncodeToString(h.Sum(nil)); sum != a.ID {
		return fmt.Errorf("%w: sha256 %s", errMismatch, sum)
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(part, final); err != nil {
		return err
	}
	ok = true
	// A state saved after this download may name the file; make sure the
	// file is still there after a power cut.
	if err := syncDir(c.dir); err != nil {
		c.log.Debug("cannot sync the cache directory", "error", err)
	}
	return nil
}

// Touch marks assets as used now, so GC removes the least recently used
// first.
func (c *Cache) Touch(assets []proto.Asset) {
	now := time.Now()
	for _, a := range assets {
		os.Chtimes(filepath.Join(c.dir, a.FileName()), now, now)
	}
}

// GC removes cached assets not in keep, least recently used first, until
// the cache is within Limit. Nothing is removed while it is within Limit.
func (c *Cache) GC(keep []proto.Asset) {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	kept := make(map[string]bool, len(keep))
	for _, a := range keep {
		kept[a.FileName()] = true
	}
	type file struct {
		name string
		size int64
		mod  time.Time
	}
	var total int64
	var victims []file
	for _, e := range entries {
		if !cacheFile.MatchString(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		total += info.Size()
		if !kept[e.Name()] {
			victims = append(victims, file{e.Name(), info.Size(), info.ModTime()})
		}
	}
	if total <= c.Limit {
		return
	}
	sort.Slice(victims, func(i, j int) bool { return victims[i].mod.Before(victims[j].mod) })
	for _, v := range victims {
		if total <= c.Limit {
			break
		}
		c.mu.Lock()
		_, busy := c.inflight[v.name]
		c.mu.Unlock()
		if busy {
			continue
		}
		if err := os.Remove(filepath.Join(c.dir, v.name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		total -= v.size
		c.log.Info("cache: removed unused asset", "asset", v.name, "bytes", v.size)
	}
}
