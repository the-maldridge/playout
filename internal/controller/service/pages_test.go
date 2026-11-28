package service

import (
	"errors"
	"strings"
	"testing"

	"github.com/the-maldridge/playout/internal/controller/models"
	"github.com/the-maldridge/playout/internal/proto"
)

func TestCreatePageValidates(t *testing.T) {
	f := newFixture(t)
	if _, err := f.svc.CreatePage(f.ctx, PageInput{Name: " Dash ", URL: " https://dash.example/ ", Navigate: true}); err != nil {
		t.Fatal(err)
	}
	ps, err := f.svc.ListPages(f.ctx)
	f.must(err)
	if len(ps) != 1 || ps[0].Name != "Dash" || ps[0].URL != "https://dash.example/" || !ps[0].Navigate {
		t.Errorf("saved %+v", ps)
	}
	for name, c := range map[string]struct {
		in   PageInput
		want error
	}{
		"javascript url": {PageInput{Name: "x", URL: "javascript:alert(1)"}, ErrInvalid},
		"file url":       {PageInput{Name: "x", URL: "file:///etc/passwd"}, ErrInvalid},
		"no url":         {PageInput{Name: "x"}, ErrInvalid},
		"no name":        {PageInput{URL: "https://x.example/"}, ErrInvalid},
		"long url":       {PageInput{Name: "x", URL: "https://x.example/" + strings.Repeat("a", MaxPageURL)}, ErrInvalid},
		"same name":      {PageInput{Name: "Dash", URL: "https://other.example/"}, ErrExists},
	} {
		if _, err := f.svc.CreatePage(f.ctx, c.in); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
}

// TestUpdatePageReachesDisplays checks that scopes refer to a page, so a new
// URL is in the next state, under a new version.
func TestUpdatePageReachesDisplays(t *testing.T) {
	f := newFixture(t)
	f.display("hall", "lobby")
	f.display("cafe", "")
	dash, err := f.svc.CreatePage(f.ctx, PageInput{Name: "Dash", URL: "https://dash.example/"})
	f.must(err)
	f.setOn(f.gscope("lobby"), LayerContent, ScopeInput{Mode: proto.ModePage, PageID: dash.ID})
	f.setOn(DisplayScope("cafe"), LayerIntervention, ScopeInput{Mode: proto.ModePage, PageID: dash.ID})
	before := f.valid("hall")

	keys, err := f.svc.PageScopes(f.ctx, dash.ID)
	f.must(err)
	if len(keys) != 2 || keys[0] != DisplayScope("cafe") || keys[1] != f.gscope("lobby") {
		t.Errorf("scopes %v", keys)
	}

	f.must(f.svc.UpdatePage(f.ctx, dash.ID, PageInput{Name: "Dash", URL: "https://dash-2.example/", Navigate: true}))
	after := f.valid("hall")
	if pageOf(after) != "https://dash-2.example/" || !after.Page.Navigate || after.Version <= before.Version {
		t.Errorf("after the edit %+v (before %+v)", after, before)
	}
	if st := f.valid("cafe"); st.Layer != proto.LayerIntervention || pageOf(st) != "https://dash-2.example/" {
		t.Errorf("cafe %+v", st)
	}

	if err := f.svc.UpdatePage(f.ctx, dash.ID, PageInput{Name: "Dash", URL: "ftp://x/"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("bad URL: %v", err)
	}
	if err := f.svc.UpdatePage(f.ctx, 4242, PageInput{Name: "Gone", URL: "https://x.example/"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown page: %v", err)
	}
	other, err := f.svc.CreatePage(f.ctx, PageInput{Name: "Other", URL: "https://other.example/"})
	f.must(err)
	if err := f.svc.UpdatePage(f.ctx, other.ID, PageInput{Name: "Dash", URL: "https://other.example/"}); !errors.Is(err, ErrExists) {
		t.Errorf("rename onto another page: %v", err)
	}
}

func TestDeletePage(t *testing.T) {
	f := newFixture(t)
	f.display("hall", "")
	p, err := f.svc.CreatePage(f.ctx, PageInput{Name: "Dash", URL: "https://dash.example/"})
	f.must(err)
	f.setOn(ScopeAll, LayerContent, ScopeInput{Mode: proto.ModePage, PageID: p.ID})
	if err := f.svc.DeletePage(f.ctx, p.ID); !errors.Is(err, ErrInUse) {
		t.Fatalf("delete while showing: %v", err)
	}
	f.clearOn(ScopeAll, LayerContent)
	f.must(f.svc.DeletePage(f.ctx, p.ID))
	if _, err := f.svc.GetPage(f.ctx, p.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("after delete: %v", err)
	}
	if err := f.svc.DeletePage(f.ctx, p.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete twice: %v", err)
	}
}

// TestMissingPageDegrades covers a scope whose page row went away some
// other way: the display gets the fallback, not an error.
func TestMissingPageDegrades(t *testing.T) {
	f := newFixture(t)
	f.display("hall", "")
	in := f.page("https://dash.example/")
	f.setOn(ScopeAll, LayerContent, in)
	f.must(f.svc.db.Where("id = ?", in.PageID).Delete(&models.Page{}).Error)
	if st := f.valid("hall"); st.Layer != proto.LayerFallback {
		t.Errorf("state %+v, want the fallback", st)
	}
}
