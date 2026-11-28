package controller

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/the-maldridge/webapp/webapptest"

	"github.com/the-maldridge/playout/internal/controller/modules/control"
	"github.com/the-maldridge/playout/internal/controller/service"
	"github.com/the-maldridge/playout/internal/proto"
)

// switched reads a prepare followed by its commit, and returns the prepared
// state and the commit time.
func (f *fake) switched(t *testing.T) (proto.State, int64) {
	t.Helper()
	m := f.next(t)
	p, ok := m.(proto.Prepare)
	if !ok {
		t.Fatalf("got %T %+v, want prepare", m, m)
	}
	m = f.next(t)
	c, ok := m.(proto.Commit)
	if !ok {
		t.Fatalf("got %T %+v, want commit", m, m)
	}
	if c.ID != p.ID {
		t.Fatalf("commit %q for prepare %q", c.ID, p.ID)
	}
	return p.State, c.AtMS
}

// layerPath is the page that changes the layer v names: Override for an
// intervention, Control otherwise. The field itself is not sent; the page
// decides the layer.
func layerPath(v url.Values) string {
	if v.Get("layer") == service.LayerIntervention {
		return control.OverridePath
	}
	return control.Path
}

// control posts one action to the page for its layer and returns the
// result page it redirects to.
func (la *liveApp) control(t *testing.T, v url.Values) string {
	t.Helper()
	resp := la.PostFormValues(layerPath(v), v)
	body := webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("control %v = %d:\n%s", v, resp.StatusCode, body)
	}
	return webapptest.Body(t, la.Follow(resp))
}

func TestPhase6Acceptance(t *testing.T) {
	la := newLiveApp(t)
	signInAdmin(t, la.App)
	lobby := createGroup(t, la.App, "Lobby")
	cafe := createGroup(t, la.App, "Cafe")
	lobbyKey, cafeKey := "group:"+lobby, "group:"+cafe
	tokens := map[string]string{
		"lobby-1": createDisplay(t, la.App, "lobby-1", lobby),
		"lobby-2": createDisplay(t, la.App, "lobby-2", lobby),
		"cafe-1":  createDisplay(t, la.App, "cafe-1", cafe),
	}
	top := t // fakes started in subtests must outlive them
	l1 := la.start(t, "lobby-1", tokens["lobby-1"], nil)
	l2 := la.start(t, "lobby-2", tokens["lobby-2"], nil)
	c1 := la.start(t, "cafe-1", tokens["cafe-1"], nil)
	for _, f := range []*fake{l1, l2, c1} {
		if st := f.state(t); st.Layer != proto.LayerFallback {
			t.Fatalf("initial %+v", st)
		}
	}
	la.waitOnline(t, 3)
	quiet := func(fs ...*fake) {
		t.Helper()
		for _, f := range fs {
			f.quiet(t, 150*time.Millisecond)
		}
	}

	// Media for the playlists, the blank image, and the fallback graphic.
	webapptest.Body(t, uploadFiles(t, la.App, upload{"a.jpg", testJPEG(t, 9, 9, 21)}, upload{"b.jpg", testJPEG(t, 11, 9, 22)}))
	library(t, la.App).Wait()
	media := assets(t, la.App)
	mkPlaylist := func(name string, items ...string) string {
		p, err := la.svc.CreatePlaylist(t.Context(), name)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range items {
			if _, err := la.svc.AddItem(t.Context(), p.ID, media[n].ID, 0, ""); err != nil {
				t.Fatal(err)
			}
		}
		return strconv.Itoa(int(p.ID))
	}
	loop, alert := mkPlaylist("Loop", "a.jpg", "b.jpg"), mkPlaylist("Alert", "b.jpg")
	const content, intervention = "content", "intervention"
	const dash, news = "https://dash.example/", "https://lobby.example/news"

	var epoch int64
	var alertState proto.State
	t.Run("content: a playlist everywhere, a dashboard on one display", func(t *testing.T) {
		page := la.control(t, url.Values{"target": {service.ScopeAll}, "layer": {content}, "action": {"playlist"}, "playlist_id": {loop}})
		for _, f := range []*fake{l1, l2, c1} {
			st, _ := f.switched(t)
			if st.Layer != proto.LayerContent || st.Mode != proto.ModePlaylist || len(st.Playlist.Items) != 2 || len(st.Playlist.Assets) != 2 {
				t.Fatalf("prepared %+v", st)
			}
			if epoch == 0 {
				epoch = st.Playlist.EpochMS
			}
			if st.Playlist.EpochMS != epoch || st.Playlist.Items[0].DurMS != service.DefaultImageDurMS {
				t.Errorf("playlist %+v", st.Playlist)
			}
		}
		if !strings.Contains(page, "Set the content of All displays to a playlist") || !strings.Contains(page, "applied to 3.") {
			t.Errorf("result:\n%s", page)
		}

		la.control(t, url.Values{"target": {"display:lobby-2"}, "layer": {content}, "action": {"page"}, "page_id": la.pageForm(t, dash)})
		if st, _ := l2.switched(t); st.Layer != proto.LayerContent || pageOf(st) != dash {
			t.Errorf("dashboard %+v", st)
		}
		quiet(l1, c1)
	})

	t.Run("takeover a group: prepare then commit on its players only, at one time, over their content", func(t *testing.T) {
		page := la.control(t, url.Values{"target": {lobbyKey}, "layer": {intervention}, "action": {"page"}, "page_id": la.pageForm(t, news)})
		s1, at1 := l1.switched(t)
		s2, at2 := l2.switched(t)
		if at1 != at2 || at1 == 0 {
			t.Errorf("commit times %d and %d", at1, at2)
		}
		for _, s := range []proto.State{s1, s2} {
			if s.Layer != proto.LayerIntervention || pageOf(s) != news || s.Page.Navigate {
				t.Errorf("prepared %+v", s)
			}
		}
		if s1.Content == nil || s1.Content.Playlist == nil || s1.Content.Playlist.EpochMS != epoch {
			t.Errorf("lobby-1 covers %+v", s1.Content)
		}
		if s2.Content == nil || pageOf(*s2.Content) != dash {
			t.Errorf("lobby-2 covers %+v", s2.Content)
		}
		quiet(c1)
		if !strings.Contains(page, "Took over Group Lobby with a web page") || !strings.Contains(page, "applied to 2.") {
			t.Errorf("result:\n%s", page)
		}
	})

	t.Run("an intervention on all: the group's own intervention still wins", func(t *testing.T) {
		page := la.control(t, url.Values{"target": {service.ScopeAll}, "layer": {intervention}, "action": {"playlist"}, "playlist_id": {alert}})
		st, _ := c1.switched(t)
		if st.Layer != proto.LayerIntervention || st.Mode != proto.ModePlaylist || len(st.Playlist.Items) != 1 ||
			st.Content == nil || st.Content.Playlist.EpochMS != epoch {
			t.Errorf("prepared %+v", st)
		}
		alertState = st
		if got := st.Assets(); len(got) != 2 {
			t.Errorf("manifest %v, want both images (the alert's and the loop's)", got)
		}
		quiet(l1, l2)
		if !strings.Contains(page, "applied to 1, 2 unchanged (an intervention or a narrower setting covers them).") {
			t.Errorf("result:\n%s", page)
		}
	})

	t.Run("the playlist epochs survive a reconnect", func(t *testing.T) {
		// Compared with the prepared state: the fake applies a commit only
		// after the lead time, which may not have passed yet.
		before := alertState
		c1.stop()
		c1.ended(t)
		again := la.start(top, "cafe-1", tokens["cafe-1"], nil)
		st := again.state(t)
		if st.Playlist == nil || st.Content == nil || st.Content.Playlist.EpochMS != epoch || !proto.SameContent(st, before) {
			t.Errorf("after reconnect %+v, before %+v", st, before)
		}
		c1 = again
	})

	t.Run("the fallback graphic reaches every display", func(t *testing.T) {
		page := la.control(t, url.Values{"action": {"fallback"}, "fallback_asset_id": {strconv.Itoa(int(media["a.jpg"].ID))}})
		for _, f := range []*fake{l1, l2, c1} {
			if st := f.state(t); st.Fallback == nil || st.Fallback.ID != *media["a.jpg"].SHA256 {
				t.Errorf("fallback %+v", st.Fallback)
			}
		}
		if !strings.Contains(page, "Changed the fallback graphic") || !strings.Contains(page, "sent to 3 connected") {
			t.Errorf("result:\n%s", page)
		}
	})

	t.Run("blank: an image, the fallback graphic, or black", func(t *testing.T) {
		la.control(t, url.Values{"target": {"display:lobby-1"}, "layer": {intervention}, "action": {"blank"}, "blank_asset_id": {strconv.Itoa(int(media["b.jpg"].ID))}})
		if st, _ := l1.switched(t); st.Mode != proto.ModeBlank || st.BlankAsset == nil || st.BlankAsset.ID != *media["b.jpg"].SHA256 {
			t.Errorf("image blank %+v", st)
		}
		quiet(l2)

		la.control(t, url.Values{"target": {cafeKey}, "layer": {intervention}, "action": {"blank"}, "blank_asset_id": {""}})
		if st, _ := c1.switched(t); st.Mode != proto.ModeBlank || st.BlankAsset == nil || st.BlankAsset.ID != *media["a.jpg"].SHA256 {
			t.Errorf("fallback blank %+v", st)
		}
		la.control(t, url.Values{"target": {cafeKey}, "layer": {intervention}, "action": {"blank"}, "blank_asset_id": {"black"}})
		if st, _ := c1.switched(t); st.Mode != proto.ModeBlank || st.BlankAsset != nil || st.Content == nil {
			t.Errorf("black blank %+v", st)
		}
	})

	t.Run("clearing interventions reveals what is under them", func(t *testing.T) {
		la.control(t, url.Values{"target": {"display:lobby-1"}, "layer": {intervention}, "action": {"clear"}})
		if st, _ := l1.switched(t); pageOf(st) != news {
			t.Errorf("after clearing the display's: %+v", st)
		}
		la.control(t, url.Values{"target": {lobbyKey}, "layer": {intervention}, "action": {"clear"}})
		for _, f := range []*fake{l1, l2} {
			if st, _ := f.switched(t); st.Layer != proto.LayerIntervention || st.Mode != proto.ModePlaylist {
				t.Errorf("after clearing the group's, the all intervention: %+v", st)
			}
		}
		la.control(t, url.Values{"target": {cafeKey}, "layer": {intervention}, "action": {"clear"}})
		c1.switched(t)
		la.control(t, url.Values{"target": {service.ScopeAll}, "layer": {intervention}, "action": {"clear"}})
		want := map[*fake]string{l1: proto.ModePlaylist, l2: dash, c1: proto.ModePlaylist}
		for f, w := range want {
			st, _ := f.switched(t)
			if st.Layer != proto.LayerContent || pageOf(st) != w || (st.Playlist != nil && st.Playlist.EpochMS != epoch) {
				t.Errorf("back to content: %+v, want %s", st, w)
			}
		}

		// Clearing what is not set changes nothing and says so.
		page := la.control(t, url.Values{"target": {lobbyKey}, "layer": {intervention}, "action": {"clear"}})
		if !strings.Contains(page, "Group Lobby had no intervention set") {
			t.Errorf("no-op clear:\n%s", page)
		}
		quiet(l1, l2, c1)

		// Clearing the dashboard: lobby-2 falls back to the all content.
		la.control(t, url.Values{"target": {"display:lobby-2"}, "layer": {content}, "action": {"clear"}})
		if st, _ := l2.switched(t); st.Mode != proto.ModePlaylist || st.Playlist.EpochMS != epoch {
			t.Errorf("after clearing the dashboard: %+v", st)
		}
	})

	t.Run("invalid input is rejected and nothing is sent", func(t *testing.T) {
		empty, err := la.svc.CreatePlaylist(t.Context(), "Empty")
		if err != nil {
			t.Fatal(err)
		}
		for name, tc := range map[string]struct {
			v    url.Values
			want string
		}{
			"no page":           {url.Values{"action": {"page"}}, "choose a page"},
			"missing page":      {url.Values{"action": {"page"}, "page_id": {"999"}}, "not found"},
			"empty playlist":    {url.Values{"action": {"playlist"}, "playlist_id": {strconv.Itoa(int(empty.ID))}}, "has no items"},
			"no playlist":       {url.Values{"action": {"playlist"}}, "choose a playlist"},
			"unknown action":    {url.Values{"action": {"explode"}}, "choose an action"},
			"bad target":        {url.Values{"action": {"blank"}, "target": {"group:x"}}, "choose a target"},
			"missing group":     {url.Values{"action": {"blank"}, "target": {"group:999"}}, "not found"},
			"missing image":     {url.Values{"action": {"blank"}, "blank_asset_id": {"999"}}, "not found"},
			"blank content":     {url.Values{"action": {"blank"}, "layer": {content}}, "blank is an intervention"},
			"override fallback": {url.Values{"action": {"fallback"}, "fallback_asset_id": {"999"}}, "set on the Control page"},
			"video fallback":    {url.Values{"action": {"fallback"}, "layer": {content}, "fallback_asset_id": {"999"}}, "not found"},
		} {
			v := tc.v
			if v.Get("target") == "" {
				v.Set("target", service.ScopeAll)
			}
			if v.Get("layer") == "" {
				v.Set("layer", intervention)
			}
			resp := la.PostFormValues(layerPath(v), v)
			body := webapptest.Body(t, resp)
			if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, tc.want) {
				t.Errorf("%s: %d, want 422 with %q", name, resp.StatusCode, tc.want)
			}
		}
		quiet(l1, l2, c1)
	})

	t.Run("the page lists what is set and needs an admin with CSRF", func(t *testing.T) {
		body := webapptest.Body(t, la.Get(control.Path))
		for _, want := range []string{"All displays", "Loop", "Lobby (2)", "Display lobby-1", `name="fallback_asset_id"`,
			`<span class="tag is-info is-light">content</span>`} {
			if !strings.Contains(body, want) {
				t.Errorf("control page lacks %q", want)
			}
		}
		if strings.Contains(body, `value="blank"`) {
			t.Error("control page offers a blank")
		}
		body = webapptest.Body(t, la.Get(control.OverridePath))
		for _, want := range []string{"All displays", "Loop", `value="blank"`, "Fallback graphic (a.jpg)"} {
			if !strings.Contains(body, want) {
				t.Errorf("override page lacks %q", want)
			}
		}
		if strings.Contains(body, `name="fallback_asset_id"`) {
			t.Error("override page offers the fallback graphic")
		}
		for _, path := range []string{control.Path, control.OverridePath} {
			resp := la.PostFormNoCSRF(path, "target=all&action=clear")
			webapptest.Body(t, resp)
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("%s without CSRF = %d", path, resp.StatusCode)
			}
			rec := bearer(la.App, http.MethodGet, path, tokens["cafe-1"])
			if rec.Code != http.StatusForbidden {
				t.Errorf("display token on %s = %d", path, rec.Code)
			}
		}
	})
}
