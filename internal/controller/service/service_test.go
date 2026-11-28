package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/the-maldridge/webapp/db"
	"gorm.io/gorm"

	"github.com/the-maldridge/playout/internal/controller/models"
	"github.com/the-maldridge/playout/internal/proto"
)

// fixture is a service over a fresh SQLite database opened through the
// framework's db package, so pragmas (foreign keys, WAL) match production.
type fixture struct {
	t      *testing.T
	svc    *Service
	ctx    context.Context
	now    time.Time
	groups map[string]uint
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

	f := &fixture{t: t, ctx: context.Background(), now: time.UnixMilli(1_700_000_000_000), groups: map[string]uint{}}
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

// group returns the ID of the named group, creating it on first use. The
// empty name is "no group", ID 0.
func (f *fixture) group(name string) uint {
	f.t.Helper()
	if name == "" {
		return 0
	}
	if id, ok := f.groups[name]; ok {
		return id
	}
	g, err := f.svc.CreateGroup(f.ctx, name)
	f.must(err)
	f.groups[name] = g.ID
	return g.ID
}

// groupIDs maps group names to IDs, creating groups as needed and skipping
// "" (no group).
func (f *fixture) groupIDs(names ...string) []uint {
	var ids []uint
	for _, n := range names {
		if n != "" {
			ids = append(ids, f.group(n))
		}
	}
	return ids
}

// gscope is the scope key of a named group.
func (f *fixture) gscope(name string) string { return GroupScope(f.group(name)) }

// display creates a display in the named groups ("" means none).
func (f *fixture) display(id string, groups ...string) {
	f.t.Helper()
	_, err := f.svc.CreateDisplay(f.ctx, id, DisplayInput{Name: id, GroupIDs: f.groupIDs(groups...), Enabled: true})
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

// layerFor is where the older single-layer tests put a state: a blank is
// an intervention, anything else content.
func layerFor(in ScopeInput) string {
	if in.Mode == proto.ModeBlank {
		return LayerIntervention
	}
	return LayerContent
}

func (f *fixture) set(key string, in ScopeInput) int64 {
	f.t.Helper()
	return f.setOn(key, layerFor(in), in)
}

func (f *fixture) setOn(key, layer string, in ScopeInput) int64 {
	f.t.Helper()
	v, err := f.svc.SetScope(f.ctx, key, layer, in)
	f.must(err)
	return v
}

func (f *fixture) effective(id string) proto.State {
	f.t.Helper()
	st, err := f.svc.Effective(f.ctx, id)
	f.must(err)
	return st
}

// page returns the input that shows url, saving it as a page (named for the
// URL) on first use.
func (f *fixture) page(url string) ScopeInput {
	f.t.Helper()
	var p models.Page
	err := f.svc.db.Where("url = ?", url).Take(&p).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		created, cerr := f.svc.CreatePage(f.ctx, PageInput{Name: url, URL: url})
		f.must(cerr)
		p, err = *created, nil
	}
	f.must(err)
	return ScopeInput{Mode: proto.ModePage, PageID: p.ID}
}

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

	f.set(ScopeAll, f.page("https://all.example/"))
	f.set(f.gscope("lobby"), f.page("https://lobby.example/"))
	f.set(DisplayScope("lobby-1"), f.page("https://lobby-1.example/"))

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
		{f.gscope("lobby"), "https://all.example/"},
		{ScopeAll, proto.ModeBlank},
	}
	for _, s := range steps {
		_, cleared, err := f.svc.ClearScope(f.ctx, s.clear, LayerContent)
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

	vAll := f.set(ScopeAll, f.page("https://all.example/"))
	check("set all")
	f.set(f.gscope("g"), f.page("https://g.example/"))
	check("set group")
	vDisp := f.set(DisplayScope("a"), f.page("https://a.example/"))
	check("set display")
	if vDisp <= vAll {
		t.Fatalf("display version %d not after all version %d", vDisp, vAll)
	}

	// The key case: clearing an override hands control to a scope written
	// earlier (lower per-scope history), but the pushed version still rises.
	before := last
	f.must(func() error { _, _, err := f.svc.ClearScope(f.ctx, DisplayScope("a"), LayerContent); return err }())
	f.must(func() error { _, _, err := f.svc.ClearScope(f.ctx, f.gscope("g"), LayerContent); return err }())
	check("clear back to all")
	if last <= before {
		t.Errorf("clearing did not raise the version: %d -> %d", before, last)
	}

	// Clearing an unset scope is a no-op and does not bump.
	v, cleared, err := f.svc.ClearScope(f.ctx, DisplayScope("a"), LayerContent)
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
		{"no page", ScopeAll, ScopeInput{Mode: proto.ModePage}, ErrInvalid},
		{"unknown page", ScopeAll, ScopeInput{Mode: proto.ModePage, PageID: 424242}, ErrNotFound},
		{"blank video", ScopeAll, ScopeInput{Mode: proto.ModeBlank, BlankAssetID: f.readyAsset("v", proto.KindVideo, 3000).ID}, ErrInvalid},
		{"blank failed", ScopeAll, ScopeInput{Mode: proto.ModeBlank, BlankAssetID: failed.ID}, ErrInvalid},
		{"unknown mode", ScopeAll, ScopeInput{Mode: "disco"}, ErrInvalid},
		{"fade too long", ScopeAll, ScopeInput{Mode: proto.ModeBlank, FadeMS: MaxFadeMS + 1}, ErrInvalid},
		{"unknown display", DisplayScope("ghost"), f.page("https://x.example/"), ErrNotFound},
		{"bad key", "everything", f.page("https://x.example/"), ErrInvalid},
	}
	for _, c := range cases {
		_, err := f.svc.SetScope(f.ctx, c.key, layerFor(c.in), c.in)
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
	h := f.group("h")

	edits := []struct {
		name string
		do   func() error
	}{
		{"add item", func() error { _, err := f.svc.AddItem(f.ctx, pid, img1.ID, 3000, "contain"); return err }},
		{"update item", func() error { return f.svc.UpdateItem(f.ctx, first, 4000, "contain") }},
		{"move item", func() error { return f.svc.MoveItem(f.ctx, first, +1) }},
		{"remove item", func() error { return f.svc.RemoveItem(f.ctx, first) }},
		{"regroup display", func() error {
			_, err := f.svc.UpdateDisplay(f.ctx, "a", DisplayInput{Name: "a", GroupIDs: []uint{h}, Enabled: true})
			return err
		}},
		{"ungroup display", func() error {
			_, err := f.svc.UpdateDisplay(f.ctx, "a", DisplayInput{Name: "a", Enabled: true})
			return err
		}},
		{"regroup again", func() error {
			_, err := f.svc.UpdateDisplay(f.ctx, "a", DisplayInput{Name: "a", GroupIDs: []uint{h}, Enabled: true})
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
	_, err = f.svc.UpdateDisplay(f.ctx, "a", DisplayInput{Name: "new name", GroupIDs: []uint{h}, Enabled: true})
	f.must(err)
	f.must(f.svc.RenameGroup(f.ctx, h, "h renamed"))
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
	f.set(ScopeAll, f.page("https://x.example/"))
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
	lobby := f.group("Lobby")
	d, err := f.svc.CreateDisplay(f.ctx, "  Lobby-East ", DisplayInput{Name: " East ", GroupIDs: []uint{lobby, lobby}, Enabled: true})
	f.must(err)
	if d.ID != "lobby-east" || d.Name != "East" {
		t.Errorf("not normalized: %+v", d)
	}
	if ids, err := f.svc.DisplayGroupIDs(f.ctx, "lobby-east"); err != nil || len(ids) != 1 || ids[0] != lobby {
		t.Errorf("duplicate group IDs not collapsed: %v %v", ids, err)
	}
	if _, err := f.svc.CreateDisplay(f.ctx, "orphan", DisplayInput{Name: "x", GroupIDs: []uint{lobby, 4242}}); !errors.Is(err, ErrInvalid) {
		t.Errorf("unknown group: %v, want ErrInvalid", err)
	}
	if _, err := f.svc.GetDisplay(f.ctx, "orphan"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a refused create left a display behind: %v", err)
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

	groups, err := f.svc.ListGroups(f.ctx)
	f.must(err)
	if len(groups) != 2 || groups[0].Name != "cafe" || groups[1].Name != "Lobby" ||
		groups[0].Displays != 1 || groups[1].Displays != 1 {
		t.Errorf("groups %+v", groups)
	}

	targets := func(key string) []string {
		ids, err := f.svc.Targets(f.ctx, key)
		f.must(err)
		return ids
	}
	if got := targets(ScopeAll); len(got) != 3 {
		t.Errorf("all targets %v", got)
	}
	if got := targets(f.gscope("Lobby")); len(got) != 1 || got[0] != "lobby-east" {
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
	f.set(DisplayScope("cafe-1"), f.page("https://x.example/"))
	f.must(f.svc.DeleteDisplay(f.ctx, "cafe-1"))
	if _, err := f.svc.GetScope(f.ctx, DisplayScope("cafe-1"), LayerContent); !errors.Is(err, ErrNotFound) {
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

func TestGroups(t *testing.T) {
	f := newFixture(t)
	lobby := f.group("Lobby")
	f.display("a", "Lobby")

	// Names are unique ignoring case, and must be non-empty.
	if _, err := f.svc.CreateGroup(f.ctx, " lobby "); !errors.Is(err, ErrExists) {
		t.Errorf("case-insensitive duplicate: %v, want ErrExists", err)
	}
	if _, err := f.svc.CreateGroup(f.ctx, "  "); !errors.Is(err, ErrInvalid) {
		t.Errorf("blank name: %v, want ErrInvalid", err)
	}
	cafe := f.group("Cafe")
	if err := f.svc.RenameGroup(f.ctx, cafe, "LOBBY"); !errors.Is(err, ErrExists) {
		t.Errorf("rename onto another group's name: %v, want ErrExists", err)
	}
	f.must(f.svc.RenameGroup(f.ctx, lobby, "lobby")) // own name, new case: fine

	// Renaming keeps the group's scope: keys use the ID, not the name.
	f.set(GroupScope(lobby), f.page("https://lobby.example/"))
	f.must(f.svc.RenameGroup(f.ctx, lobby, "Front lobby"))
	if got := pageOf(f.effective("a")); got != "https://lobby.example/" {
		t.Errorf("after rename: %s", got)
	}

	// A scope for a group that does not exist is refused.
	if _, err := f.svc.SetScope(f.ctx, GroupScope(4242), LayerContent, f.page("https://x.example/")); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown group scope: %v, want ErrNotFound", err)
	}

	// A group with displays cannot be deleted; an empty one can, and its
	// scope goes with it.
	if err := f.svc.DeleteGroup(f.ctx, lobby); !errors.Is(err, ErrInUse) {
		t.Errorf("delete non-empty group: %v, want ErrInUse", err)
	}
	_, err := f.svc.UpdateDisplay(f.ctx, "a", DisplayInput{Name: "a", Enabled: true})
	f.must(err)
	before := f.effective("a").Version
	f.must(f.svc.DeleteGroup(f.ctx, lobby))
	if _, err := f.svc.GetScope(f.ctx, GroupScope(lobby), LayerContent); !errors.Is(err, ErrNotFound) {
		t.Errorf("group scope survived group delete: %v", err)
	}
	if after := f.effective("a").Version; after <= before {
		t.Errorf("deleting a group with a scope did not bump: %d -> %d", before, after)
	}
	if err := f.svc.DeleteGroup(f.ctx, lobby); !errors.Is(err, ErrNotFound) {
		t.Errorf("second delete: %v", err)
	}
	if _, err := f.svc.GetGroup(f.ctx, lobby); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted group still found: %v", err)
	}
}

func TestOverlappingGroupsMostRecentWins(t *testing.T) {
	f := newFixture(t)
	// "both" is in lobby and east; the others are in one each.
	f.display("both", "lobby", "east")
	f.display("lobby-only", "lobby")
	f.display("east-only", "east")
	f.set(ScopeAll, f.page("https://all.example/"))

	want := func(step string, expect map[string]string) {
		t.Helper()
		for id, url := range expect {
			if got := pageOf(f.effective(id)); got != url {
				t.Errorf("%s: %s shows %s, want %s", step, id, got, url)
			}
		}
	}

	f.set(f.gscope("lobby"), f.page("https://lobby.example/"))
	f.set(f.gscope("east"), f.page("https://east.example/"))
	want("east set last", map[string]string{
		"both":       "https://east.example/",
		"lobby-only": "https://lobby.example/",
		"east-only":  "https://east.example/",
	})

	// Acting on lobby again makes it the most recent for the shared display,
	// even though east's scope still exists.
	f.set(f.gscope("lobby"), f.page("https://lobby-2.example/"))
	want("lobby set again", map[string]string{
		"both":       "https://lobby-2.example/",
		"lobby-only": "https://lobby-2.example/",
		"east-only":  "https://east.example/",
	})

	// The clock is irrelevant: the order is the version counter's.
	f.now = f.now.Add(-24 * time.Hour)
	f.set(f.gscope("east"), f.page("https://east-2.example/"))
	want("east set with an earlier wall clock", map[string]string{"both": "https://east-2.example/"})

	// A display override still beats every group.
	f.set(DisplayScope("both"), f.page("https://both.example/"))
	want("display override", map[string]string{"both": "https://both.example/"})
	_, _, err := f.svc.ClearScope(f.ctx, DisplayScope("both"), LayerContent)
	f.must(err)

	// Clearing the winning group falls back to the other group, not to all.
	_, _, err = f.svc.ClearScope(f.ctx, f.gscope("east"), LayerContent)
	f.must(err)
	want("east cleared", map[string]string{
		"both":      "https://lobby-2.example/",
		"east-only": "https://all.example/",
	})

	// Membership is many-to-many: Targets for each group includes the
	// shared display.
	for _, g := range []string{"lobby", "east"} {
		ids, err := f.svc.Targets(f.ctx, f.gscope(g))
		f.must(err)
		if !slices.Contains(ids, "both") || len(ids) != 2 {
			t.Errorf("targets of %s = %v", g, ids)
		}
	}

	// Leaving a group changes the display's state and bumps the version.
	before := f.effective("both").Version
	_, err = f.svc.UpdateDisplay(f.ctx, "both", DisplayInput{Name: "both", GroupIDs: f.groupIDs("east"), Enabled: true})
	f.must(err)
	st := f.effective("both")
	if pageOf(st) != "https://all.example/" || st.Version <= before {
		t.Errorf("after leaving lobby: %s v%d (was v%d)", pageOf(st), st.Version, before)
	}
	// Re-saving the same groups (in another order) is not a change.
	before = st.Version
	_, err = f.svc.UpdateDisplay(f.ctx, "both", DisplayInput{Name: "both", GroupIDs: f.groupIDs("east", "east"), Enabled: true})
	f.must(err)
	if v := f.effective("both").Version; v != before {
		t.Errorf("unchanged membership bumped the version %d -> %d", before, v)
	}

	// A group with members cannot be deleted, and deleting a display
	// removes its memberships.
	if err := f.svc.DeleteGroup(f.ctx, f.group("east")); !errors.Is(err, ErrInUse) {
		t.Errorf("delete group with members: %v", err)
	}
	f.must(f.svc.DeleteDisplay(f.ctx, "both"))
	f.must(f.svc.DeleteDisplay(f.ctx, "east-only"))
	f.must(f.svc.DeleteGroup(f.ctx, f.group("east")))
	m, err := f.svc.Memberships(f.ctx)
	f.must(err)
	if _, ok := m["both"]; ok || len(m) != 1 {
		t.Errorf("memberships after deletes: %v", m)
	}
}

func TestWinnerTieBreak(t *testing.T) {
	// Rows from before SetVersion existed all carry 0; the choice must
	// still be deterministic.
	scopes := []models.Scope{{Key: "group:2"}, {Key: "group:10"}, {Key: ScopeAll}}
	sc, ok := winner(scopes, "display:x")
	if !ok || sc.Key != "group:2" {
		t.Errorf("tie: %v %v", sc.Key, ok)
	}
	rev := []models.Scope{scopes[2], scopes[1], scopes[0]}
	if sc2, _ := winner(rev, "display:x"); sc2.Key != sc.Key {
		t.Errorf("tie break depends on order: %s vs %s", sc.Key, sc2.Key)
	}
	if sc, ok := winner([]models.Scope{{Key: ScopeAll}}, "display:x"); !ok || sc.Key != ScopeAll {
		t.Errorf("all only: %v %v", sc.Key, ok)
	}
	if _, ok := winner(nil, "display:x"); ok {
		t.Error("no scopes should have no winner")
	}
}

func TestParseScopeKey(t *testing.T) {
	good := map[string]ScopeKind{"all": KindAll, "group:12": KindGroup, "display:a-1": KindDisplay}
	for k, want := range good {
		kind, _, err := ParseScopeKey(k)
		if err != nil || kind != want {
			t.Errorf("%s: %v %v", k, kind, err)
		}
	}
	for _, k := range []string{"", "ALL", "group:", "group:lobby", "group:0", "group:012", "group:+1", "group:-1", "group:99999999999", "display:", "display:a:b", "zone:x"} {
		if _, _, err := ParseScopeKey(k); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q: %v, want ErrInvalid", k, err)
		}
	}
}
