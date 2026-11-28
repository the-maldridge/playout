package player

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/the-maldridge/playout/internal/proto"
)

// What a display shows, and what it falls back to (NOTES, Phase 6 failure
// rules). Each state the controller sends has a chain of levels:
//
//	intervention  ->  the content it covers (State.Content)  ->  fallback
//	content       ->  fallback
//	fallback
//
// A level is shown only once it can be: its media are cached, and a page
// passes CheckPage. The applier walks the chain from the top and shows the
// first level that can, keeping the screen as it is until then; anything
// below the top is reported in status (Failed) and the whole chain is
// tried again after RetryWait, doubling to RetryMax. A failure the shell
// sees later (a page that never loads, a full navigation that fails) moves
// the display one level down.
//
// The fallback level always shows: the fallback graphic if it is cached
// within BlankWait, black if not.

// chain returns the levels for a state, top first.
func chain(st proto.State) []proto.State {
	out := []proto.State{st}
	if st.Layer == proto.LayerIntervention && st.Content != nil {
		c := *st.Content
		c.Version, c.Layer, c.Fallback = st.Version, proto.LayerContent, st.Fallback
		if c.FadeMS == 0 {
			c.FadeMS = st.FadeMS
		}
		out = append(out, c)
	}
	if st.Layer != proto.LayerFallback {
		out = append(out, proto.State{
			Version: st.Version, Mode: proto.ModeBlank, Layer: proto.LayerFallback,
			BlankAsset: st.Fallback, Fallback: st.Fallback, FadeMS: st.FadeMS,
		})
	}
	return out
}

// check reports whether a level can be shown now, downloading its media
// and checking its page. It may change the level: a blank whose image did
// not arrive within BlankWait is shown without it.
func (c *Conn) check(ctx context.Context, st *proto.State) error {
	switch st.Mode {
	case proto.ModePlaylist:
		return c.cfg.Cache.Fetch(ctx, shownAssets(*st))
	case proto.ModeBlank:
		if st.BlankAsset == nil {
			return nil
		}
		bctx, cancel := context.WithTimeout(ctx, c.cfg.BlankWait)
		defer cancel()
		err := c.cfg.Cache.Fetch(bctx, []proto.Asset{*st.BlankAsset})
		if err != nil && ctx.Err() == nil {
			c.log.Warn("blank shown without its image", "error", err)
			c.addError("blank image: " + err.Error())
			st.BlankAsset = nil
		}
		return ctx.Err()
	case proto.ModePage:
		pctx, cancel := context.WithTimeout(ctx, c.cfg.PageTimeout)
		defer cancel()
		err := CheckPage(pctx, c.pageHC, *st.Page)
		if err != nil && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("the page did not answer within %v", c.cfg.PageTimeout)
		}
		return err
	}
	return fmt.Errorf("unknown mode %q", st.Mode)
}

// resolve picks the first level of st's chain, from level from, that can
// be shown. It returns ctx's error if ctx ends first, and otherwise always
// a level: the last one (the fallback) cannot fail.
func (c *Conn) resolve(ctx context.Context, st proto.State, from int) (shown proto.State, level int, failed string, err error) {
	levels := chain(st)
	from = min(from, len(levels)-1)
	var reasons []string
	for i := from; i < len(levels); i++ {
		cand := levels[i]
		err := c.check(ctx, &cand)
		if ctx.Err() != nil {
			return proto.State{}, 0, "", ctx.Err()
		}
		if err == nil || i == len(levels)-1 {
			return cand, i, strings.Join(reasons, "; "), nil
		}
		reason := describe(cand) + ": " + err.Error()
		c.log.Warn("cannot show; falling back", "version", st.Version, "level", cand.Layer, "reason", reason)
		reasons = append(reasons, reason)
	}
	panic("unreachable: the last level always resolves")
}

// describe names a level for a failure message.
func describe(st proto.State) string {
	switch st.Mode {
	case proto.ModePage:
		return st.Layer + " page " + st.Page.URL
	case proto.ModePlaylist:
		return st.Layer + " playlist"
	}
	return st.Layer + " " + st.Mode
}

// setWant makes st the next state for the applier, from the top of its
// chain.
func (c *Conn) setWant(st proto.State) {
	c.mu.Lock()
	c.retryWait = c.cfg.RetryWait // a new state starts its retries afresh
	c.stopRetry()
	c.wantLocked(&st, 0, "")
	c.mu.Unlock()
}

// wantLocked queues st from level from; prior says why the levels above
// from failed. c.mu is held.
func (c *Conn) wantLocked(st *proto.State, from int, prior string) {
	c.want, c.wantFrom, c.wantPrior = st, from, prior
	close(c.changed)
	c.changed = make(chan struct{})
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *Conn) stopRetry() {
	if c.retry != nil {
		c.retry.Stop()
		c.retry = nil
	}
}

// applier shows wanted states once they can be shown.
func (c *Conn) applier(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.wake:
		}
		for ctx.Err() == nil {
			c.mu.Lock()
			st, from, prior, changed := c.want, c.wantFrom, c.wantPrior, c.changed
			c.mu.Unlock()
			if st == nil {
				break
			}
			c.applyOne(ctx, st, from, prior, changed)
		}
	}
}

// applyOne resolves st and shows the result, unless a newer want arrives
// first.
func (c *Conn) applyOne(ctx context.Context, st *proto.State, from int, prior string, changed chan struct{}) {
	c.cfg.Cache.Prefetch(st.Assets())
	// wctx ends when something else is wanted.
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-changed:
			cancel()
		case <-wctx.Done():
		}
	}()
	shown, level, failed, err := c.resolve(wctx, *st, from)
	if err != nil {
		return // superseded, or stopping
	}
	failed = joinReasons(prior, failed)
	c.mu.Lock()
	if c.want != st {
		c.mu.Unlock()
		return
	}
	c.want = nil
	c.show(st, &shown, level, failed)
	c.mu.Unlock()
	c.cfg.Screen.SetState(shown)
	c.log.Info("applied", "mode", shown.Mode, "layer", shown.Layer, "version", st.Version, "level", level)
	c.saved(*st, shown)
}

// show records what is on screen for st, and schedules a retry if it is
// not st itself. c.mu is held.
func (c *Conn) show(st, shown *proto.State, level int, failed string) {
	sh := *shown
	c.intended, c.shown, c.level, c.failed = st, &sh, level, failed
	c.stopRetry()
	if level == 0 {
		c.retryWait = c.cfg.RetryWait
		return
	}
	wait := c.retryWait
	c.retryWait = min(c.retryWait*2, c.cfg.RetryMax)
	c.retry = time.AfterFunc(wait, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.intended == st && c.want == nil {
			c.log.Info("retrying a failed state", "version", st.Version, "after", wait)
			c.wantLocked(st, 0, "")
		}
	})
}

func joinReasons(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "; " + b
}

// failedOnScreen takes a failure the shell saw in what is shown: the level
// identified by version and layer. The display moves one level down.
func (c *Conn) failedOnScreen(version int64, layer, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.intended == nil || c.shown == nil || c.shown.Version != version || c.shown.Layer != layer {
		return // about something no longer on screen
	}
	if c.level >= len(chain(*c.intended))-1 {
		c.addErrorLocked(reason)
		return // the fallback: nothing below it
	}
	reason = describe(*c.shown) + ": " + reason
	c.log.Warn("shown state failed; falling back", "version", version, "layer", layer, "reason", reason)
	c.addErrorLocked(reason)
	c.stopRetry()
	c.wantLocked(c.intended, c.level+1, joinReasons(c.failed, reason))
}

// prepare resolves a prepared state within PrepareTimeout and hands the
// result to the shell, which answers with a ready event (ShellEvent).
func (c *Conn) prepare(ctx context.Context, id string, p *prepared) {
	c.cfg.Cache.Prefetch(p.st.Assets())
	pctx, cancel := context.WithTimeout(ctx, c.cfg.PrepareTimeout)
	defer cancel()
	shown, level, failed, err := c.resolve(pctx, p.st, 0)
	if err != nil {
		// No ready: the hub sends a plain state, applied once resolved.
		c.log.Info("prepare not ready in time", "id", id, "error", err)
		return
	}
	c.mu.Lock()
	p.shown, p.level, p.failed = &shown, level, failed
	c.mu.Unlock()
	if !c.cfg.Screen.Prepare(id, shown) {
		c.log.Info("prepare skipped: the shell has not loaded", "id", id)
	}
}

// committed records a committed prepare as what is on screen.
func (c *Conn) committed(p *prepared) {
	c.mu.Lock()
	st := p.st
	if c.want != nil && c.want.Version <= st.Version {
		c.want = nil
		close(c.changed)
		c.changed = make(chan struct{})
	}
	c.retryWait = c.cfg.RetryWait
	c.show(&st, p.shown, p.level, p.failed)
	c.mu.Unlock()
	c.saved(st, *p.shown)
}

// saved persists the controller's state and tidies the cache around it.
func (c *Conn) saved(st, shown proto.State) {
	assets := st.Assets()
	c.cfg.Cache.Touch(assets)
	c.cfg.Cache.GC(assets)
	if c.cfg.StatePath == "" {
		return
	}
	if err := writeFileAtomic(c.cfg.StatePath, st); err != nil {
		c.log.Warn("cannot save state", "error", err)
	}
}

// shownAssets are the assets a state needs before it can be shown: a
// playlist's, or a blank's image. The covered content and the fallback are
// fetched too, but not waited for.
func shownAssets(st proto.State) []proto.Asset {
	switch {
	case st.Mode == proto.ModePlaylist && st.Playlist != nil:
		return st.Playlist.Assets
	case st.Mode == proto.ModeBlank && st.BlankAsset != nil:
		return []proto.Asset{*st.BlankAsset}
	}
	return nil
}

func writeFileAtomic(path string, st proto.State) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".state-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	// Without this the rename may be lost in a power cut, and the player
	// would resume the state before it. Best effort (see syncDir).
	syncDir(filepath.Dir(path))
	return nil
}

// ShellEvent takes the page's events: ready answers a prepare, slide says
// which item is on screen, failed is a level that could not be shown, and
// error goes into the next status.
func (c *Conn) ShellEvent(e Event) {
	switch e.Type {
	case "ready":
		c.mu.Lock()
		_, ok := c.prepared[e.ID]
		ws := c.ws
		c.mu.Unlock()
		if ok && ws != nil {
			c.send(context.Background(), ws, proto.Ready{ID: e.ID})
		}
	case "slide":
		c.mu.Lock()
		if a := c.shown; a != nil && a.Mode == proto.ModePlaylist && a.Playlist != nil &&
			e.Idx >= 0 && e.Idx < len(a.Playlist.Items) {
			c.item = a.Playlist.Items[e.Idx].AssetID
		}
		c.mu.Unlock()
	case "failed":
		c.failedOnScreen(e.Version, e.Layer, e.Message)
	case "error":
		c.addError(e.Message)
	}
}

func (c *Conn) addError(msg string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addErrorLocked(msg)
}

func (c *Conn) addErrorLocked(msg string) {
	if len(c.errs) < maxErrors {
		c.errs = append(c.errs, msg)
	}
}

// status builds a report and starts the next error list.
func (c *Conn) status() proto.Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := proto.Status{
		UptimeS:      int64(time.Since(c.started) / time.Second),
		CachePending: c.cfg.Cache.Pending(),
		Errors:       c.errs,
		Failed:       c.failed,
	}
	if s.Errors == nil {
		s.Errors = []string{}
	}
	c.errs = nil
	if c.intended != nil {
		s.Version = c.intended.Version
	}
	if sh := c.shown; sh != nil {
		s.Mode, s.Layer = sh.Mode, sh.Layer
		if sh.Mode == proto.ModePlaylist {
			s.ItemID = c.item
		}
	}
	return s
}
