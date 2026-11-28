package proto

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
)

func items(durs ...int64) []Item {
	out := make([]Item, len(durs))
	for i, d := range durs {
		out[i] = Item{AssetID: string(rune('a' + i)), DurMS: d, Fit: FitCover}
	}
	return out
}

// The vectors from DESIGN.md §4. shell.js must pass the same table.
func TestPositionDesignVectors(t *testing.T) {
	p := Playlist{EpochMS: 1000, Items: items(5000, 10000, 5000)}
	cases := []struct {
		now     int64
		idx     int
		offset  int64
		comment string
	}{
		{1000, 0, 0, "epoch"},
		{5999, 0, 4999, "end of first item"},
		{6000, 1, 0, "start of second item"},
		{15999, 1, 9999, "end of second item"},
		{21000, 0, 0, "wraps to cycle 1"},
		{500, 2, 4500, "before epoch wraps back (DESIGN had (0, 0); see NOTES)"},
	}
	for _, c := range cases {
		idx, off := Position(p, c.now)
		if idx != c.idx || off != c.offset {
			t.Errorf("%s: Position(now=%d) = (%d, %d), want (%d, %d)",
				c.comment, c.now, idx, off, c.idx, c.offset)
		}
	}
}

func TestPositionDegenerate(t *testing.T) {
	cases := []struct {
		name   string
		p      Playlist
		now    int64
		idx    int
		offset int64
	}{
		{"empty", Playlist{EpochMS: 1000}, 5000, 0, 0},
		{"nil items", Playlist{}, 0, 0, 0},
		{"all zero durations", Playlist{Items: items(0, 0)}, 12345, 0, 0},
		{"negative durations", Playlist{Items: items(-5, -1)}, 12345, 0, 0},
		{"zero item skipped", Playlist{Items: items(0, 3000)}, 100, 1, 100},
		{"zero item skipped mid", Playlist{Items: items(2000, 0, 3000)}, 2500, 2, 500},
		{"single item", Playlist{EpochMS: 0, Items: items(4000)}, 9000, 0, 1000},
		{"far future", Playlist{EpochMS: 0, Items: items(5000, 10000, 5000)}, 20000*1_000_000_000 + 7000, 1, 2000},
		{"negative epoch", Playlist{EpochMS: -10000, Items: items(4000)}, 0, 0, 2000},
	}
	for _, c := range cases {
		idx, off := Position(c.p, c.now)
		if idx != c.idx || off != c.offset {
			t.Errorf("%s: Position = (%d, %d), want (%d, %d)", c.name, idx, off, c.idx, c.offset)
		}
	}
}

func sampleState() State {
	return State{
		Version: 42,
		Mode:    ModePlaylist,
		Layer:   LayerContent,
		Playlist: &Playlist{
			EpochMS: 1700000000000,
			Items: []Item{
				{AssetID: "aa", DurMS: 8000, Fit: FitCover},
				{AssetID: "bb", DurMS: 12000, Fit: FitContain},
			},
			Assets: []Asset{
				{ID: "aa", Kind: KindImage, Ext: "jpg", Bytes: 1234},
				{ID: "bb", Kind: KindVideo, Ext: "mp4", Bytes: 99999, DurMS: 11500},
			},
		},
		FadeMS: 600,
	}
}

func TestMessageRoundTrip(t *testing.T) {
	msgs := []Message{
		Hello{DisplayID: "lobby", AppliedVersion: 7, PlayerVersion: "v1"},
		StateMsg{State: sampleState()},
		StateMsg{State: State{Version: 3, Mode: ModePage, Page: &Page{URL: "https://example.com/", Navigate: true}}},
		StateMsg{State: State{Version: 4, Mode: ModeBlank, BlankAsset: &Asset{ID: "cc", Kind: KindImage, Ext: "png"}}},
		StateMsg{State: State{Version: 5, Mode: ModeBlank}},
		Prepare{ID: "sw-1", State: sampleState()},
		Ready{ID: "sw-1"},
		Commit{ID: "sw-1", AtMS: 1700000000500},
		Ping{T: 123},
		Pong{T: 123, ServerMS: 456},
		Status{Mode: ModePlaylist, Version: 42, ItemID: "aa", CachePending: 1, Errors: []string{"bad"}, UptimeS: 60},
		Status{},
	}
	seen := map[string]bool{}
	for _, m := range msgs {
		seen[m.Type()] = true
		data, err := Encode(m)
		if err != nil {
			t.Fatalf("Encode(%T): %v", m, err)
		}
		if !json.Valid(data) {
			t.Fatalf("Encode(%T) is not valid JSON: %s", m, data)
		}
		var env map[string]any
		if err := json.Unmarshal(data, &env); err != nil || env["type"] != m.Type() {
			t.Fatalf("Encode(%T) envelope type = %v (err %v): %s", m, env["type"], err, data)
		}
		got, err := Decode(data)
		if err != nil {
			t.Fatalf("Decode(%s): %v", data, err)
		}
		if !reflect.DeepEqual(got, m) {
			t.Errorf("round trip %T:\n got  %#v\n want %#v\n wire %s", m, got, m, data)
		}
	}
	for typ := range constructors {
		if !seen[typ] {
			t.Errorf("message type %q has no round-trip case", typ)
		}
	}
}

func TestWireFieldNames(t *testing.T) {
	data, err := Encode(Prepare{ID: "x", State: sampleState()})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"type":"prepare"`, `"id":"x"`, `"state":{`, `"version":42`, `"epoch_ms":`,
		`"asset_id":"aa"`, `"dur_ms":8000`, `"fade_ms":600`, `"ext":"jpg"`,
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("wire form lacks %s: %s", want, data)
		}
	}
	// Absent optional parts are omitted, not null.
	if strings.Contains(string(data), `"page"`) || strings.Contains(string(data), `"blank_asset"`) {
		t.Errorf("absent page/blank_asset should be omitted: %s", data)
	}
}

func TestDecodeRejects(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		unknown bool
	}{
		{"unknown type", `{"type":"reboot"}`, true},
		{"empty type", `{"type":""}`, true},
		{"missing type", `{"id":"x"}`, false},
		{"null type", `{"type":null}`, false},
		{"not json", `hello`, false},
		{"array", `[1,2]`, false},
		{"wrong field type", `{"type":"commit","at_ms":"soon"}`, false},
	}
	for _, c := range cases {
		_, err := Decode([]byte(c.in))
		if err == nil {
			t.Errorf("%s: Decode(%s) succeeded", c.name, c.in)
			continue
		}
		if errors.Is(err, ErrUnknownType) != c.unknown {
			t.Errorf("%s: errors.Is(ErrUnknownType) = %v, want %v (%v)", c.name, !c.unknown, c.unknown, err)
		}
	}
}

func TestDecodeIgnoresUnknownFields(t *testing.T) {
	m, err := Decode([]byte(`{"type":"ready","id":"x","from_the_future":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if m != (Ready{ID: "x"}) {
		t.Errorf("got %#v", m)
	}
}

type bogus struct{}

func (bogus) Type() string { return "bogus" }

func TestEncodeRejectsUnknownType(t *testing.T) {
	if _, err := Encode(bogus{}); !errors.Is(err, ErrUnknownType) {
		t.Errorf("Encode(bogus) = %v, want ErrUnknownType", err)
	}
	if _, err := Encode(nil); err == nil {
		t.Error("Encode(nil) succeeded")
	}
}

func TestSameContent(t *testing.T) {
	a := sampleState()
	b := sampleState()
	b.Version = 99
	if !SameContent(a, b) {
		t.Error("states differing only in Version should be the same content")
	}
	b.FadeMS = 0 // zero means the default, which is 600
	if !SameContent(a, b) {
		t.Error("fade 0 and fade 600 (the default) should be the same content")
	}
	b.Playlist = &Playlist{EpochMS: a.Playlist.EpochMS + 1, Items: a.Playlist.Items, Assets: a.Playlist.Assets}
	if SameContent(a, b) {
		t.Error("a different epoch is different content")
	}
	// A decoded copy compares equal to the original.
	data, _ := Encode(StateMsg{State: a})
	m, _ := Decode(data)
	if !SameContent(a, m.(StateMsg).State) {
		t.Error("decoded state differs from original")
	}
}

func img(id string) *Asset { return &Asset{ID: id, Kind: KindImage, Ext: "png"} }

func TestStateValidate(t *testing.T) {
	good := sampleState()
	dash := State{Mode: ModePage, Layer: LayerContent, Page: &Page{URL: "https://dash.example/"}}
	cases := []struct {
		name string
		s    State
		ok   bool
	}{
		{"playlist", good, true},
		{"blank black", State{Mode: ModeBlank, Layer: LayerIntervention}, true},
		{"blank image", State{Mode: ModeBlank, Layer: LayerIntervention, BlankAsset: &Asset{ID: "c", Kind: KindImage, Ext: "png"}}, true},
		{"blank video", State{Mode: ModeBlank, Layer: LayerIntervention, BlankAsset: &Asset{ID: "c", Kind: KindVideo, Ext: "mp4"}}, false},
		{"page https", State{Mode: ModePage, Layer: LayerContent, Page: &Page{URL: "https://example.com/x"}}, true},
		{"page http", State{Mode: ModePage, Layer: LayerContent, Page: &Page{URL: "http://10.0.0.1:8080/"}}, true},
		{"page javascript", State{Mode: ModePage, Layer: LayerContent, Page: &Page{URL: "javascript:alert(1)"}}, false},
		{"page file", State{Mode: ModePage, Layer: LayerContent, Page: &Page{URL: "file:///etc/passwd"}}, false},
		{"page data", State{Mode: ModePage, Layer: LayerContent, Page: &Page{URL: "data:text/html,hi"}}, false},
		{"page relative", State{Mode: ModePage, Layer: LayerContent, Page: &Page{URL: "/local"}}, false},
		{"page no host", State{Mode: ModePage, Layer: LayerContent, Page: &Page{URL: "https:///x"}}, false},
		{"page nil", State{Mode: ModePage, Layer: LayerContent}, false},
		{"playlist nil", State{Mode: ModePlaylist, Layer: LayerContent}, false},
		{"unknown mode", State{Mode: "party", Layer: LayerContent}, false},
		{"negative fade", State{Mode: ModeBlank, Layer: LayerIntervention, FadeMS: -1}, false},

		// Layers.
		{"no layer", State{Mode: ModeBlank}, false},
		{"unknown layer", State{Mode: ModeBlank, Layer: "base"}, false},
		{"blank content", State{Mode: ModeBlank, Layer: LayerContent}, false},
		{"fallback", State{Mode: ModeBlank, Layer: LayerFallback, BlankAsset: img("f"), Fallback: img("f")}, true},
		{"fallback page", State{Mode: ModePage, Layer: LayerFallback, Page: &Page{URL: "https://x/"}}, false},
		{"video fallback", State{Mode: ModeBlank, Layer: LayerFallback, Fallback: &Asset{ID: "v", Kind: KindVideo}}, false},
		{"intervention over content", State{Mode: ModeBlank, Layer: LayerIntervention, Content: &dash}, true},
		{"intervention playlist", State{Mode: ModePlaylist, Layer: LayerIntervention, Playlist: good.Playlist, Content: &dash}, true},
		{"content covering content", State{Mode: ModePage, Layer: LayerContent, Page: dash.Page, Content: &dash}, false},
		{"covered blank", State{Mode: ModeBlank, Layer: LayerIntervention, Content: &State{Mode: ModeBlank, Layer: LayerContent}}, false},
		{"covered bad url", State{Mode: ModeBlank, Layer: LayerIntervention, Content: &State{Mode: ModePage, Layer: LayerContent, Page: &Page{URL: "file:///x"}}}, false},
		{"covered nested", State{Mode: ModeBlank, Layer: LayerIntervention, Content: &State{Mode: ModePage, Layer: LayerContent, Page: dash.Page, Content: &dash}}, false},
		{"covered with version", State{Mode: ModeBlank, Layer: LayerIntervention, Content: &State{Version: 3, Mode: ModePage, Layer: LayerContent, Page: dash.Page}}, false},
	}
	for _, c := range cases {
		if err := c.s.Validate(); (err == nil) != c.ok {
			t.Errorf("%s: Validate() = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

func TestPlaylistValidate(t *testing.T) {
	base := func() Playlist { return *sampleState().Playlist }
	mut := []struct {
		name string
		f    func(p *Playlist)
	}{
		{"empty", func(p *Playlist) { p.Items = nil }},
		{"short item", func(p *Playlist) { p.Items[0].DurMS = 999 }},
		{"bad fit", func(p *Playlist) { p.Items[0].Fit = "stretch" }},
		{"missing asset", func(p *Playlist) { p.Assets = p.Assets[:1] }},
		{"duplicate asset", func(p *Playlist) { p.Assets = append(p.Assets, p.Assets[0]) }},
	}
	if err := base().Validate(); err != nil {
		t.Fatalf("base playlist invalid: %v", err)
	}
	for _, m := range mut {
		p := base()
		p.Items = append([]Item(nil), p.Items...)
		p.Assets = append([]Asset(nil), p.Assets...)
		m.f(&p)
		if err := p.Validate(); err == nil {
			t.Errorf("%s: Validate() succeeded", m.name)
		}
	}
}

func TestStateAssets(t *testing.T) {
	s := sampleState()
	if got := s.Assets(); len(got) != 2 {
		t.Errorf("playlist assets = %d, want 2", len(got))
	}
	blank := State{Mode: ModeBlank, BlankAsset: &Asset{ID: "c"}}
	if got := blank.Assets(); len(got) != 1 || got[0].ID != "c" {
		t.Errorf("blank assets = %v", got)
	}
	if got := (State{Mode: ModePage, Page: &Page{URL: "https://x"}}).Assets(); len(got) != 0 {
		t.Errorf("page assets = %v", got)
	}
	// An intervention needs what it shows, what it covers, and the
	// fallback, each once.
	covered := sampleState()
	covered.Version = 0
	over := State{Mode: ModeBlank, Layer: LayerIntervention, BlankAsset: img("aa"), Content: &covered, Fallback: img("f")}
	var ids []string
	for _, a := range over.Assets() {
		ids = append(ids, a.ID)
	}
	if strings.Join(ids, ",") != "aa,bb,f" {
		t.Errorf("intervention assets = %v", ids)
	}
	if (Asset{ID: "ab", Ext: "mp4"}).FileName() != "ab.mp4" {
		t.Error("FileName")
	}
}

// TestPositionSharedVectors runs the vectors shell's position.js is tested
// against too, so the Go and JS implementations share one contract.
func TestPositionSharedVectors(t *testing.T) {
	data, err := os.ReadFile("../player/shell/position_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Cases []struct {
			Name    string  `json:"name"`
			EpochMS int64   `json:"epoch_ms"`
			Durs    []int64 `json:"durs"`
			Now     int64   `json:"now"`
			Idx     int     `json:"idx"`
			Offset  int64   `json:"offset"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Cases) < 10 {
		t.Fatalf("only %d vectors", len(file.Cases))
	}
	for _, c := range file.Cases {
		idx, off := Position(Playlist{EpochMS: c.EpochMS, Items: items(c.Durs...)}, c.Now)
		if idx != c.Idx || off != c.Offset {
			t.Errorf("%s: Position = (%d, %d), want (%d, %d)", c.Name, idx, off, c.Idx, c.Offset)
		}
	}
}
