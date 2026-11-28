package controller

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/the-maldridge/webapp"
	"github.com/the-maldridge/webapp/webapptest"

	"github.com/the-maldridge/playout/internal/controller/models"
	mediamod "github.com/the-maldridge/playout/internal/controller/modules/media"
	"github.com/the-maldridge/playout/internal/controller/service"
	"github.com/the-maldridge/playout/internal/proto"
)

func testJPEG(t *testing.T, w, h int, shade uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := range w {
		for y := range h {
			img.Set(x, y, color.RGBA{uint8(x), uint8(y), shade, 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// testClip makes a short video, skipping the test when ffmpeg is missing.
func testClip(t *testing.T) []byte {
	t.Helper()
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("SKIP: %s not on PATH; install ffmpeg to run the video upload tests", bin)
		}
	}
	out := filepath.Join(t.TempDir(), "clip.mp4")
	cmd := exec.Command("ffmpeg", "-nostdin", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=duration=2:size=320x240:rate=10", "-c:v", "mpeg4", out)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("making test clip: %v\n%s", err, b)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// fakeMP4 sniffs as video/mp4 but is not a playable video; it needs no
// ffmpeg to make.
func fakeMP4() []byte {
	return append([]byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"), make([]byte, 64)...)
}

type upload struct {
	name string
	data []byte
}

// upload posts files the way the browser form does: the CSRF field first,
// then the file parts.
func uploadFiles(t *testing.T, a *webapptest.App, files ...upload) *http.Response {
	t.Helper()
	if a.CSRFToken() == "" {
		webapptest.Body(t, a.Get("/media/"))
	}
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	w.WriteField("csrf_token", a.CSRFToken())
	for _, f := range files {
		part, err := w.CreateFormFile("files", f.name)
		if err != nil {
			t.Fatal(err)
		}
		part.Write(f.data)
	}
	w.Close()
	return a.Post(mediamod.UploadPath, w.FormDataContentType(), &body)
}

func library(t *testing.T, a *webapptest.App) *mediamod.Library {
	t.Helper()
	v, ok := a.Module(mediamod.Name)
	if !ok {
		t.Fatal("media module not loaded")
	}
	return v.(*mediamod.Library)
}

func assets(t *testing.T, a *webapptest.App) map[string]models.Asset {
	t.Helper()
	list, err := stateService(t, a).ListAssets(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]models.Asset{}
	for _, x := range list {
		out[x.Name] = x
	}
	return out
}

func hexSum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func TestUploadImageAndVideo(t *testing.T) {
	clip := testClip(t)
	a := newTestApp(t)
	signInAdmin(t, a)
	img := testJPEG(t, 64, 48, 1)

	resp := uploadFiles(t, a, upload{"photo.jpg", img}, upload{"../../clip.mp4", clip})
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/media/?uploaded=2" {
		t.Fatalf("upload = %d to %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	library(t, a).Wait()

	got := assets(t, a)
	if len(got) != 2 {
		t.Fatalf("assets %+v", got)
	}
	photo, video := got["photo.jpg"], got["clip.mp4"] // the path is stripped from the name
	if !photo.Ready() || photo.Kind != proto.KindImage || photo.Ext != "jpg" || photo.DurMS != 0 || *photo.SHA256 != hexSum(img) {
		t.Errorf("photo %+v (error %q)", photo, photo.Error)
	}
	if !video.Ready() || video.Kind != proto.KindVideo || video.Ext != "mp4" || video.DurMS < 1900 || video.DurMS > 2200 {
		t.Errorf("video %+v (error %q)", video, video.Error)
	}

	// The same files again are deduplicated, the video without a second
	// transcode.
	resp = uploadFiles(t, a, upload{"again.jpg", img}, upload{"again.mp4", clip})
	webapptest.Body(t, resp)
	library(t, a).Wait()
	if got := assets(t, a); len(got) != 2 {
		t.Errorf("after a repeat upload, assets are %v", got)
	}

	body := webapptest.Body(t, a.Get("/media/"))
	for _, want := range []string{
		`<img src="/media/` + *photo.SHA256 + `.jpg"`, `<span class="tag is-dark">video</span>`, "0:02",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("media page lacks %s", want)
		}
	}
	if strings.Contains(body, `http-equiv="refresh"`) {
		t.Error("the page keeps refreshing with nothing processing")
	}
}

func TestUploadWithoutFFmpeg(t *testing.T) {
	a := newTestAppWith(t, Config{DataDir: t.TempDir(), FFmpeg: "/nonexistent/ffmpeg", FFprobe: "/nonexistent/ffprobe"})
	signInAdmin(t, a)
	resp := uploadFiles(t, a, upload{"still.jpg", testJPEG(t, 8, 8, 2)}, upload{"movie.mp4", fakeMP4()})
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("upload = %d", resp.StatusCode)
	}
	library(t, a).Wait()
	got := assets(t, a)
	if !got["still.jpg"].Ready() {
		t.Errorf("image without ffmpeg: %+v", got["still.jpg"])
	}
	movie := got["movie.mp4"]
	if movie.Status != models.AssetFailed || !strings.Contains(movie.Error, "video uploads need ffmpeg") {
		t.Errorf("video without ffmpeg: %+v", movie)
	}
	body := webapptest.Body(t, a.Get("/media/"))
	if !strings.Contains(body, "video uploads need ffmpeg") || !strings.Contains(body, ">failed<") {
		t.Errorf("the failure is not shown:\n%s", body)
	}
}

func TestMediaServing(t *testing.T) {
	a := newTestApp(t)
	signInAdmin(t, a)
	img := testJPEG(t, 120, 90, 3)
	webapptest.Body(t, uploadFiles(t, a, upload{"p.jpg", img}))
	library(t, a).Wait()
	sum := hexSum(img)
	path := "/media/" + sum + ".jpg"

	// An admin session, with a Range.
	req, _ := http.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Range", "bytes=10-19")
	resp := a.Do(req)
	body := webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusPartialContent || body != string(img[10:20]) {
		t.Fatalf("ranged GET = %d, %d bytes", resp.StatusCode, len(body))
	}
	if resp.Header.Get("Content-Range") != "bytes 10-19/"+strconv.Itoa(len(img)) {
		t.Errorf("Content-Range %q", resp.Header.Get("Content-Range"))
	}
	for k, want := range map[string]string{
		"Content-Type": "image/jpeg", "X-Content-Type-Options": "nosniff",
		"Cache-Control": "private, max-age=31536000, immutable", "Etag": `"` + sum + `"`,
	} {
		if got := resp.Header.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}

	// A display's token alone, the whole file.
	token := createDisplay(t, a, "lobby")
	rec := bearer(a, http.MethodGet, path, token)
	if rec.Code != http.StatusOK || rec.Body.String() != string(img) {
		t.Errorf("display GET = %d, %d bytes", rec.Code, rec.Body.Len())
	}

	for name, p := range map[string]string{
		"wrong extension":   "/media/" + sum + ".png",
		"unknown hash":      "/media/" + strings.Repeat("0", 64) + ".jpg",
		"upload key":        "/media/uploads",
		"traversal":         "/media/..%2Fplayout.db",
		"not an asset name": "/media/playout.db",
	} {
		resp := a.Get(p)
		webapptest.Body(t, resp)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: GET %s = %d, want 404", name, p, resp.StatusCode)
		}
	}

	a.SignOut()
	resp = a.Get(path)
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("anonymous GET = %d, want 401", resp.StatusCode)
	}
}

func TestDeleteMedia(t *testing.T) {
	a := newTestApp(t)
	signInAdmin(t, a)
	used, free := testJPEG(t, 10, 10, 4), testJPEG(t, 10, 10, 5)
	webapptest.Body(t, uploadFiles(t, a, upload{"used.jpg", used}, upload{"free.jpg", free}))
	library(t, a).Wait()
	got := assets(t, a)

	svc := stateService(t, a)
	p, err := svc.CreatePlaylist(t.Context(), "Loop")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddItem(t.Context(), p.ID, got["used.jpg"].ID, 0, ""); err != nil {
		t.Fatal(err)
	}

	resp := a.PostForm("/media/"+strconv.Itoa(int(got["used.jpg"].ID))+"/delete", "")
	body := webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "playlist item") {
		t.Errorf("delete in-use = %d:\n%s", resp.StatusCode, body)
	}

	resp = a.PostForm("/media/"+strconv.Itoa(int(got["free.jpg"].ID))+"/delete", "")
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("delete = %d", resp.StatusCode)
	}
	if _, ok := assets(t, a)["free.jpg"]; ok {
		t.Error("asset row survived")
	}
	resp = a.Get("/media/" + hexSum(free) + ".jpg")
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("deleted asset still served: %d", resp.StatusCode)
	}
}

// countingReader counts the bytes read from it.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func TestBodyLimits(t *testing.T) {
	// The default upload limit (1 GiB), so the framework's global limit
	// is far above any ordinary form.
	a := newTestApp(t)
	signInAdmin(t, a)
	big := url.Values{"id": {"x"}, "name": {strings.Repeat("n", 4<<20)}}

	// post sends a 4 MiB form and reports the status and how much of the
	// body the server read.
	post := func(withSession bool) (int, int64) {
		t.Helper()
		v := big
		if withSession {
			v = url.Values{"csrf_token": {a.CSRFToken()}, "id": big["id"], "name": big["name"]}
		}
		body := &countingReader{r: strings.NewReader(v.Encode())}
		if withSession {
			// A bare path: the test client supplies its origin and, with
			// it, the session and CSRF cookies.
			req, _ := http.NewRequest(http.MethodPost, "/displays/new", body)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			resp := a.Do(req)
			webapptest.Body(t, resp)
			return resp.StatusCode, body.n
		}
		// An anonymous client with any CSRF cookie makes the CSRF check
		// parse the body, before authentication.
		req := httptest.NewRequest(http.MethodPost, "/displays/new", body)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(&http.Cookie{Name: a.Auth.CSRFName(), Value: "forged"})
		rec := httptest.NewRecorder()
		a.Handler.ServeHTTP(rec, req)
		return rec.Code, body.n
	}
	const ceiling = webapp.DefaultMaxBodyBytes + 64<<10
	if code, n := post(true); n > ceiling || code == http.StatusUnprocessableEntity {
		t.Errorf("admin 4 MiB form: %d, read %d bytes; want refused after at most 1 MiB", code, n)
	}
	if code, n := post(false); n > ceiling || code < 400 {
		t.Errorf("anonymous 4 MiB form with a CSRF cookie: %d, read %d bytes; want refused after at most 1 MiB", code, n)
	}

	// An upload over its own limit is refused and leaves nothing behind.
	small := newTestAppWith(t, Config{DataDir: t.TempDir(), MaxUploadBytes: 64 << 10})
	signInAdmin(t, small)
	resp := uploadFiles(t, small, upload{"huge.jpg", append(testJPEG(t, 8, 8, 6), make([]byte, 128<<10)...)})
	webapptest.Body(t, resp)
	if resp.StatusCode == http.StatusSeeOther {
		t.Errorf("an upload over the limit was accepted")
	}
	if got := assets(t, small); len(got) != 0 {
		t.Errorf("assets after refused upload: %v", got)
	}
}

func TestUploadOverOneMiB(t *testing.T) {
	a := newTestApp(t)
	signInAdmin(t, a)
	img := append(testJPEG(t, 16, 16, 7), make([]byte, 3<<20)...)
	resp := uploadFiles(t, a, upload{"big.jpg", img})
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("3 MiB upload = %d", resp.StatusCode)
	}
	library(t, a).Wait()
	if x := assets(t, a)["big.jpg"]; !x.Ready() || x.Bytes != int64(len(img)) {
		t.Errorf("big upload %+v", x)
	}
}

var itemRE = regexp.MustCompile(`/items/(\d+)/edit`)

func TestPlaylistEditing(t *testing.T) {
	a := newTestApp(t)
	signInAdmin(t, a)
	webapptest.Body(t, uploadFiles(t, a,
		upload{"one.jpg", testJPEG(t, 9, 9, 8)},
		upload{"two.jpg", testJPEG(t, 9, 9, 9)},
		upload{"three.jpg", testJPEG(t, 9, 9, 10)}))
	library(t, a).Wait()
	got := assets(t, a)

	resp := a.PostFormValues("/playlists/new", url.Values{"name": {"Lobby loop"}})
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create = %d", resp.StatusCode)
	}
	base := resp.Header.Get("Location")

	add := func(name, secs, fit string) {
		t.Helper()
		resp := a.PostFormValues(base+"/items", url.Values{
			"asset_id": {strconv.Itoa(int(got[name].ID))}, "seconds": {secs}, "fit": {fit},
		})
		if body := webapptest.Body(t, resp); resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("add %s = %d:\n%s", name, resp.StatusCode, body)
		}
	}
	add("one.jpg", "", "cover")
	add("two.jpg", "5.5", "contain")
	add("three.jpg", "3", "cover")

	// order lists the item names in the order the page renders them.
	order := func() []string {
		t.Helper()
		body := webapptest.Body(t, a.Get(base))
		// Only the items table: the add form below lists every asset.
		body, _, _ = strings.Cut(body, "Add media")
		names := []string{}
		for _, n := range []string{"one.jpg", "two.jpg", "three.jpg"} {
			if strings.Contains(body, n) {
				names = append(names, n)
			}
		}
		sort.Slice(names, func(i, j int) bool { return strings.Index(body, names[i]) < strings.Index(body, names[j]) })
		return names
	}
	if got := strings.Join(order(), ","); got != "one.jpg,two.jpg,three.jpg" {
		t.Fatalf("order after adding: %s", got)
	}

	body := webapptest.Body(t, a.Get(base))
	if !strings.Contains(body, `value="8"`) || !strings.Contains(body, `value="5.5"`) || !strings.Contains(body, "16.5 s per loop") {
		t.Errorf("durations not rendered:\n%s", body)
	}
	ids := itemRE.FindAllStringSubmatch(body, -1)
	if len(ids) != 3 {
		t.Fatalf("item ids %v", ids)
	}
	first, second, third := ids[0][1], ids[1][1], ids[2][1]

	post := func(path string, v url.Values) int {
		t.Helper()
		resp := a.PostFormValues(base+path, v)
		webapptest.Body(t, resp)
		return resp.StatusCode
	}
	if c := post("/items/"+third+"/move", url.Values{"dir": {"up"}}); c != http.StatusSeeOther {
		t.Fatalf("move = %d", c)
	}
	if got := strings.Join(order(), ","); got != "one.jpg,three.jpg,two.jpg" {
		t.Errorf("after moving three up: %s", got)
	}
	if c := post("/items/"+first+"/remove", nil); c != http.StatusSeeOther {
		t.Fatalf("remove = %d", c)
	}
	if got := strings.Join(order(), ","); got != "three.jpg,two.jpg" {
		t.Errorf("after removing one: %s", got)
	}
	if c := post("/items/"+second+"/edit", url.Values{"seconds": {"12"}, "fit": {"cover"}}); c != http.StatusSeeOther {
		t.Fatalf("edit = %d", c)
	}

	// It persisted, in order.
	pid, _ := strconv.Atoi(strings.TrimPrefix(base, "/playlists/"))
	p, err := stateService(t, a).GetPlaylist(t.Context(), uint(pid))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Items) != 2 || p.Items[0].Asset.Name != "three.jpg" || p.Items[1].Asset.Name != "two.jpg" ||
		p.Items[1].DurMS != 12000 || p.Items[1].Fit != proto.FitCover || p.Items[0].DurMS != 3000 {
		t.Errorf("stored playlist %+v", p.Items)
	}

	// Bad input re-renders with a reason.
	for name, tc := range map[string]struct {
		path string
		v    url.Values
		want string
	}{
		"zero seconds":   {"/items/" + second + "/edit", url.Values{"seconds": {"0"}, "fit": {"cover"}}, "number of seconds"},
		"bad fit":        {"/items/" + second + "/edit", url.Values{"seconds": {"5"}, "fit": {"stretch"}}, "fit"},
		"no asset":       {"/items", url.Values{"seconds": {"5"}}, "choose a media file"},
		"bad direction":  {"/items/" + second + "/move", url.Values{"dir": {"sideways"}}, "up or down"},
		"duplicate name": {"/rename", url.Values{"name": {"Lobby loop "}}, ""},
	} {
		resp := a.PostFormValues(base+tc.path, tc.v)
		body := webapptest.Body(t, resp)
		if tc.want == "" {
			continue
		}
		if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, tc.want) {
			t.Errorf("%s = %d, want 422 with %q", name, resp.StatusCode, tc.want)
		}
	}

	// An item of another playlist cannot be edited through this one.
	resp = a.PostFormValues("/playlists/new", url.Values{"name": {"Other"}})
	webapptest.Body(t, resp)
	other := resp.Header.Get("Location")
	resp = a.PostFormValues(other+"/items/"+second+"/remove", nil)
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("cross-playlist remove = %d, want 404", resp.StatusCode)
	}

	// Playlist forms require CSRF.
	resp = a.PostFormNoCSRF(base+"/items/"+second+"/remove", "")
	webapptest.Body(t, resp)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("remove without CSRF = %d", resp.StatusCode)
	}
}

// TestPlaylistChangePushes checks that editing a playing playlist sends the
// displays playing it their new state.
func TestPlaylistChangePushes(t *testing.T) {
	la := newLiveApp(t)
	signInAdmin(t, la.App)
	webapptest.Body(t, uploadFiles(t, la.App, upload{"a.jpg", testJPEG(t, 9, 9, 11)}, upload{"b.jpg", testJPEG(t, 13, 7, 200)}))
	library(t, la.App).Wait()
	got := assets(t, la.App)

	p, err := la.svc.CreatePlaylist(t.Context(), "Loop")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := la.svc.AddItem(t.Context(), p.ID, got["a.jpg"].ID, 0, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := la.svc.SetScope(t.Context(), "all", service.LayerContent, scopePlaylist(p.ID)); err != nil {
		t.Fatal(err)
	}
	token := createDisplay(t, la.App, "east")
	f := la.start(t, "east", token, nil)
	if st := f.state(t); st.Mode != proto.ModePlaylist || len(st.Playlist.Items) != 1 {
		t.Fatalf("initial %+v", st)
	}

	resp := la.PostFormValues("/playlists/"+strconv.Itoa(int(p.ID))+"/items", url.Values{"asset_id": {strconv.Itoa(int(got["b.jpg"].ID))}})
	if body := webapptest.Body(t, resp); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("add = %d:\n%s", resp.StatusCode, body)
	}
	st := f.state(t)
	if len(st.Playlist.Items) != 2 || st.Playlist.Items[1].AssetID != hexSum(testJPEG(t, 13, 7, 200)) {
		t.Errorf("pushed %+v", st.Playlist)
	}
}

func scopePlaylist(id uint) service.ScopeInput {
	return service.ScopeInput{Mode: proto.ModePlaylist, PlaylistID: id}
}
