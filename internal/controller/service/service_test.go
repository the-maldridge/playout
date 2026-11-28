package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/the-maldridge/webapp/db"

	"github.com/the-maldridge/playout/internal/controller/models"
	"github.com/the-maldridge/playout/internal/proto"
)

// fixture is a service over a fresh SQLite database opened through the
// framework's db package, so pragmas (foreign keys, WAL) match production.
type fixture struct {
	t   *testing.T
	svc *Service
	ctx context.Context
	now time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	d, err := db.New(
		db.WithPath(filepath.Join(t.TempDir(), "test.db")),
		db.WithAutoMigrate(models.All()...),
	)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { d.Close() })

	f := &fixture{t: t, ctx: context.Background(), now: time.UnixMilli(1_700_000_000_000)}
	f.svc, err = New(f.ctx, d.DB,
		WithClock(func() time.Time { return f.now }),
		WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatalf("service: %v", err)
	}
	return f
}

func (f *fixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) display(id, group string) {
	f.t.Helper()
	_, err := f.svc.CreateDisplay(f.ctx, id, DisplayInput{Name: id, Group: group, Enabled: true})
	f.must(err)
}

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// readyAsset creates an asset and finishes it.
func (f *fixture) readyAsset(name, kind string, durMS int64) *models.Asset {
	f.t.Helper()
	a, err := f.svc.CreateAsset(f.ctx, name, "uploads/"+name)
	f.must(err)
	ext := "jpg"
	if kind == proto.KindVideo {
		ext = "mp4"
	}
	done, dup, err := f.svc.FinishAsset(f.ctx, a.ID, FinishedAsset{SHA256: sum(name), Kind: kind, Ext: ext, Bytes: 100, DurMS: durMS})
	f.must(err)
	if dup {
		f.t.Fatalf("asset %s unexpectedly a duplicate", name)
	}
	return done
}

// playlist creates a playlist of the given assets with default durations.
func (f *fixture) playlist(name string, assets ...*models.Asset) uint {
	f.t.Helper()
	p, err := f.svc.CreatePlaylist(f.ctx, name)
	f.must(err)
	for _, a := range assets {
		_, err := f.svc.AddItem(f.ctx, p.ID, a.ID, 0, "")
		f.must(err)
	}
	return p.ID
}

func (f *fixture) set(key string, in ScopeInput) int64 {
	f.t.Helper()
	v, err := f.svc.SetScope(f.ctx, key, in)
	f.must(err)
	return v
}

func (f *fixture) effective(id string) proto.State {
	f.t.Helper()
	st, err := f.svc.Effective(f.ctx, id)
	f.must(err)
	return st
}

func page(url string) ScopeInput { return ScopeInput{Mode: proto.ModePage, PageURL: url} }

func pageOf(st proto.State) string {
	if st.Mode != proto.ModePage || st.Page == nil {
		return st.Mode
	}
	return st.Page.URL
}

func TestPrecedence(t *testing.T) {
	f := newFixture(t)
	f.display("lobby-1", "lobby")
	f.display("lobby-2", "lobby")
	f.display("cafe-1", "cafe")
	f.display("loner", "")

	// Nothing set: built-in blank, black.
	if st := f.effective("lobby-1"); st.Mode != proto.ModeBlank || st.BlankAsset != nil {
		t.Fatalf("unset: got %+v, want built-in blank", st)
	}

	f.set(ScopeAll, page("https://all.example/"))
	f.set(GroupScope("lobby"), page("https://lobby.example/"))
	f.set(DisplayScope("lobby-1"), page("https://lobby-1.example/"))

	cases := map[string]string{
		"lobby-1": "https://lobby-1.example/", // display beats group
		"lobby-2": "https://lobby.example/",   // group beats all
		"cafe-1":  "https://all.example/",     // all, no group scope set
		"loner":   "https://all.example/",     // all, no group at all
	}
	for id, want := range cases {
		if got := pageOf(f.effective(id)); got != want {
			t.Errorf("%s: got %s, want %s", id, got, want)
		}
	}

	// Clearing falls back exactly one level at a time.
	steps := []struct {
		clear string
		want  string
	}{
		{DisplayScope("lobby-1"), "https://lobby.example/"},
		{GroupScope("lobby"), "https://all.example/"},
		{ScopeAll, proto.ModeBlank},
	}
	for _, s := range steps {
		_, cleared, err := f.svc.ClearScope(f.ctx, s.clear)
		f.must(err)
		if !cleared {
			t.Fatalf("clear %s: nothing cleared", s.clear)
		}
		if got := pageOf(f.effective("lobby-1")); got != s.want {
			t.Errorf("after clearing %s: got %s, want %s", s.clear, got, s.want)
		}
	}
}

func TestVersionIsGlobalAndMonotonic(t *testing.T) {
	f := newFixture(t)
	f.display("a", "g")

	last := f.effective("a").Version
	check := func(step string) {
		t.Helper()
		st := f.effective("a")
		cur, err := f.svc.StateVersion(f.ctx)
		f.must(err)
		if st.Version != cur {
			t.Errorf("%s: pushed version %d, global counter %d", step, st.Version, cur)
		}
		if st.Version < last {
			t.Errorf("%s: version went backwards, %d -> %d", step, last, st.Version)
		}
		last = st.Version
	}

	vAll := f.set(ScopeAll, page("https://all.example/"))
	check("set all")
	f.set(GroupScope("g"), page("https://g.example/"))
	check("set group")
	vDisp := f.set(DisplayScope("a"), page("https://a.example/"))
	check("set display")
	if vDisp <= vAll {
		t.Fatalf("display version %d not after all version %d", vDisp, vAll)
	}

	// The key case: clearing an override hands control to a scope written
	// earlier (lower per-scope history), but the pushed version still rises.
	before := last
	f.must(func() error { _, _, err := f.svc.ClearScope(f.ctx, DisplayScope("a")); return err }())
	f.must(func() error { _, _, err := f.svc.ClearScope(f.ctx, GroupScope("g")); return err }())
	check("clear back to all")
	if last <= before {
		t.Errorf("clearing did not raise the version: %d -> %d", before, last)
	}

	// Clearing an unset scope is a no-op and does not bump.
	v, cleared, err := f.svc.ClearScope(f.ctx, DisplayScope("a"))
	f.must(err)
	if cleared || v != last {
		t.Errorf("clearing an unset scope: cleared=%v version %d, want false %d", cleared, v, last)
	}
	check("noop clear")
}

func TestEpochStoredAndStable(t *testing.T) {
	f := newFixture(t)
	f.display("a", "")
	img := f.readyAsset("one", proto.KindImage, 0)
	pid := f.playlist("loop", img)

	f.set(ScopeAll, ScopeInput{Mode: proto.ModePlaylist, PlaylistID: pid})
	want := f.now.UnixMilli()

	for i := 0; i < 3; i++ {
		f.now = f.now.Add(time.Hour) // wall clock moves; epoch must not
		st := f.effective("a")
		if st.Playlist == nil || st.Playlist.EpochMS != want {
			t.Fatalf("call %d: epoch %+v, want %d", i, st.Playlist, want)
		}
	}

	// Re-triggering the playlist is a new start, at the new time.
	f.set(ScopeAll, ScopeInput{Mode: proto.ModePlaylist, PlaylistID: pid})
	if got := f.effective("a").Playlist.EpochMS; got != f.now.UnixMilli() {
		t.Errorf("re-trigger epoch %d, want %d", got, f.now.UnixMilli())
	}
}

func TestPlaylistManifest(t *testing.T) {
	f := newFixture(t)
	f.display("a", "")
	img1 := f.readyAsset("img1", proto.KindImage, 0)
	img2 := f.readyAsset("img2", proto.KindImage, 0)
	vid := f.readyAsset("vid", proto.KindVideo, 12500)
	// img1 appears three times, vid twice.
	pid := f.playlist("mix", img1, vid, img1, img2, vid, img1)

	f.set(ScopeAll, ScopeInput{Mode: proto.ModePlaylist, PlaylistID: pid, FadeMS: 900})
	st := f.effective("a")
	if err := st.Validate(); err != nil {
		t.Fatalf("effective state invalid: %v", err)
	}
	if st.FadeMS != 900 {
		t.Errorf("fade %d, want 900", st.FadeMS)
	}
	pl := st.Playlist
	if len(pl.Items) != 6 {
		t.Fatalf("%d items, want 6", len(pl.Items))
	}
	if len(pl.Assets) != 3 {
		t.Fatalf("manifest has %d assets, want 3: %+v", len(pl.Assets), pl.Assets)
	}
	count := map[string]int{}
	for _, a := range pl.Assets {
		count[a.ID]++
	}
	for _, it := range pl.Items {
		if count[it.AssetID] != 1 {
			t.Errorf("item asset %s appears %d times in the manifest, want 1", it.AssetID, count[it.AssetID])
		}
	}
	// Defaults: 8 s for images, the video's own length for videos.
	if pl.Items[0].DurMS != DefaultImageDurMS || pl.Items[1].DurMS != 12500 {
		t.Errorf("default durations %d, %d; want %d, 12500", pl.Items[0].DurMS, pl.Items[1].DurMS, DefaultImageDurMS)
	}
	if pl.Items[0].Fit != proto.FitCover {
		t.Errorf("default fit %q", pl.Items[0].Fit)
	}
	if pl.Items[1].AssetID != *vid.SHA256 {
		t.Errorf("item asset id should be the sha256")
	}
}

func TestSetScopeRejectsUnplayable(t *testing.T) {
	f := newFixture(t)
	f.display("a", "")
	good := f.readyAsset("good", proto.KindImage, 0)

	// A playlist containing an asset that later fails can't be built through
	// AddItem (it requires ready), so build the bad states directly.
	failed, err := f.svc.CreateAsset(f.ctx, "broken", "uploads/broken")
	f.must(err)
	f.must(f.svc.FailAsset(f.ctx, failed.ID, "ffmpeg exploded"))
	processing, err := f.svc.CreateAsset(f.ctx, "slow", "uploads/slow")
	f.must(err)

	withFailed := f.playlist("with-failed", good)
	f.must(f.svc.db.Create(&models.PlaylistItem{PlaylistID: withFailed, Position: 1, AssetID: failed.ID, DurMS: 5000, Fit: "cover"}).Error)
	withProcessing := f.playlist("with-processing", good)
	f.must(f.svc.db.Create(&models.PlaylistItem{PlaylistID: withProcessing, Position: 1, AssetID: processing.ID, DurMS: 5000, Fit: "cover"}).Error)
	withMissing := f.playlist("with-missing", good)
	f.must(f.svc.db.Create(&models.PlaylistItem{PlaylistID: withMissing, Position: 1, AssetID: 9999, DurMS: 5000, Fit: "cover"}).Error)
	empty := f.playlist("empty")

	before, err := f.svc.StateVersion(f.ctx)
	f.must(err)

	cases := []struct {
		name string
		key  string
		in   ScopeInput
		want error
	}{
		{"failed asset", ScopeAll, ScopeInput{Mode: proto.ModePlaylist, PlaylistID: withFailed}, ErrInvalid},
		{"processing asset", ScopeAll, ScopeInput{Mode: proto.ModePlaylist, PlaylistID: withProcessing}, ErrInvalid},
		{"missing asset", ScopeAll, ScopeInput{Mode: proto.ModePlaylist, PlaylistID: withMissing}, ErrInvalid},
		{"empty playlist", ScopeAll, ScopeInput{Mode: proto.ModePlaylist, PlaylistID: empty}, ErrInvalid},
		{"no playlist", ScopeAll, ScopeInput{Mode: proto.ModePlaylist}, ErrInvalid},
		{"unknown playlist", ScopeAll, ScopeInput{Mode: proto.ModePlaylist, PlaylistID: 424242}, ErrNotFound},
		{"javascript url", ScopeAll, page("javascript:alert(1)"), ErrInvalid},
		{"file url", ScopeAll, page("file:///etc/passwd"), ErrInvalid},
		{"blank video", ScopeAll, ScopeInput{Mode: proto.ModeBlank, BlankAssetID: f.readyAsset("v", proto.KindVideo, 3000).ID}, ErrInvalid},
		{"blank failed", ScopeAll, ScopeInput{Mode: proto.ModeBlank, BlankAssetID: failed.ID}, ErrInvalid},
		{"unknown mode", ScopeAll, ScopeInput{Mode: "disco"}, ErrInvalid},
		{"fade too long", ScopeAll, ScopeInput{Mode: proto.ModeBlank, FadeMS: MaxFadeMS + 1}, ErrInvalid},
		{"unknown display", DisplayScope("ghost"), page("https://x.example/"), ErrNotFound},
		{"bad key", "everything", page("https://x.example/"), ErrInvalid},
	}
	for _, c := range cases {
		_, err := f.svc.SetScope(f.ctx, c.key, c.in)
		if !errors.Is(err, c.want) {
			t.Errorf("%s: SetScope error %v, want %v", c.name, err, c.want)
		}
	}
	after, err := f.svc.StateVersion(f.ctx)
	f.must(err)
	if after != before {
		t.Errorf("rejected writes bumped the version %d -> %d", before, after)
	}
	if scopes, _ := f.svc.ListScopes(f.ctx); len(scopes) != 0 {
		t.Errorf("rejected writes stored scopes: %+v", scopes)
	}
}

func TestBlankWithImage(t *testing.T) {
	f := newFixture(t)
	f.display("a", "")
	img := f.readyAsset("logo", proto.KindImage, 0)
	f.set(ScopeAll, ScopeInput{Mode: proto.ModeBlank, BlankAssetID: img.ID})
	st := f.effective("a")
	if st.BlankAsset == nil || st.BlankAsset.ID != *img.SHA256 || st.BlankAsset.Ext != "jpg" {
		t.Fatalf("blank asset %+v", st.BlankAsset)
	}
	if len(st.Assets()) != 1 {
		t.Errorf("blank state should need its image cached")
	}
	// The image cannot be deleted while it is the blank image.
	if _, err := f.svc.DeleteAsset(f.ctx, img.ID); !errors.Is(err, ErrInUse) {
		t.Errorf("delete blank image: %v, want ErrInUse", err)
	}
}

func TestEditsThatChangeStateBumpVersion(t *testing.T) {
	f := newFixture(t)
	f.display("a", "g")
	img1 := f.readyAsset("1", proto.KindImage, 0)
	img2 := f.readyAsset("2", proto.KindImage, 0)
	pid := f.playlist("p", img1, img2)
	f.set(ScopeAll, ScopeInput{Mode: proto.ModePlaylist, PlaylistID: pid})

	detail, err := f.svc.GetPlaylist(f.ctx, pid)
	f.must(err)
	first := detail.Items[0].ID

	edits := []struct {
		name string
		do   func() error
	}{
		{"add item", func() error { _, err := f.svc.AddItem(f.ctx, pid, img1.ID, 3000, "contain"); return err }},
		{"update item", func() error { return f.svc.UpdateItem(f.ctx, first, 4000, "contain") }},
		{"move item", func() error { return f.svc.MoveItem(f.ctx, first, +1) }},
		{"remove item", func() error { return f.svc.RemoveItem(f.ctx, first) }},
		{"regroup display", func() error {
			_, err := f.svc.UpdateDisplay(f.ctx, "a", DisplayInput{Name: "a", Group: "h", Enabled: true})
			return err
		}},
	}
	for _, e := range edits {
		before := f.effective("a").Version
		f.must(e.do())
		if after := f.effective("a").Version; after <= before {
			t.Errorf("%s: version %d -> %d, want an increase", e.name, before, after)
		}
	}

	// Renaming does not change any state.
	before := f.effective("a").Version
	f.must(f.svc.RenamePlaylist(f.ctx, pid, "renamed"))
	_, err = f.svc.UpdateDisplay(f.ctx, "a", DisplayInput{Name: "new name", Group: "h", Enabled: true})
	f.must(err)
	if after := f.effective("a").Version; after != before {
		t.Errorf("rename bumped version %d -> %d", before, after)
	}
}

func TestPlaylistEditing(t *testing.T) {
	f := newFixture(t)
	a := f.readyAsset("a", proto.KindImage, 0)
	b := f.readyAsset("b", proto.KindImage, 0)
	c := f.readyAsset("c", proto.KindImage, 0)
	pid := f.playlist("p", a, b, c)

	order := func() []string {
		t.Helper()
		d, err := f.svc.GetPlaylist(f.ctx, pid)
		f.must(err)
		var out []string
		for i, it := range d.Items {
			if it.Position != i {
				t.Errorf("item %d has position %d", i, it.Position)
			}
			out = append(out, it.Asset.Name)
		}
		return out
	}
	itemOf := func(name string) uint {
		d, _ := f.svc.GetPlaylist(f.ctx, pid)
		for _, it := range d.Items {
			if it.Asset.Name == name {
				return it.ID
			}
		}
		t.Fatalf("no item %s", name)
		return 0
	}
	eq := func(got []string, want ...string) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("order %v, want %v", got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("order %v, want %v", got, want)
			}
		}
	}

	eq(order(), "a", "b", "c")
	f.must(f.svc.MoveItem(f.ctx, itemOf("c"), -1))
	eq(order(), "a", "c", "b")
	f.must(f.svc.MoveItem(f.ctx, itemOf("a"), -1)) // past the top: no-op
	eq(order(), "a", "c", "b")
	f.must(f.svc.MoveItem(f.ctx, itemOf("b"), +1)) // past the bottom: no-op
	eq(order(), "a", "c", "b")
	f.must(f.svc.RemoveItem(f.ctx, itemOf("c")))
	eq(order(), "a", "b")
	_, err := f.svc.AddItem(f.ctx, pid, c.ID, 0, "")
	f.must(err)
	eq(order(), "a", "b", "c")

	// Validation.
	if err := f.svc.UpdateItem(f.ctx, itemOf("a"), 999, "cover"); !errors.Is(err, ErrInvalid) {
		t.Errorf("short duration: %v", err)
	}
	if err := f.svc.UpdateItem(f.ctx, itemOf("a"), 5000, "stretch"); !errors.Is(err, ErrInvalid) {
		t.Errorf("bad fit: %v", err)
	}
	pending, err := f.svc.CreateAsset(f.ctx, "pending", "")
	f.must(err)
	if _, err := f.svc.AddItem(f.ctx, pid, pending.ID, 0, ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("adding a processing asset: %v, want ErrInvalid", err)
	}
	if _, err := f.svc.CreatePlaylist(f.ctx, "p"); !errors.Is(err, ErrExists) {
		t.Errorf("duplicate name: %v", err)
	}
	if _, err := f.svc.DeleteAsset(f.ctx, a.ID); !errors.Is(err, ErrInUse) {
		t.Errorf("delete asset in playlist: %v, want ErrInUse", err)
	}
}

func TestInUsePlaylistProtection(t *testing.T) {
	f := newFixture(t)
	f.display("a", "")
	img := f.readyAsset("only", proto.KindImage, 0)
	pid := f.playlist("solo", img)
	f.set(ScopeAll, ScopeInput{Mode: proto.ModePlaylist, PlaylistID: pid})

	d, err := f.svc.GetPlaylist(f.ctx, pid)
	f.must(err)
	if err := f.svc.RemoveItem(f.ctx, d.Items[0].ID); !errors.Is(err, ErrInUse) {
		t.Errorf("removing the last item of a playing playlist: %v, want ErrInUse", err)
	}
	if err := f.svc.DeletePlaylist(f.ctx, pid); !errors.Is(err, ErrInUse) {
		t.Errorf("deleting a playing playlist: %v, want ErrInUse", err)
	}

	// Once nothing plays it, both are allowed.
	f.set(ScopeAll, page("https://x.example/"))
	f.must(f.svc.RemoveItem(f.ctx, d.Items[0].ID))
	f.must(f.svc.DeletePlaylist(f.ctx, pid))
	if _, err := f.svc.GetPlaylist(f.ctx, pid); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted playlist still found: %v", err)
	}
}

func TestEffectiveDegradesToBlack(t *testing.T) {
	f := newFixture(t)
	f.display("a", "")
	img := f.readyAsset("x", proto.KindImage, 0)
	pid := f.playlist("p", img)
	f.set(ScopeAll, ScopeInput{Mode: proto.ModePlaylist, PlaylistID: pid})

	// Pull the asset out from under the scope, bypassing the service.
	f.must(f.svc.db.Exec("UPDATE assets SET status = ? WHERE id = ?", models.AssetFailed, img.ID).Error)
	st := f.effective("a")
	if st.Mode != proto.ModeBlank || st.BlankAsset != nil {
		t.Errorf("unplayable scope: got %+v, want black", st)
	}
}

func TestDisplays(t *testing.T) {
	f := newFixture(t)
	d, err := f.svc.CreateDisplay(f.ctx, "  Lobby-East ", DisplayInput{Name: " East ", Group: " Lobby ", Enabled: true})
	f.must(err)
	if d.ID != "lobby-east" || d.Group != "lobby" || d.Name != "East" {
		t.Errorf("not normalized: %+v", d)
	}
	if _, err := f.svc.CreateDisplay(f.ctx, "LOBBY-EAST", DisplayInput{Name: "dup"}); !errors.Is(err, ErrExists) {
		t.Errorf("duplicate id: %v", err)
	}
	for _, bad := range []string{"", "-x", "has space", "has:colon", "ünïcode", string(make([]byte, 64))} {
		if _, err := f.svc.CreateDisplay(f.ctx, bad, DisplayInput{Name: "n"}); !errors.Is(err, ErrInvalid) {
			t.Errorf("id %q: %v, want ErrInvalid", bad, err)
		}
	}
	if _, err := f.svc.CreateDisplay(f.ctx, "ok", DisplayInput{Name: ""}); !errors.Is(err, ErrInvalid) {
		t.Errorf("empty name: %v", err)
	}
	f.display("cafe-1", "cafe")
	f.display("nogroup", "")

	groups, err := f.svc.Groups(f.ctx)
	f.must(err)
	if len(groups) != 2 || groups[0] != "cafe" || groups[1] != "lobby" {
		t.Errorf("groups %v", groups)
	}

	targets := func(key string) []string {
		ids, err := f.svc.Targets(f.ctx, key)
		f.must(err)
		return ids
	}
	if got := targets(ScopeAll); len(got) != 3 {
		t.Errorf("all targets %v", got)
	}
	if got := targets(GroupScope("lobby")); len(got) != 1 || got[0] != "lobby-east" {
		t.Errorf("group targets %v", got)
	}
	if got := targets(DisplayScope("cafe-1")); len(got) != 1 || got[0] != "cafe-1" {
		t.Errorf("display targets %v", got)
	}

	seen := time.Unix(1_800_000_000, 0)
	f.must(f.svc.TouchDisplay(f.ctx, "cafe-1", seen))
	got, err := f.svc.GetDisplay(f.ctx, "cafe-1")
	f.must(err)
	if got.LastSeen == nil || !got.LastSeen.Equal(seen) {
		t.Errorf("last seen %v", got.LastSeen)
	}

	// Deleting a display removes its override.
	f.set(DisplayScope("cafe-1"), page("https://x.example/"))
	f.must(f.svc.DeleteDisplay(f.ctx, "cafe-1"))
	if _, err := f.svc.GetScope(f.ctx, DisplayScope("cafe-1")); !errors.Is(err, ErrNotFound) {
		t.Errorf("override survived display delete: %v", err)
	}
	if _, err := f.svc.Effective(f.ctx, "cafe-1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("effective of deleted display: %v", err)
	}
	if err := f.svc.DeleteDisplay(f.ctx, "cafe-1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("second delete: %v", err)
	}
}

func TestAssetLifecycle(t *testing.T) {
	f := newFixture(t)
	first := f.readyAsset("clip", proto.KindVideo, 5000)

	// The same content uploaded again resolves to the original.
	again, err := f.svc.CreateAsset(f.ctx, "clip (copy)", "uploads/2")
	f.must(err)
	got, dup, err := f.svc.FinishAsset(f.ctx, again.ID, FinishedAsset{SHA256: sum("clip"), Kind: proto.KindVideo, Ext: "mp4", Bytes: 100, DurMS: 5000})
	f.must(err)
	if !dup || got.ID != first.ID {
		t.Errorf("duplicate: dup=%v id=%d, want true %d", dup, got.ID, first.ID)
	}
	if _, err := f.svc.GetAsset(f.ctx, again.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("duplicate row should be gone: %v", err)
	}
	bySHA, err := f.svc.GetAssetBySHA(f.ctx, sum("clip"))
	f.must(err)
	if bySHA.ID != first.ID {
		t.Errorf("by sha %d", bySHA.ID)
	}

	bad, err := f.svc.CreateAsset(f.ctx, "bad", "")
	f.must(err)
	for _, fa := range []FinishedAsset{
		{SHA256: "short", Kind: proto.KindImage, Ext: "jpg"},
		{SHA256: sum("z"), Kind: "audio", Ext: "mp3"},
		{SHA256: sum("z"), Kind: proto.KindImage, Ext: "../x"},
	} {
		if _, _, err := f.svc.FinishAsset(f.ctx, bad.ID, fa); !errors.Is(err, ErrInvalid) {
			t.Errorf("finish %+v: %v, want ErrInvalid", fa, err)
		}
	}
	f.must(f.svc.FailAsset(f.ctx, bad.ID, "no ffmpeg"))
	failed, err := f.svc.ListAssetsByStatus(f.ctx, models.AssetFailed)
	f.must(err)
	if len(failed) != 1 || failed[0].Error != "no ffmpeg" {
		t.Errorf("failed list %+v", failed)
	}
	if _, err := f.svc.DeleteAsset(f.ctx, bad.ID); err != nil {
		t.Errorf("delete unreferenced: %v", err)
	}
}

func TestParseScopeKey(t *testing.T) {
	good := map[string]ScopeKind{"all": KindAll, "group:lobby": KindGroup, "display:a-1": KindDisplay}
	for k, want := range good {
		kind, _, err := ParseScopeKey(k)
		if err != nil || kind != want {
			t.Errorf("%s: %v %v", k, kind, err)
		}
	}
	for _, k := range []string{"", "ALL", "group:", "group:Lobby", "display:", "display:a:b", "zone:x"} {
		if _, _, err := ParseScopeKey(k); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q: %v, want ErrInvalid", k, err)
		}
	}
}
