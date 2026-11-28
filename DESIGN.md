# Digital Signage System: DESIGN.md

Build spec for a digital signage system. A **controller** (a server-rendered web app built on `github.com/the-maldridge/webapp`) drives any number of **players**. Each player is a small CGo-free Go program that shows a full-screen WebView (`github.com/crgimenes/glaze`).

Read this whole file once. Then work through the phases in order. Each phase has a Goal, Deliverables, and Acceptance checks. A phase is done only when every Acceptance item passes. Do not start the next phase before that.

## 0. Working rules

### 0.1 Definition of done (every phase)

```
gofmt -l .                              # prints nothing
go vet ./...
CGO_ENABLED=1 go test -count=1 ./...    # controller tests open real SQLite
make player-nocgo                       # see 0.3; must pass from phase 1 onward
```

Then append a short entry to `NOTES.md` under `## Phase log` (what was built, what was verified, deviations) and commit with message `phaseN: <summary>`. Never push or tag unless asked.

### 0.2 Do not guess framework or glaze APIs

Both `webapp` and `glaze` are young libraries with their own docs. Before using any symbol:

- webapp: `go doc github.com/the-maldridge/webapp`, `.../auth`, `.../db`, `.../tmpl`, `.../webapptest`, and the `example_test.go` files (they compile, so their call shapes are correct). `examples/tasks` in the webapp repo is a complete application; use it as the reference for how things fit together. Its `AGENTS.md` has a task index; its `DESIGN.md` is huge, so jump to the section the index names and do not read it end to end.
- glaze: `go doc github.com/crgimenes/glaze` and `go doc github.com/crgimenes/glaze.Options`, plus the module source.

If an API described here does not exist or works differently, record the difference in `NOTES.md` and use the closest working alternative. Doc comments and examples beat this file.

### 0.3 CGo boundary (important)

- The **controller** needs CGo: webapp's tests and database use SQLite. Controller builds and tests use `CGO_ENABLED=1`.
- The **player** must build with `CGO_ENABLED=0` (glaze is purego-based; this lets you cross-compile to arm64 from anywhere).
- One Go module holds both. The player must never import the controller, webapp, gorm, or sqlite. The `make player-nocgo` target enforces this:

```
CGO_ENABLED=0 go build -o /dev/null ./cmd/player
CGO_ENABLED=0 go build -o /dev/null ./cmd/fakeplayer
! go list -deps ./cmd/player ./cmd/fakeplayer | grep -E 'the-maldridge/webapp|gorm\.io|sqlite'
```

Shared code lives in `internal/proto` and imports only the standard library.

### 0.4 Style

- Standard library plus: `webapp` (and what it pulls in), `github.com/coder/websocket`, `github.com/crgimenes/glaze`. Anything else needs a written reason in `NOTES.md`.
- No npm, no JS build step, no frontend framework. The admin UI is server-rendered pongo2 templates through webapp's theme and view machinery. The only hand-written JS is the player's shell page and, if needed, a few lines of fetch-and-swap for live status.
- Keep logic that has no HTTP in it (state resolution, hub, ingest) free of framework imports, so it can be unit-tested directly.
- Default module path: `signage` (rename later with a single `go mod edit -module`).

## 1. Goals

1. Play a slideshow of images and videos with smooth crossfades, in sync across displays.
2. **Takeover:** switch one display, a group, or all displays to a web page, smoothly.
3. **Blank:** switch displays to a static graphic (or black).
4. Resume the previous behavior on command. Survive network loss and restarts with no visible errors.

## 2. Architecture

```
 Admin browser ──HTTPS──> Controller (webapp: chi + pongo2 + gorm/SQLite)
                           - admin pages (server rendered, framework auth)
                           - hub: display WebSockets, state push, prepare/commit
                           - media ingest worker (ffmpeg)
                                 │ WebSocket (JSON)
                                 ▼
                          Player (Go, CGo-free, glaze)
                           - controller connection, clock sync, asset cache
                           - loopback HTTP server (shell page, media, upstream events)
                                 │ Eval / fetch
                                 ▼
                          Shell page in WebView (layers: slideshow / takeover / blank)
```

### Key decisions (do not change without writing why in `NOTES.md`)

1. **Level-triggered state.** The controller stores desired state per scope and pushes the full effective state. Players apply it idempotently. A reconnecting player just receives the current state.
2. **The player process owns the controller connection**, not the web page, so it can navigate the WebView to an external site without losing control.
3. **`NoBridge: true` always** in glaze, because the window may show untrusted external pages. Go-to-page is `Eval` (via `Dispatch`). Page-to-Go is `fetch()` to a loopback HTTP server the player owns.
4. **Shell page and media come from the player's loopback HTTP server** (not glaze's `app://` scheme), so `http.ServeContent` gives Range support for video.
5. **Never reload to switch modes.** The shell has three stacked layers; modes are opacity changes. The exception is "full navigation" takeover (6.5).
6. **Time-based slideshow sync.** Playlist position is computed from a server-synchronized clock. No per-slide messages.
7. **Prepare/commit for synchronized switches.**
8. **Pushed state's `Version` is the controller's global change counter at push time**, not a per-scope value. This keeps versions monotonic per display even when an override is cleared and a lower-versioned wider scope takes over.
9. **Playlist `EpochMS` is stored with the scope state** when the operator triggers the playlist. Reconnecting players get the same epoch, so they join in sync.

## 3. Repository layout (guidance; follow webapp's conventions where they differ and note it)

```
signage/
  go.mod  Makefile  AGENTS.md  NOTES.md  DESIGN.md  README.md
  cmd/
    controller/main.go
    player/main.go
    fakeplayer/main.go           # headless WS client for tests (CGo-free)
  internal/
    proto/                       # messages, State types, Position(); stdlib only
    controller/
      config.go
      models/                    # gorm models (registered as webapp components)
      service/                   # state resolution, playlists, displays; no HTTP
      hub/                       # display connections, push, prepare/commit; no framework imports
      media/                     # ingest worker (ffprobe/ffmpeg); no framework imports
      modules/                   # webapp modules: displays, media, playlists, control, ws
      templates/                 # pongo2 templates (embedded)
    player/
      conn.go clock.go cache.go local.go window.go
      shell/                     # embedded: index.html shell.js shell.css
```

## 4. Protocol (package `internal/proto`)

JSON over WebSocket, envelope `{"type": "...", ...}`, snake_case fields.

```go
type Asset struct {
    ID    string // sha256 hex of the stored file
    Kind  string // "image" | "video"
    Ext   string // "jpg","png","webp","mp4"
    Bytes int64
    DurMS int64  // videos: from ffprobe; images: 0
}

type Item struct {
    AssetID string
    DurMS   int64  // on-screen time, >= 1000
    Fit     string // "cover" | "contain"
}

type Playlist struct {
    EpochMS int64   // server time (ms) at which item[0] starts cycle 0
    Items   []Item
    Assets  []Asset // manifest of every referenced asset
}

type Page struct {
    URL      string // http or https only
    Navigate bool   // true = full WebView navigation instead of iframe
}

type State struct {
    Version    int64
    Mode       string    // "playlist" | "page" | "blank"
    Playlist   *Playlist
    Page       *Page
    BlankAsset *Asset    // static image for blank; nil = black
    FadeMS     int       // transition duration, default 600
}
```

| Direction | type | Fields | Meaning |
|---|---|---|---|
| player -> ctrl | `hello` | `display_id`, `applied_version`, `player_version` | first message after connect |
| ctrl -> player | `state` | `State` | full effective state; always safe to re-apply |
| ctrl -> player | `prepare` | `id`, `State` | load but do not show; reply `ready` |
| player -> ctrl | `ready` | `id` | prepared state is loaded and decodable |
| ctrl -> player | `commit` | `id`, `at_ms` (server time) | switch to the prepared state at `at_ms` |
| ctrl -> player | `ping` | `t` | clock sync |
| player -> ctrl | `pong` | `t`, `server_ms` | reply to `ping`, see 6.2 |
| player -> ctrl | `status` | `mode`, `version`, `item_id`, `cache_pending`, `errors[]`, `uptime_s` | every 5 s |

Re-applying a state that is deep-equal to the current one (ignoring `Version`) must be a no-op in the shell: no restart, no refade.

### Playlist position function (implement identically in Go and in `shell.js`)

```
Position(p Playlist, nowMS int64) -> (idx int, offsetMS int64)
  total = sum(item.DurMS)
  t = nowMS - p.EpochMS ; if t < 0 { t = 0 }
  t = t mod total
  walk items subtracting DurMS until t < DurMS -> (idx, t)
```

Test vectors (item durations 5000, 10000, 5000; epoch 1000):

| now | idx | offset |
|---|---|---|
| 1000 | 0 | 0 |
| 5999 | 0 | 4999 |
| 6000 | 1 | 0 |
| 15999 | 1 | 9999 |
| 21000 | 0 | 0 |
| 500 (before epoch) | 0 | 0 |

## 5. Controller design

### 5.1 Framework mapping

Build the controller as a webapp application. Map features onto webapp concepts:

| Feature | webapp concept |
|---|---|
| Server, config, routing | the `App` and its `Config` (env-prefix config keys); `chi` underneath |
| Features: displays, media, playlists, control | **modules** (`ModuleInfo`; AGENTS.md says DESIGN §9) |
| Tables | gorm models **registered before the database opens** (`WithComponent` / `RegisterComponent`) |
| Pages | `App.View` with pongo2 templates and the theme (use `theme/builtin`) |
| Admin-only routes | `Router.Guard` with the framework's auth (authware); never hand-stamp users |
| Login, sessions | webapp `auth` service; `AUTHWARE_SESSION_KEY` is required in production |
| Display credentials | preferred: framework **bearer tokens** (revocable, database-backed); see Phase 3 |
| Tests | `webapptest` and `testas`; `CGO_ENABLED=1` |

webapp invariants that matter here (from its AGENTS.md; verify in its docs):

- Guards decide from verified `AuthInfo` (session, then bearer, then basic). `testas.As` cannot satisfy a guard by design; test guarded routes with real credentials.
- CSRF is skipped only for requests carrying a verified `Authorization` header. Forms use the framework's CSRF handling. Never disable it.
- Identities are trimmed and lower-cased. Display IDs and usernames must be stored that way.
- `App.InstallAuth` runs after `New` and before routes are registered.

### 5.2 Data model (gorm components)

- `Display`: `ID` (string, slug), `Name`, `Group`, `Enabled`, `LastSeen`
- `Asset`: `ID` (sha256), `Kind`, `Ext`, `Bytes`, `DurMS`, `Name`, `Status` (`processing|ready|failed`), `Error`
- `Playlist`: `ID`, `Name`; `PlaylistItem`: `PlaylistID`, `Position`, `AssetID`, `DurMS`, `Fit`
- `Scope`: `Key` (`all`, `group:<name>`, `display:<id>`), `Mode`, `PlaylistID`, `EpochMS`, `PageURL`, `PageNavigate`, `BlankAssetID`, `FadeMS`, `UpdatedAt`
- `Meta`: single row holding `StateVersion` (the global change counter, incremented in the same transaction as any Scope change)

Asset files live under `DATA_DIR/assets/<sha256>.<ext>`.

### 5.3 State resolution

`Effective(displayID)`: use `display:<id>` if set, else `group:<display.group>` if set, else `all` if set, else a built-in blank state. Build the `proto.State` from the winning scope (expanding the playlist into items and an asset manifest) and set `Version` to the current global counter. This logic lives in `internal/controller/service` and is unit-tested without HTTP.

### 5.4 Hub (`internal/controller/hub`, no framework imports)

```go
type Hub struct{ ... }
func New(resolve func(displayID string) (proto.State, error), opts ...Option) *Hub
func (h *Hub) Serve(ctx context.Context, displayID string, conn *websocket.Conn) error // blocks until closed
func (h *Hub) Online() []DisplayStatus   // id, last_seen, last status message
func (h *Hub) PushAll(displayIDs []string)             // plain `state` to each
func (h *Hub) Switch(ctx context.Context, displayIDs []string, lead time.Duration) SwitchResult
```

- One live connection per display; a new connection replaces the old one.
- On connect: wait for `hello`, then send `state` for that display. Send `ping` every 10 s.
- `Switch` does prepare/commit: send `prepare{id, state}` to each target; wait up to 5 s for each `ready`; send `commit{id, at_ms = serverNow + lead}` to those that answered; send a plain `state` to those that did not. Returns who committed, who fell back, and who was offline.
- Offline displays are not an error: they get the effective state when they next connect.

### 5.5 Media ingest (`internal/controller/media`, no framework imports)

Upload saves a temp file and creates an `Asset` row with `Status=processing`; a background worker finishes it. On startup, re-queue any `processing` rows.

- Images (jpeg/png/webp): store as-is, reject over 25 MB.
- Videos: transcode with
  `ffmpeg -i in -c:v libx264 -profile:v high -pix_fmt yuv420p -vf "scale=-2:'min(1080,ih)'" -c:a aac -b:a 128k -movflags +faststart out.mp4`
  then `ffprobe` for the duration.
- Asset ID is the sha256 of the stored file; deduplicate by it.
- If ffmpeg is missing, video uploads fail with a clear message and images still work.
- Binary paths come from config (`FFMPEG`, `FFPROBE`, default from PATH).

### 5.6 Routes

| Path | Who | Purpose |
|---|---|---|
| `GET /` | admin | dashboard: displays with status |
| `/displays...` | admin | list/create/edit/delete displays; creating one shows its token once |
| `/media...` | admin | upload form, list with status, delete |
| `/playlists...` | admin | list, edit name, add/remove items, move up/down (form posts), set item duration and fit |
| `/control` | admin | choose target (all / group / display) and action: **Play playlist**, **Takeover URL** (with "page blocks embedding, use full navigation" checkbox), **Blank** (optional image), **Clear override** |
| `GET /ws/display` | display bearer token | WebSocket endpoint, display ID derived from the token's identity |
| `GET /media/{id}.{ext}` | display bearer token or admin | asset download for players; supports Range |

Control actions are plain form posts that update the `Scope`, then call `hub.Switch` (for takeover/blank and playlist changes) and redirect back with a result message ("applied to N, M fell back, K offline"). Validate takeover URLs: `http` or `https` only.

The dashboard's status refresh may be a meta refresh or a small fetch that swaps an HTML fragment. Do not build a SPA.

### 5.7 Controller config (webapp config keys, env)

`DATA_DIR` (default `./data`), `FFMPEG`, `FFPROBE`, plus webapp's own address, database, and session keys. Record the final key names in `README.md`.

## 6. Player design

### 6.1 Config (flags, env fallback)

`-controller` (ws/wss URL), `-id`, `-token`, `-cache` (default `~/.cache/signage-player`), `-debug`, `-state-file` (debug: apply a state JSON with no controller).

### 6.2 Connection and clock sync

- Connect with exponential backoff (1 s to 15 s, with jitter); never give up. Send `hello` on connect.
- Apply every `state` whose `version >= current`. Persist the last applied state to `<cache>/state.json` and apply it at startup before connecting.
- Clock sync: on each `ping` the player records `t0` (send time of its previous pong or a fresh local sample as designed), computes `rtt` and `offset = server_ms - (t0 + rtt/2)` using five samples every 30 s and keeping the lowest-RTT sample. Push `offsetMS` to the shell with `__player.setClock(offsetMS)`. If this protocol detail needs adjusting (for example, the player initiating pings), change both sides together and note it in `NOTES.md`.
- Send `status` every 5 s.

### 6.3 Cache

Download missing assets to `<cache>/assets/<id>.<ext>` via a `.part` file, verify sha256, rename; two at a time with retries. A state is "ready" when its assets are cached; until then keep showing current content. Blank and page states apply immediately. GC unreferenced assets only when the cache exceeds 2 GB, oldest first. Remove stale `.part` files at startup.

### 6.4 Loopback server

Bind `127.0.0.1:0`. Use a random per-run token; all routes live under `/t/<token>/`:

- `GET shell/` serves the embedded shell page and assets
- `GET media/<id>.<ext>` serves from the cache via `http.ServeContent`
- `POST hello` means the shell loaded; the player replies by Eval-ing `setClock` and `apply`
- `POST event` carries shell events `{type: "ready"|"slide"|"error", ...}`; `ready` answers a `prepare`, `error` goes into `status.errors`

### 6.5 Window and takeover

- Create the window with `glaze.NewWithOptions` using `NoBridge: true`, `HideUntilLoaded: true`, `OnNavigation`, `OnClose` (verify field names with `go doc`). Window calls run on the UI goroutine; use `Dispatch` from elsewhere.
- Only Eval after the shell has POSTed `hello`; keep the latest state queued until then. Pass state to the page as a JSON string literal and `JSON.parse` it there.
- **Full-navigation takeover** (`Page.Navigate == true`): at commit time, Eval a black cover fade-in, wait `FadeMS`, then `w.Navigate(url)`. When the effective state changes to anything else, navigate back to the shell URL; the shell's `hello` triggers a re-apply. If `OnNavigation` reports a failure for the page, navigate back to the shell and put the error in `status`.

### 6.6 Fullscreen / kiosk

The glaze README documents no fullscreen API. v1: document in `README.md` that on Linux the player runs under a kiosk compositor such as `cage -- ./player ...`. `w.SetSize` is only a fallback. A native `-fullscreen` flag (via `w.Window()` plus a small purego call) is an optional stretch goal after Phase 10.

### 6.7 Shell page

Plain JS, no libraries. Full viewport, black background, `cursor: none`, no scrolling.

Layers (absolutely positioned; `opacity` transitions use the state's `FadeMS`):

1. `#slides`: two slots A and B, each holding an `<img>` or a muted `<video playsinline>`; `object-fit` from `Item.Fit`.
2. `#takeover`: one borderless full-size `<iframe>`.
3. `#blank`: a div with an optional `<img>`.

API on `window.__player` (all idempotent):

- `setClock(offsetMS)`: `now() = Date.now() + offsetMS`.
- `apply(state)`: ignore if `state.version` is lower than the current one; no-op if deep-equal ignoring version. Otherwise switch to `playlist`, `page` (set iframe `src`, show after its load event), or `blank`.
- `prepare(id, state)`: do the work of `apply` into hidden layers (preload assets, load the iframe at opacity 0), then POST `event {type:"ready", id}`.
- `commit(id, atMS)`: wait until `atMS - now()`, then flip layers to the prepared state.

Slideshow scheduler:

- One `setTimeout` loop. Each tick computes `(idx, offset) = Position(playlist, now())`. When `idx` changes, the preloaded slot fades in and the other fades out.
- Preload item `idx+1` into the idle slot: images wait for `img.decode()`; videos use `preload="auto"` and wait for `canplay`.
- Joining mid-item: set `video.currentTime = offset/1000` when within the video's length, then `play()`. Videos are always muted; loop a video if the item duration exceeds it.
- A single-item playlist keeps showing without refading.
- Media errors: POST `event {type:"error"}` and skip ahead without disturbing the schedule.

## 7. Phases

Each phase is sized for one focused session. Start each by re-reading its **Read first** list.

### Phase 0: Orientation and scaffold

**Goal:** a booting webapp application, a project `AGENTS.md`, and written answers to the framework questions that later phases depend on.

**Read first:** webapp `README.md`, `AGENTS.md` (the task index), `go doc` for the root, `auth`, `db`, `tmpl`, `webapptest` packages, and `examples/tasks`.

**Deliverables:**
1. `go.mod`, `Makefile` (`all`, `fmt`, `vet`, `build`, `test`, `player-nocgo`, `run-controller`), `.gitignore`.
2. `cmd/controller/main.go` that boots a webapp app with SQLite under `DATA_DIR`, serves a themed `GET /` page ("Signage controller") using `theme/builtin`, and shuts down cleanly.
3. A test in `internal/controller` that boots the app through `webapptest` and asserts `GET /` returns 200 and contains the page title.
4. `AGENTS.md` for this project, modeled on webapp's: commands, module graph, task index to the phases below, invariants (CGo boundary, `NoBridge`, state versioning), and don'ts.
5. `NOTES.md` with a `## Framework findings` section answering each question below with the `go doc` command or file you used:
   1. How are the app and config constructed (env prefix, listen address, DB path)? Which session key setting does development need?
   2. How are models registered and migrated?
   3. How are modules declared and registered, and where do their routes go?
   4. How does a handler render a pongo2 view in the theme, parse form params, and report a result message back to the user?
   5. How is a route guarded, and how do you express "admin only"? How is the first admin account created (look for the install-auth flow)?
   6. Can a non-human identity with a revocable bearer token be created (authware `apitoken`)? If yes, how, and how does a handler read the authenticated identity? If no, the fallback is a `DisplayToken` model with hashed tokens and a custom check.
   7. How is a raw `http.Handler` (WebSocket upgrade, file serving) mounted behind a guard?
   8. How are static assets served and templates embedded?
   9. How do `webapptest` and `testas` work, and what can they not do?

**Acceptance:**
- `make all` green; `make player-nocgo` target exists (it may build placeholder `cmd/player` and `cmd/fakeplayer` mains that just print a version).
- `go run ./cmd/controller` serves `/` and the page renders in a browser.
- Every question above is answered in `NOTES.md`. Questions 5 to 7 name the exact mechanism chosen for admin auth, display auth, and WS mounting.

**Commit:** `phase0: scaffold on webapp, project AGENTS.md, framework findings`

### Phase 1: Protocol package

**Goal:** a shared, stdlib-only protocol with the playlist math nailed down.

**Deliverables:** `internal/proto` with the types in section 4, a `Message` envelope with encode/decode helpers that reject unknown types, and `Position`.

**Acceptance:**
- Tests cover every vector in section 4, empty and zero-duration playlists (must not divide by zero; return `0,0`), and JSON round-trips of every message type.
- `make player-nocgo` passes, including its dependency check.

**Commit:** `phase1: proto types, envelope, Position`

### Phase 2: Controller models and state service

**Goal:** persistence and state resolution, with no HTTP.

**Read first:** Phase 0 findings 1 and 2; webapp `db` docs.

**Deliverables:**
1. The gorm models in 5.2, registered as components, plus the `Meta` counter helper (increment inside a transaction with any Scope write).
2. `internal/controller/service` with: `SetScope`, `ClearScope`, `Effective(displayID)` (5.3), and CRUD helpers for displays, playlists, items, assets.
3. Table-driven tests using a temp SQLite DB.

**Acceptance:**
- Tests prove: display override beats group beats all beats built-in blank; clearing falls back one level; every pushed `Version` is the current global counter and never decreases across a clear; a stored `EpochMS` is returned unchanged on repeated `Effective` calls; a playlist with a missing or failed asset is rejected at `SetScope`.
- `Effective` output for a playlist scope contains an asset manifest with every referenced asset exactly once.

**Commit:** `phase2: models and state service`

### Phase 3: Admin auth, displays, tokens

**Goal:** an operator can log in, create displays, and obtain a display token that authenticates API calls.

**Read first:** Phase 0 findings 5 and 6; webapp `auth` docs; DESIGN §7 in webapp via its AGENTS.md index.

**Deliverables:**
1. First-admin bootstrap using the framework's flow (or an env-based seed if that is the documented way); login/logout pages from the framework.
2. `displays` module: list, create (shows the token once, never again), edit group/name, enable/disable, delete (revokes the token).
3. A guarded test endpoint `GET /api/whoami` returning the display ID for a display bearer token (kept as a diagnostic; used by tests and by the player later).
4. Templates for these pages in the theme.

**Acceptance:**
- Using `webapptest` with real credentials: anonymous gets 401/redirect on admin pages; admin can create a display; the returned token authenticates `GET /api/whoami` as that display; the same token is rejected on admin pages; after delete or disable the token is rejected.
- CSRF is enforced on the create/edit forms (test posts without a token and expects 403).

**Commit:** `phase3: admin auth, displays, display tokens`

### Phase 4: Hub, WebSocket endpoint, fake player

**Goal:** displays can connect, receive state, and take part in prepare/commit.

**Deliverables:**
1. `internal/controller/hub` per 5.4, with unit tests using in-memory or `httptest` WebSocket pairs.
2. `ws` module: `GET /ws/display` guarded by the display token; derive the display ID from the authenticated identity; call `hub.Serve`.
3. `cmd/fakeplayer`: flags `-controller -id -token`; connects, sends `hello`, logs every message as JSON lines, answers `prepare` with `ready` (optionally after `-ready-delay`), answers `ping` with `pong`; has `-silent` mode that never answers `prepare`.
4. `Hub.Online()` feeds a "Status" column on the dashboard (online dot, mode, version, last seen).

**Acceptance (integration test, controller in-process, three fake players, no GUI):**
- A new connection gets exactly one `state` after `hello`.
- Setting a group scope pushes `state` only to that group; a display-scope override wins; clearing it restores the group state.
- `Switch` to two answering players and one `-silent` player: both answering players receive `commit` with identical `at_ms`; the silent one gets a plain `state`; the whole call returns in under 6 s.
- A second connection for the same display replaces the first.
- An invalid or revoked token cannot upgrade.

**Commit:** `phase4: hub, ws endpoint, fakeplayer`

### Phase 5: Media and playlists

**Goal:** operators can upload media and build playlists in the UI.

**Read first:** Phase 0 findings 4, 7, 8; section 5.5.

**Deliverables:**
1. `media` module and ingest worker: upload form (size limit enforced), status list with `processing/ready/failed`, delete (refuse if referenced by a playlist or active scope).
2. `GET /media/{id}.{ext}` with Range support, accepting a display token or an admin session.
3. `playlists` module: create, rename, add item from ready assets, remove, move up/down, edit duration and fit. Default duration: 8 s for images, the asset duration for videos.
4. Templates, including thumbnails for images.

**Acceptance:**
- With ffmpeg available (skip the test with a clear message if not): uploading a small JPEG and a short MP4 produces ready assets with `Kind` and `DurMS` set; a repeat upload of the same file is deduplicated.
- Without ffmpeg: image upload works; video upload ends `failed` with an explanatory error.
- A test fetches `/media/...` with a `Range` header and gets 206 with the right bytes.
- Playlist add, reorder, and remove persist and render in the expected order.

**Commit:** `phase5: media ingest and playlists`

### Phase 6: Control page, end to end with fake players

**Goal:** the operator can run all four actions from the UI, and fake players see the right messages.

**Deliverables:**
1. `control` module and `/control` template per 5.6: target selector (all, each group, each display), actions Play playlist, Takeover URL, Blank, Clear override.
2. Each action updates the scope via the service, calls `hub.Switch`, then redirects with the result summary.
3. Validation: takeover URL must be `http(s)`; playlist must be non-empty with all assets ready; errors re-render the form with a message.

**Acceptance (integration test with two fake players in one group and one in another):**
- Posting the "Takeover URL" form to the first group yields `prepare` then `commit` on both of its players with equal `at_ms`, and nothing on the other group's player.
- "Blank" and "Play playlist" produce the expected `State` (mode, asset manifest, a playlist `EpochMS` that remains identical when the fake player reconnects).
- "Clear override" restores the wider scope's state.
- Invalid URLs (`javascript:`, `file:`) are rejected.

**Commit:** `phase6: control page and actions`

### Phase 7: Player shell and window, standalone

**Goal:** a player that shows a state from a file, with no controller.

**Read first:** glaze `go doc` output; sections 6.4 to 6.7.

**Deliverables:**
1. `internal/player/shell/*` per 6.7, including `Position` in JS and a debug page `selftest.html` that runs the section 4 vectors and prints PASS/FAIL.
2. `internal/player/local.go`: loopback server per 6.4 (hello/event endpoints may just log for now).
3. `internal/player/window.go` and `cmd/player` with `-state-file`: open the glaze window on the shell URL, Eval `apply` after `hello`.
4. A sample `testdata/state-slideshow.json` (3 images and 1 mp4, 5 s each, 600 ms fade) and `testdata/state-page.json`, `testdata/state-blank.json`, plus a tiny script that generates the test images and video with ffmpeg if available.

**Acceptance:**
- `selftest.html` passes all vectors (check in the WebView or a headless browser; record how you checked).
- Run under a display (or `xvfb-run -a`): the slideshow crossfades without white or black flashes; the video plays muted and loops; the page and blank states switch correctly when a different state file is loaded (a `-watch-state-file` flag may poll for changes).
- `make player-nocgo` passes. Record glaze findings in `NOTES.md` (Options field names, `Eval` threading, video codec support on this machine).

**Commit:** `phase7: player shell and window (standalone)`

### Phase 8: Player connected to the controller

**Goal:** a real player driven by the real controller.

**Deliverables:** `conn.go` (6.2: connect, backoff, hello, state handling, persistence, status), `clock.go`, `cache.go` (6.3), and the wiring in `cmd/player`. The `-state-file` flag stays for debugging.

**Acceptance:**
- Start the controller, create a display, run the player with its token, upload media, build a playlist, play it on the display's group: the player downloads, verifies, and plays it.
- Two players on one machine (different `-id` and `-cache`) show slide transitions within about 100 ms of each other (log the offset-corrected transition times and compare them).
- Kill and restart the controller: the player keeps playing and reconnects without a visible change.
- Restart the player with the controller down: it resumes from `<cache>/state.json`.
- A corrupted partial download is detected (sha256 mismatch) and retried.

**Commit:** `phase8: player-controller integration`

### Phase 9: Takeover and blank end to end

**Goal:** the headline feature works on real players.

**Deliverables:** `prepare`/`commit` handling in the player and shell (including the offscreen iframe preload and delayed flip), the full-navigation path (6.5), blank with a static image, and `status` reporting for failures.

**Acceptance:**
- Takeover of an embeddable page on two players flips visually together; no loading state is ever visible.
- Takeover of a page that sends `X-Frame-Options: DENY` using the "full navigation" checkbox works; **Clear override** returns to the slideshow at the correct synchronized slide.
- A takeover URL that fails to load returns the player to the slideshow within about 10 s and shows the error on the dashboard.
- Blank shows the static image (or black); starting a playlist again fades back.

**Commit:** `phase9: takeover and blank end to end`

### Phase 10: Hardening, docs, packaging

**Goal:** something you can deploy.

**Deliverables:**
1. Dashboard marks displays offline after 20 s without a `status`; shows cache progress and last error.
2. Reconnect jitter, `.part` cleanup, and cache GC verified by tests where practical.
3. `README.md`: controller config keys, required packages on controller hosts (ffmpeg) and display hosts (WebKitGTK; GStreamer plugins for H.264/AAC), kiosk setup with `cage`, a systemd unit example for each of controller and player.
4. `Makefile` targets `build-player-all` (CGo-free, linux/amd64 and linux/arm64) and `build-controller`.
5. A one-hour soak run (10-item playlist, one player) with observations on memory and any visual glitches recorded in `NOTES.md`.

**Acceptance:** `make all` and `make build-player-all` succeed; the README steps work on a clean machine in the order written (note any gaps you hit); soak notes are present.

**Commit:** `phase10: hardening, docs, packaging`

## 8. Known risks (verify, do not assume)

- **webapp and glaze API drift.** Trust `go doc`, example tests, and the source over this file; record every difference in `NOTES.md`.
- **Display tokens.** Whether webapp/authware supports non-human bearer identities cleanly decides Phase 3's design. Use the framework's mechanism if it does; the fallback is documented in Phase 0 question 6.
- **Video on Linux** depends on GStreamer plugins on the display host. Muted autoplay should work; unmuted may not.
- **Iframe embedding** cannot be detected reliably. The operator chooses "full navigation" per takeover.
- **Fullscreen** has no documented glaze API; use a kiosk compositor.
- **Cross-compiling the controller** needs a C toolchain because of SQLite. Only the player is CGo-free.

## 9. Out of scope for v1

Time-of-day scheduling, multi-zone layouts, per-user permissions beyond admin, audio, HDMI-CEC/DPMS power control, remote player updates, TLS termination (assume a reverse proxy provides `https`/`wss`).
