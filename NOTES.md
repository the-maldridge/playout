# Notes

Working notes for the build described in `DESIGN.md`: framework findings,
deviations from the design, and a log per phase.

## Deviations from DESIGN.md

- **Theme** is `github.com/the-maldridge/webapp-bulma` (`WithTheme("bulma")`),
  not `theme/builtin`. The owner asked for the Bulma theme on all admin
  screens.
- **Environment prefix** is `PLAYOUT`, so the design's `DATA_DIR`, `FFMPEG`,
  `FFPROBE` are `PLAYOUT_DATA_DIR`, `PLAYOUT_FFMPEG`, `PLAYOUT_FFPROBE`.
- **Framework versions.** `go.mod` requires the published releases (webapp
  v0.0.3, webapp-bulma v0.0.4, authware v0.1.7 since "Framework releases"
  in the log; v0.0.2 and v0.0.3 before), but development runs through a
  gitignored `go.work` over the sibling checkouts in `~/Documents`, because the
  framework is developed in tandem (see AGENTS.md "Workspace"). Media upload
  should use the unreleased `webapp/blob` package (on webapp `master` after
  v0.0.2, commit `1a9466f`) rather than hand-rolled file handling. Phase 5
  re-reads `go doc github.com/the-maldridge/webapp/blob` and DESIGN §16 of the
  webapp repo first. Findings 1–9 below were taken from v0.0.2 and still hold
  at webapp `1a9466f`: the commits since v0.0.2 add `blob` and a configurable
  CSRF cookie name, and `make all` passes both with and without the workspace.
- **Branching.** `master` is the golden branch. Phase 0 was committed directly
  to `master`, before this convention was written down. Later phases use
  feature branches.
- **Clock sync direction is reversed** (allowed by DESIGN §6.2). The
  **player** sends `ping{t: player_ms}` and the **controller** answers
  `pong{t, server_ms}`. The player computes `rtt = now - t` and
  `offset = server_ms - (t + rtt/2)`. With the design's direction (controller
  pings, player answers with `server_ms`) the player cannot measure a round
  trip. The hub's "ping every 10 s" becomes a WebSocket ping control frame,
  for keepalive only.
- **Envelope shape for state-bearing messages.** `state` and `prepare` carry
  the State nested under a `state` key
  (`{"type":"prepare","id":"s1","state":{...}}`) rather than flattened into the
  envelope, so a State field can never collide with an envelope field such as
  `id` or `type`.
- **Asset rows have a numeric primary key**, plus a unique, nullable
  `sha256` column, instead of `ID = sha256`. A video's stored file is the
  transcoder's output, so its hash is unknown when the upload creates the
  `processing` row. Players still see the sha256 as `proto.Asset.ID`.
  `PlaylistItem.AssetID` and `Scope.BlankAssetID` reference the numeric key.
  `FinishAsset` deduplicates: when the hash already exists, the new row is
  deleted and the original returned.
- **More writes bump the state version than Scope writes alone.** Decision
  #8's intent is "a display's state changes ⇒ the version rises". Playlist
  item add, update, move, and remove, a display's group change, and display
  create and delete also bump, in the same transaction. Renames do not.
- **Display groups are a table**, `display_groups` (model `Group`: ID plus a
  unique, editable name; uniqueness ignores case). **Membership is
  many-to-many** through `display_group_members` (display ID, group ID).
  The admin ticks a display's groups as checkboxes, and groups have their
  own pages under `/groups`. **Group scope keys are `group:<id>`**, not the
  design's `group:<name>`, so renaming a group keeps its stored state. Only
  the canonical decimal form is accepted (no sign, no leading zeros).
  Deleting a group that still has displays is refused (`ErrInUse`). Deleting
  an empty group also removes its scope. Phase 3 originally shipped
  free-text slugs; the versioned migration `2026-11-27-01-group-table`
  (`models.Migrations`) drops the old `display_group` column and any
  name-keyed group scopes from databases created before the change.
  Migration `2026-11-27-02-group-membership` copies the interim
  single-group `displays.group_id` column into memberships and drops it.
  (Display groups are unrelated to auth groups, which are permission
  grants.)
- **Overlapping groups: most recent action wins.** The design's precedence
  (display > group > all) assumed one group per display. Each `Scope` row
  now carries `SetVersion`, the global state version assigned by the
  `SetScope` that wrote it. Among the scopes of a display's groups, the
  highest `SetVersion` wins. The version counter is used instead of
  `UpdatedAt` because it is strictly increasing within the transaction
  and can't tie or move backwards with the clock. The outer order is
  unchanged: a display scope beats every group, and any group scope beats
  `all`. Clearing the winning group's scope falls back to the next most
  recent group, not to `all`. Joining or leaving a group bumps the
  version; re-saving the same set does not. Rows from before `SetVersion`
  existed default to 0; ties break deterministically by scope key.
- **Column names avoid SQL keywords**: `PlaylistItem.Position` is
  `sort_order`, `Scope.Key` is `scope_key`, and the group table is
  `display_groups`
  (webapp db docs: Postgres reserves words SQLite accepts).
- **Edits that would make an active scope unplayable are refused**
  (`ErrInUse`): deleting a playing playlist, removing the last item of one,
  and deleting an asset used by a playlist or as a blank image. As a second
  line of defence, `Effective` shows black (and logs a warning) if a stored
  scope still cannot be built.
- **The service depends on gorm only**, not on webapp. Its tests open SQLite
  through `webapp/db` so the pragmas match production.
- **Display credentials** use the framework's own tokens (finding 6), not a
  `DisplayToken` model. Each display is identity `display-<id>` with group
  `DISPLAYS:PLAY` and one never-expiring token named `player`.
  - Disabling revokes the group (the token then gets 403).
  - Deleting revokes the tokens and the group (401).
  - There is an extra **Replace token** action, since a token is shown only
    once and may be lost.
  - No `Account` row is created; tokens and groups key off the identity.
- **`displays.DisplayID(r)` requires `Via == ViaToken` and the `display-`
  prefix**, because `CORE:ADMIN` satisfies every guard, `DISPLAYS:PLAY`
  included. Without this, an administrator's session would pass the display
  guard.
- **A `state` module** (required) builds the single `*service.Service`.
  Feature modules depend on it and fetch it with `state.From(scope)`.
  Modules are supplied through `webapp.WithModule` in `WebOptions`, not the
  global registry. Each module embeds its own templates under its own
  namespace (`@displays/...`), rather than one shared
  `internal/controller/templates` directory, which keeps only app-level pages.
- **`GET /` for an anonymous visitor redirects to `/login`.** Other admin
  pages answer 401 with the theme's page and its sign-in button (the
  framework's denial renderer). For signed-in users, `/` requires
  `CORE:ADMIN`.
- **`GET /` is public in Phase 0** so the acceptance test can render it without
  credentials. Phase 3 puts it behind the admin guard.
- **Hub API (Phase 4).**
  - `Resolver` takes a context: `func(ctx, displayID) (proto.State, error)`.
  - `Serve` also takes the peer address, for status:
    `Serve(ctx, displayID, remote, conn)`.
  - `PushAll(ids)` is `Push(ids...) []string`, which returns the displays
    that were connected.
  - Added `Disconnect(id, code, reason)` and `Close()`.
- **Pushes are level-triggered requests, not messages.** `Push` queues "send
  this display its current state"; the connection's writer resolves the
  state when it actually sends. Pushes coalesce, and a display can never
  receive an older state after a newer one. `prepare` and `commit` carry
  explicit content and are queued in order. A display whose queue exceeds
  64 items is disconnected (`CloseTooSlow`) rather than holding memory.
- **Close codes** are in `internal/proto`:
  - 4000 `CloseReplaced`: a newer connection for the same display took over.
  - 4001 `CloseRevoked`: the display was disabled or deleted, or its token
    was replaced.
  - 4002 `CloseBadHello`: no hello, or one naming another display.
  - 4003 `CloseTooSlow`.

  Shutdown uses the standard 1001.
- **Hello must name the authenticated display.** The display ID still comes
  from the token; a hello naming a different display is closed with 4002
  rather than trusted or silently ignored.
- **Revocation closes the live socket.** The token is checked only at
  upgrade, so disabling a display, deleting it, or replacing its token also
  calls `ws.Live.Revoke`, which closes the socket with 4001. Saving an
  enabled display pushes it its state, because its groups may have changed.
- **Module wiring.**
  - The `ws` module owns the hub and serves `/ws/display`; its value is
    `*ws.Live`.
  - The `displays` module depends on `ws` by name and asserts a `live`
    interface it declares itself, rather than importing the package. `ws`
    imports `displays` for `PermPlay` and `DisplayID`, so a direct import
    would be a cycle.
  - The dashboard (`GET /`) reads `*ws.Live` through `a.Module`.
- **The fake player is a package** (`internal/fakeplayer`), so the
  integration tests run three of them in-process. `cmd/fakeplayer` wraps
  it.
  - Flags: `-controller -id -token -ready-delay -silent -status-interval
    -reconnect`.
  - The token may come from `PLAYOUT_DISPLAY_TOKEN` instead of the flag,
    which keeps it out of the process list.
  - `-reconnect` is off by default. Two fake players sharing an ID would
    otherwise replace each other forever.
- **Last-seen persistence is throttled.** The hub calls `TouchDisplay` on
  connect, on disconnect, and at most once a minute while connected. The
  dashboard shows the hub's in-memory time for online displays.
- **Timestamps go through webapp's `datetime` filter**, not pongo2's
  `date`. `date` rejects `*time.Time` ("filter input argument must be of
  type 'time.Time'"), which every optional timestamp is. Phase 3's display
  list passed `LastSeen` straight to it; that only went unnoticed because
  nothing set `LastSeen` before Phase 4. Until the framework grew
  `datetime` (nil and zero render empty), pages were handed strings
  formatted in Go.
- **Media storage layout (Phase 5).** One `webapp/blob` file store at
  `DATA_DIR/media`. DESIGN has `DATA_DIR/assets/<sha256>.<ext>`.
  - Finished assets are `assets/<sha256>.<ext>`.
  - Uploads waiting for the worker are `uploads/<random>`. They are deleted
    once processed, whether the asset ends ready or failed.
  - Transcode scratch is `DATA_DIR/tmp/ingest`.
  - The URL is still `/media/<sha256>.<ext>`, as DESIGN says.
- **Deduplication also matches the uploaded bytes.** A transcoded MP4's hash
  is not stable across ffmpeg versions, so a repeat video upload could not
  be caught by the output hash alone.
  - `Asset.SourceSHA256` records the hash of the uploaded file; for an image
    stored as uploaded it equals `SHA256` (a resized image's differs; see
    "Images resized at ingest").
  - The worker checks it before transcoding, so a repeat video upload costs
    no transcode. The duplicate's processing row is deleted and the existing
    asset kept.
- **Transcode arguments** add two things to DESIGN's:
  - `-map 0:v:0 -map 0:a:0?`, so a file with several streams yields one
    video and, if present, one audio track;
  - an even height (`min(1080, trunc(ih/2)*2)`), which yuv420p requires; an
    odd-sized source otherwise fails.
  - Without ffmpeg, an upload that is not a JPEG, PNG, or WebP ends failed
    with a message naming the detected type and `PLAYOUT_FFMPEG`.
- **Per-route body limits.** Every POST, PUT, and PATCH has webapp's
  1 MiB default except `POST /media/upload`, which `WebOptions` raises
  with `webapp.WithRouteBodyLimit` to the upload limit
  (`PLAYOUT_MAX_UPLOAD_BYTES`, default 1 GiB, plus 1 MiB of framing).
  The limit has to hold before routing, because the CSRF check reads form
  bodies before authentication (finding 11). Until the framework had the
  option, Playout raised the global limit and wrapped `a.Handler` to
  lower it again.
- **Uploads are not spooled.** webapp's CSRF check reads the token from
  the front of a multipart form and replays it, and the upload handler
  streams files into the media store. Until it did, the check's
  `ParseMultipartForm` spooled every upload to `os.TempDir` (often tmpfs),
  and `cmd/controller` set `TMPDIR` to `DATA_DIR/tmp/spool` to avoid it.
  Upload forms must render `{{ csrfInput }}` before the file input.
- **Playlist durations are entered in seconds** (decimals allowed) and
  stored in milliseconds. An empty duration when adding means the default:
  8 s for an image and the video's length for a video.
- **A playlist edit pushes** to every scope playing it
  (`Service.PlaylistScopes`, then `ws.Live.PushScope`). Renaming does not,
  because the name is not part of the state.
- ~~**`GOWORK=off` no longer builds.**~~ Phase 5 imported `webapp/blob`
  before it was released. Fixed by webapp v0.0.3 (see "Framework releases"
  in the log).
- **State has layers: fallback, content, intervention (Phase 6).** This
  replaces DESIGN's single state per scope (§5.2, §5.3), at the owner's
  direction.
  - **Fallback:** one org-wide graphic (`Meta.FallbackAssetID`), or black.
    It shows when nothing is set and when content fails.
  - **Content:** what a target normally shows, a playlist or a web page
    (a dashboard, say). It cannot be blank; with no content, a display
    shows the fallback.
  - **Intervention:** shown over all content until cleared. It can be
    anything the system shows: a playlist, a web page, or blank. A blank
    shows the fallback graphic by default, or black, or a chosen image.
  - **Resolution:** any intervention that applies to a display beats any
    content, however narrow the content. An intervention on "all" covers a
    display's own dashboard. Within a layer the old rules hold: display,
    then the most recently set group, then all.
  - **Storage:** `scopes` is keyed by `(scope_key, layer)`. `SetScope`,
    `ClearScope`, and `GetScope` take the layer. Clearing one layer leaves
    the other.
  - **Migration** `2026-11-28-01-scope-layers` rebuilds the table, because
    AutoMigrate cannot change a primary key. Old rows are sorted by what they
    were for:
    - playlists become content;
    - pages (then offered only as "Takeover") and blanks become
      interventions;
    - an imageless blank gets `blank_black`, since an imageless blank now
      means the fallback graphic.
- **`proto.State` gains `Layer`, `Content`, and `Fallback`.**
  - `Layer` is `content`, `intervention`, or `fallback`, so a player knows
    what to do when the state fails.
  - `Content` is set on an intervention: the content it covers, or nil when
    the display has none. With it, a player can drop back on its own,
    without the controller. A playlist there keeps its stored epoch, so it
    comes back on the synchronised slide.
  - `Fallback` is on every state, so the graphic is always cached.
  - `State.Assets()` includes all three, each once.
  - `Validate` checks the layer rules: content is not blank, the fallback
    layer is blank, only an intervention covers content, covered content
    is flat, and the fallback is an image.
- **Failure rules for the player (owner's decision; Phases 8–9).** These
  supersede DESIGN Phase 9's "returns the player to the slideshow".
  - Content that fails shows the fallback graphic and retries.
  - An intervention that fails shows `State.Content` (or the fallback, if
    there is none) and retries.
  - **Deferred:** while a display shows its content because an
    intervention failed, it may show a bar along the bottom saying the
    content is stale. Not built; to be designed later.
  - **How (Phase 9).** Each state has a chain of levels: an
    intervention, then its `Content` (with the intervention's `Version`
    and `Fallback`), then the fallback (a blank, layer `fallback`, with
    the fallback graphic if it is cached within `BlankWait`, else black).
    The player (`internal/player/apply.go`) shows the first level that
    passes its check and keeps the screen as it is until then. A
    playlist's check is its download; a page's is `CheckPage`; a blank
    always passes.
  - A level below the top is reported in `status.failed` (the reasons,
    joined) and shown on the displays page. The whole chain is retried
    after 30 s, doubling to 5 min; a new state or a success resets that.
  - A failure the shell sees in what is on screen (`failed` event: a
    page that never loads, a full navigation that fails) moves down one
    level. One about a version or layer no longer shown is ignored.
  - Prepare resolves the chain too, so a takeover whose page is down is
    prepared, and committed on time, as its content: nothing visibly
    changes.
- **Pages are checked by the Go player before they are shown**
  (`CheckPage`), because the shell cannot tell: a frame's load event
  fires for error pages and for refused frames alike. It GETs the page
  with the WebView's kind of user agent, no cookies, within
  `PageTimeout` (8 s), following redirects. It fails on a network error,
  a final status of 400 or more, and, for a framed page, any
  `X-Frame-Options` or a CSP `frame-ancestors` without `*`, `http:`, or
  `127.0.0.1`. Limits: a page that answers the probe but not the
  WebView, or depends on cookies, passes; the shell then fails it if it
  has not loaded within 8 s (`pageTimeoutMS`; local media keep 15 s). A
  page that loads but shows its own error passes.
- **Status reports the shown layer and the failure**: `proto.Status`
  gains `layer` and `failed`. `Version` stays the controller's state the
  player follows; `mode`/`layer` are what is on screen. The hub keeps the
  last error (the last of `errors`, else `failed`) and its time in
  `DisplayStatus`, and the displays page shows online/offline, what is
  shown, why it is not what was sent, and the last error.
- **Offline means not reporting (Phase 10).** A display is online on the
  Displays page if it is connected and has sent a `status` within 20 s
  (`hub.StatusStale`, `DisplayStatus.Reporting`; a new connection gets 20
  s of grace). One that is connected but silent is shown as offline with
  "the player may be stuck": its socket can still answer keepalives.
  `DisplayStatus` gains `StatusAt`.
- **Build targets (Phase 10).** `build-player-all` builds
  `bin/player-linux-{amd64,arm64}` (`PLAYER_PLATFORMS`); the binaries
  have no CGo but are dynamically linked, since glaze `dlopen`s WebKitGTK.
  `build-controller` builds for the host only: cross-compiling it needs a
  C toolchain for the target (SQLite).
- **Deployment (Phase 10, README).** The controller runs behind a TLS
  proxy (`PLAYOUT_PRODUCTION=true`, `AUTHWARE_SESSION_KEY`, Secure
  cookies); the player under `cage` started by a systemd unit on tty1
  (the cage project's recipe), as an unprivileged user, with its token in
  an environment file rather than a flag.
- **Broken stored states degrade on the controller as well.** An
  intervention that cannot be built (a row edited by hand) leaves the
  content showing, and broken content shows the fallback. Both are logged.
- **The control page is one form (Phase 6).**
  - It has a target select, a required Layer radio (content or
    intervention), and one submit button per action (`name="action"`),
    with each action's fields beside it.
  - Blank is marked "intervention only"; as content it is refused with a
    reason.
  - The web-page column comes first. It picks a saved page (below); until
    saved pages it was a URL field, placed first so that Enter in it
    submitted the page action.
  - The fade is not on the form; scopes use the default 600 ms.
  - A "Currently set" table lists every set layer, widest target first,
    each with its own Clear button.
  - A separate form at the bottom sets the fallback graphic. Changing it is
    a plain push to every display, not a switch.
- **Pages are saved, like playlists** (after Phase 10; DESIGN has a URL
  typed in per takeover).
  - A page is a name, a URL, and the full-navigation flag
    (`models.Page`), managed under **Pages**. Control picks one from a
    list. Scopes refer to it (`scopes.page_id`), so editing a page bumps
    the version and pushes to the scopes showing it, as a playlist edit
    does. A page that is showing cannot be deleted.
  - The players are unchanged: they get the same `proto.Page` as before.
  - A one-off URL now takes two steps (save it, then show it). That is
    the trade for pages being reusable and editable in one place.
  - Upgrade: the `saved-pages` migration turns each distinct URL and flag
    in the scopes into a page named for its host ("x.example",
    "x.example 2"), points the scopes at it, and drops the old columns
    with `ALTER TABLE … DROP COLUMN`. gorm's SQLite `DropColumn` rebuilds
    the table and loses its indexes. The earlier `scope-layers`
    migration now re-adds the two columns to its new table, so a database
    from before layers upgrades through both.
  - Pages as playlist items are future work (see "Future work").
- **Only displays whose state changes are switched.** The control module
  resolves each target display's state before and after the write and
  compares them with `proto.SameContent`.
  - A display covered by an intervention or a narrower scope is left alone
    and reported as "unchanged".
  - Changing content under an intervention does change the state (its
    `Content`), so those displays get a prepare/commit even though what
    they show stays the same.
- **Switch lead time is 1 s** (`control.DefaultLead`, a module option).
  DESIGN leaves it open. The players have already answered `ready`, so the
  lead only has to cover delivering the commit.
- **The result summary is a flash message** (`App.Flash`), success or,
  when a display fell back, warning; the theme shows it above the page. The
  redirect's query keeps only the target and layer selected. Until webapp
  had flashes, the summary's counts travelled in the query string and the
  page rebuilt it from known actions and labels only.
- **Shutdown order comes from `webapp.Stopper`.** `ws.Live` and
  `media.Library` implement `Stop`, which `App.Close` (and so `App.Run`)
  calls after the server stops and before the database closes, so the
  display sockets' last-seen writes and the ingest worker finish first.
  Without it, stopping a controller with players connected logged `sql:
  database is closed` (found in the Phase 6 smoke test). Until the
  framework had the hook, Playout carried its own copy of `Run`
  (finding 12).
- **A control post waits for the switch**, up to the hub's 5 s ready
  timeout, before redirecting. That is well inside webapp's default 45 s
  write timeout. A deployment that lowers `PLAYOUT_WRITE_TIMEOUT` below
  about 6 s would cut the response off; the scope change and the switch
  still happen.

- **The shell builds scenes, not three fixed layers** (§6.7 has `#slides`,
  `#takeover`, and `#blank`).
  - Each state becomes a full-viewport scene: a playlist (two slots), a
    page (a sandboxed iframe), or a blank (black, or an image contained).
    The scene loads hidden and fades in over the current one, which is
    removed once covered.
  - Every layer is opaque black under its media, and the incoming layer
    fades in *over* the outgoing one, which stays fully opaque. A
    cross-dissolve (one in, one out) dips through the background halfway,
    which is the black flash §7 Phase 7 rules out.
  - Slides within a playlist work the same way: the next slot fades in on
    top, and the covered slot is hidden and preloaded with the item after.
  - The scene key is what the state puts on screen. Re-applying a state
    whose key matches, whatever its version, fade, `Content`, or
    `Fallback`, is a no-op, so nothing refades.
- **The shell has no version check** (§6.7 has `apply` ignore lower
  versions). Ordering is the Go player's job, and Phase 8's `conn.go` does
  it per §6.2. The shell shows the last state it is given, which is what a
  hand-edited `-state-file` needs: going back to a state file with a lower
  version must work.
- **Videos are ready at `loadeddata`** (the first frame can be drawn), not
  `canplay`. Joining mid-item sets `currentTime` to the offset modulo the
  video's length, since a video shorter than its item loops anyway.
- **A media error keeps the current item up** and the schedule running;
  the failed item is skipped when its turn comes, and an `error` event is
  posted. The very first item failing leaves black until the next item.
  A failed item inside a playlist stays this way in Phase 9: the failure
  rules below act on whole states (a download that fails, a page that
  cannot be shown), not on one item that will not decode.
- **Shell events add `shown`** (a scene is on screen: mode and version) and
  `selftest`, besides `ready`, `slide`, and `error`. Events carry `at_ms`
  in server time, for the Phase 8 sync measurement.
- **Pages are framed in a sandbox**: `allow-scripts allow-same-origin
  allow-forms`, so a page cannot navigate the shell away or open windows.
  The shell sends no referrer (`Referrer-Policy`, `<meta>`, and the iframe
  attribute), so the per-run token never leaves the machine. Its CSP
  allows frames from `http:` and `https:` only. A site that forbids
  framing (`X-Frame-Options`, `frame-ancestors`) shows its error page;
  that is what full navigation is for.
- **Full navigation (Phase 9, §6.5)** is driven by `Player`, not the
  shell.
  - The shell first fades in a black cover state; 100 ms after the fade,
    the window navigates to the page. A newer state cancels a navigation
    still waiting (a generation counter).
  - While away, a prepare is answered `ready` by the player itself (there
    is nothing to load), and a commit navigates back to the shell at its
    `at_ms`. The shell's hello applies the state. A hello from the shell
    being left is ignored.
  - A navigation that fails (glaze `NavigationFailed`) or has not finished
    within `NavTimeout` (15 s) returns to the shell and is reported as a
    `failed` event, which takes the display down a level.
  - Coming back reloads the shell (the one reload AGENTS allows), so the
    GTK background shows for about one frame (100 ms) before the content
    cuts in without a fade.
- **Player flags.**
  - The cache defaults to `os.UserCacheDir()/playout-player`
    (`~/.cache/playout-player`).
  - Added: `-watch-state-file` (polls every 250 ms; a change applies
    once two reads agree, so a half-written file is not shown, and an
    invalid file is logged once and skipped); `-selftest` and
    `-headless` (below); `-width`/`-height` (1280x720, for running
    without a kiosk compositor); `-version`.
  - `-state-file` refuses unknown fields and validates the state, so a
    typo in a hand-written file is reported.
- **The loopback server hardens §6.4.**
  - It accepts only its own `Host` (DNS rebinding) and only
    `application/json` posts, which a web page cannot send cross-origin
    without a preflight the server never answers. Bodies are capped at
    64 KiB.
  - Media names must be `<sha256>.<jpg|png|webp|mp4>`, served with fixed
    content types rather than the system MIME table.
- **Startup shows the GTK window background** for about 200–300 ms before
  the shell's first paint: near-white (246,245,244) under the default
  Adwaita theme. glaze has no option for the window's colour (finding 13).
  - Forcing `GTK_THEME=Adwaita:dark` makes it dark grey, but WebKitGTK
    then reports `prefers-color-scheme: dark` to framed pages (example.com
    rendered dark), and `color-scheme: light` on the iframe does not
    override it. Rejected: pages must look as they do in a browser.
  - It is one blink at start, not at a transition. Under `cage` at boot
    it follows a black screen. A glaze background-colour option would
    fix it.
- ~~**`go.mod` is edited by hand**~~: `go mod tidy` failed while
  `webapp/blob` was unreleased. Since webapp v0.0.3 `GOWORK=off go mod
  tidy` works again.

- **`Position` wraps times before the epoch** back through the cycle
  (§4 clamps them to the epoch, and its vector "500, before epoch" was
  `(0, 0)`; it is now `(2, 4500)`).
  - Clamping froze a playlist on its first item for as long as the clock
    was behind the epoch. A board with no real-time clock that boots
    offline can sit at 1970, or at its last shutdown, and never reach the
    controller to correct it.
  - Wrapping keeps it advancing on schedule. Displays whose clocks are
    wrong by different amounts are out of step with each other until a
    clock sync, but each one still plays. The owner chose this over saving
    the last server time and offset.
  - `proto.Position` and `position.js` change together; the shared
    vectors add 1 ms before the epoch, more than a cycle before, and a
    1970 clock against a real epoch.
- **Saved files survive a power cut.**
  - A downloaded asset and `state.json` are each fsynced, renamed into
    place, and then their directory is fsynced. Without the last step the
    rename can be lost, and the player would resume the previous state, or
    lack a file the saved state names.
  - A directory that cannot be synced (Windows) is skipped: the rename
    has already happened.
- **Versions are checked per connection** (§6.2: apply every state whose
  version is at least the current one).
  - On one connection a state or prepare older than the newest seen is
    ignored, and a commit is dropped if a newer state arrived after its
    prepare. That is the case the check is for: the hub can push between a
    prepare and its commit.
  - The first state on a new connection is taken whatever its version, so a
    controller whose counter restarted (a new database) is still followed,
    not ignored until it catches up.
- **When a state is shown** (§6.3: a state is ready when its assets are
  cached; blank and page states apply at once).
  - A playlist waits for its own assets, keeping the current content up. A
    newer state supersedes one still waiting; the downloads carry on
    either way.
  - A page shows at once. A blank waits at most 5 s for its image, then
    shows without it, since a blank is meant to apply at once.
  - The covered `Content` and the `Fallback` image are downloaded in the
    background, never waited for.
  - A state that cannot be shown follows the failure rules (Phase 9,
    below): from Phase 9 a failed download no longer keeps the old
    state up.
- **Prepare is answered only if the assets are cached within 4 s**, under
  the hub's 5 s ready timeout. Otherwise the player stays silent, and the
  hub sends a plain state. A prepare while the shell has not loaded also
  goes unanswered.
- **Clock rounds** are five pings 200 ms apart, every 30 s and once at
  connect. The round keeps the lowest-RTT sample. A round with no reply
  keeps the old offset.
- **Reconnect backoff** goes from 1 s to 15 s, ±20% jitter, and starts
  again from 1 s after a connection that lasted 10 s. A refused token (401
  or 403), a revoked display (close 4001), or a duplicate ID (close 4000)
  is logged as such and retried every 15 s: never give up, as §6.2 says.
- **Cache.**
  - Downloads are verified by size and sha256, not just sha256. A body
    longer than the asset fails without being read to the end.
  - Three retries per download, waiting 1, 2, then 4 s. No resume of a
    partial file: a failed `.part` is deleted.
  - GC (over 2 GB, `-cache-limit-mb`) removes least recently *used* first:
    the files of each applied state are touched. The assets of the state on
    screen and downloads in progress are never removed.
- **Player configuration.**
  - `-controller`, `-id`, and the token fall back to `$PLAYOUT_CONTROLLER`,
    `$PLAYOUT_DISPLAY_ID`, and `$PLAYOUT_DISPLAY_TOKEN`.
  - `-token` works but is visible to other users in the process list, so
    the environment is preferred.
  - The display ID is trimmed and lower-cased, like the controller's.
- **The saved state** is `<cache>/state.json` (and the assets are in
  `<cache>/assets/`). It is written atomically, and read back with the same
  strict decoding as `-state-file`.
- **`proto.SocketURL` and `proto.HTTPBase`** turn a controller URL (http,
  https, ws, or wss, with an optional path prefix) into the socket URL and
  the asset base. The fakeplayer and the `ws` module use `proto.SocketPath`.

## Future work

Ideas agreed with the owner but not scheduled.

- **Web pages as playlist items.** Today a page is a whole state (content
  or intervention) and a playlist holds only uploaded media. Saved pages
  made pages first-class in the admin, without this. Letting a playlist
  mix pages with media needs the following:
  - **Data and wire:** a playlist item is a media file or a saved page;
    `proto.PlaylistItem` gains a URL; "ready" ignores page items.
    `Position` is unchanged, but a page item needs an explicit duration.
  - **Shell:** a page slide preloads into a hidden sandboxed iframe a few
    seconds before its slot. If it has not loaded by the cut, the slot
    shows the fallback graphic, and the timeline never shifts, so the
    screens stay in sync. It reloads on each lap rather than staying alive,
    because of the WebKit memory seen in the Phase 10 soak.
  - **Failure:** a page item fails on its own, reported in `status`, without
    failing the playlist. The Phase 9 chain works on whole states, so it
    needs a per-item path.
  - **Offline:** with no network a page slot shows the fallback graphic, so
    the "plays from the cache" guarantee holds for the media items only.
  - **Limit:** only pages that allow framing. Full navigation leaves the
    shell, which would stop the timeline.
- **The stale-content bar** (Phase 9, "Deferred"): a notice while a
  display shows its content because its intervention failed.

## Framework findings

Sources: `go doc -all` for each package (resolved against the versions in
`go.mod`), the v0.0.2 module source under `$GOMODCACHE`, and
`git show v0.0.2:examples/tasks/{main,module,helpers_test}.go` in the webapp
checkout.

### 1. App and config construction

`webapp.New(opts...)` (`go doc github.com/the-maldridge/webapp.New`). Options
beat env, env beats defaults. `WithEnvPrefix("PLAYOUT")` makes the framework
read `PLAYOUT_ADDR` (default `:8080`), `PLAYOUT_DEBUG`, `PLAYOUT_PRODUCTION`,
`PLAYOUT_COOKIE_SECURE`, `PLAYOUT_MODULES`, `PLAYOUT_THEME`, and the database
keys `PLAYOUT_DB_DRIVER`, `PLAYOUT_DB` (SQLite path), `PLAYOUT_DB_DSN`
(`go doc .../webapp/db`). Values parse strictly (`PLAYOUT_DEBUG=ture` is a
startup error).

The DB path is set with `webapp.WithDBOptions(db.WithPath(...))`. The
controller uses `$PLAYOUT_DATA_DIR/playout.db` unless one of the `PLAYOUT_DB*`
variables is set, which is the same pattern as `examples/tasks/main.go`
`dbConfigured`.

Session key: `AUTHWARE_SESSION_KEY` (`go doc .../webapp/auth.EnvSessionKey`;
the name is not prefixed). Development needs nothing, because a missing key
becomes a per-process random key (so sessions die on restart). Production
(`PLAYOUT_PRODUCTION=true`) refuses to start without it (`InstallAuth` in
`installauth.go`). Plain-HTTP development also needs `PLAYOUT_DEBUG=true` or
`PLAYOUT_COOKIE_SECURE=false`, because cookies are `Secure` otherwise. The
Makefile's `run-controller` sets `PLAYOUT_DEBUG=true`.

### 2. Models: registration and migration

Models are registered before the database opens with `webapp.WithComponent(models...)`
(plain structs, or a value implementing `Component{ Models() []any }`).
`App.RegisterComponent` does it after construction and migrates immediately.
A module whose value implements `Component` contributes its models during
`New`. Migration is AutoMigrate on every boot, then versioned
`db.Migration{Version, Up}` in lexical order inside transactions
(`go doc .../webapp/db`). `Migrator.Migrate(ctx, *db.DB)` runs after sync for
seeding or indexes. Register referenced models before their referrers
(Postgres FK ordering). Queries use `db.G[T](d)`, and the whole filter must be
on the generic chain. Multi-row writes use `db.Transaction(ctx, d, fn)`, which
is what the Meta counter increment will use.

### 3. Modules

A `webapp.ModuleInfo{Name, Permissions, Dependencies, Required, Factory}`
(`go doc ...webapp.ModuleInfo`), supplied with `webapp.Register` in `init`
(global) or `webapp.WithModule(...)` (per app). The controller will use
`WithModule` from `controller.WebOptions`, so tests and production get the
same set without process-global state. The value `Factory(*webapp.Scope)`
returns implements any of `RouteContributor` (`Routes(r webapp.Router)`, where
routes go), `Templater`, `Staticer`, `Navigator`, `Component`, `Migrator`.
`Scope` gives `App()`, `DB()`, `Log()`, and dependency values. Modules load in
dependency order, then alphabetically.

A module declares the permissions it owns. Two modules may not declare the
same grant (`examples/tasks/module.go` comments, `Register` doc).

### 4. Rendering, forms, result messages

`a.View(w, r, "@playout/page.p2", webapp.Context{...})` renders with status 200.
Templates `{% extends "@core/base.p2" %}` and fill `title`, `head`, `content`.
Ambient context: `user`, `isAuthenticated`, `can("MOD:GRANT")`, `csrfInput`
(write `{{ csrfInput }}` in every form), `siteTitle`, `navElements`.
Error-returning handlers (`r.GetErr`, `a.WrapErr`, `a.Guarded(p, a.WrapErr(h))`)
send failures to `a.Fail`. `webapp.ErrNotFound` gives 404 and `*webapp.BadInput`
gives 400. Form params come from `webapp.FormString/FormInt/FormIntDefault/FormBool/FormUint`
(errors are not optional) and path params from `webapp.ParamUint` or `URLParam`.

Validation failure: return `&webapp.Rejected{Template, Values, Reasons}`. It
re-renders the form with status 422 and the reasons. Success: `a.SeeOther(w, r, url)`
gives a 303. ~~There is no flash-message facility.~~ Now there is:
`a.Flash(w, auth.FlashSuccess, msg)` before the redirect, shown once by the
next render (sealed cookie; the Bulma theme renders a `notification`).

### 5. Guards, admin-only, first admin

`r.Guard(perm, h)`, `a.Guarded(perm, h)`, or `r.Use(a.Guard(perm))` /
`a.RequireLogin()` for a subtree (`go doc ...webapp.Router.Guard`). A user
holds `MOD:GRANT` by having a group of exactly that name, or `MOD:ADMIN`, or
`CORE:ADMIN` (`auth/perm.go` `holds`). Anonymous requests get 401 and the wrong
grant gets 403.

**Admin mechanism chosen:** a single operator role, the framework superuser
`CORE:ADMIN` (`auth.CoreAdmin()`). Admin routes are guarded with
`auth.CoreAdmin()`. This needs no module to "own" a shared `PLAYOUT:ADMIN`
grant, which several modules would otherwise have to share (see 3).
Per-user permissions are out of scope (DESIGN §9). *Superseded by
"Permissions split" in the log: each module now declares its own
`PLAYOUT:<grant>`, and `PLAYOUT:ADMIN` is never declared; the framework's
module-admin rule makes it hold them all.*

There is no install-auth or signup flow in the framework, by design
(`Service.CreateAccount` doc). The first admin is created at boot from
`PLAYOUT_BOOTSTRAP_IDENTITY` / `PLAYOUT_BOOTSTRAP_PASSWORD`, the same pattern
as `examples/tasks/main.go` `bootstrap`. It is idempotent, never resets a
changed password, and grants `CORE:ADMIN`. Login and logout are
`svc.LoginHandler(auth.LoginOptions{OnFailure: re-render @core/login.p2})`
and `svc.LogoutHandler("/login")`, both POST, plus a `GET /login` page that
renders `@core/login.p2`. Implemented in `internal/controller/app.go`.

### 6. Display identities and bearer tokens

**Yes, natively, with no apitoken backend needed.** The framework's database
token mechanism is in the token chain by default.
`svc.NewToken(ctx, identity, name, 0)` returns the plaintext once
(`NewTokenResult.Token`) and stores only a SHA-256 digest.
`svc.RevokeToken(ctx, id)` disables it, and `svc.ListTokens(ctx, identity)`
lists them. A token request is verified against `Authorization: Bearer ...`
and appears to handlers as a normal user: `auth.UserFrom(r)`,
`auth.MustIdentity(r)`, `svc.Info(r).Via == auth.ViaToken`.

Things learned from the source (`auth/service.go` `dbMechanism.AuthToken`)
that decide Phase 3:

- A token's groups are read **from the group table on every request**, not
  frozen in the token. Revoking a group therefore takes effect immediately for
  tokens, unlike for sessions.
- **The account's `Disabled` flag is not consulted for tokens.** Disabling a
  display must therefore revoke its tokens or its group, not just call
  `SetDisabled`.
- A token identity needs no `Account` row (tokens key off `Identity`). Groups
  are rows keyed by identity, so `svc.Grant` works without an account.

**Mechanism chosen:** each display is the identity `display-<slug>` (already
lower case, so normalization is a no-op), holding group `DISPLAYS:PLAY`,
declared by the `displays` module, with one never-expiring DB token named
`player`. The WS and media routes guard on `DISPLAYS:PLAY`. The handler
derives the display ID from `auth.MustIdentity(r)` by stripping the prefix and
refuses identities without it, so an admin session cannot open a display
socket. Disable revokes the group (token rejected at once). Delete revokes the
tokens and the group. The `DisplayToken` fallback model is not needed.

### 7. Raw handlers (WebSocket, file serving) behind a guard

`r.Handle(pattern, a.Guard(perm)(h))` or `r.With(a.Guard(perm)).Handle(...)`
for any `http.Handler`. `r.Mount(pattern, h)` attaches a sub-handler. The
framework's response wrapper (`stack.go` `trackingWriter`) forwards `Hijack`,
`Flush`, and `Unwrap`, so `websocket.Accept` can hijack through the
middleware stack.

**Verified in Phase 4:** the server's timeouts (45 s write and 30 s read by
default) do not affect a hijacked WebSocket. `net/http` clears the
connection's deadlines in `conn.hijackLocked` (`rwc.SetDeadline(time.Time{})`).
The `http.Hijacker` doc still says deadlines "may" remain, so this was
checked in the Go source. `TestPhase4Acceptance` serves the app through
`ServeListener` with 1 s read and write timeouts and pushes to a socket
after they have passed. An explicit clear through `http.ResponseController`
was tried and removed: the test passes without it. CSRF does not affect the
WS endpoint: it is a GET, and its `Authorization` header verifies.
`WithTimeouts` refuses a `ReadTimeout` shorter than `ReadHeaderTimeout`.

`srv.Shutdown` does not track hijacked connections, and modules have no
shutdown hook. On SIGTERM, `Run` returns and the process exit drops the
display sockets; players reconnect. `ws.Live.Close` closes them cleanly
(with 1001) and is used by tests.

**Mechanism chosen:** a `ws` module registering
`r.Handle("/ws/display", a.Guard(displays.PermPlay)(wsHandler))`.

### 8. Static assets and embedded templates

Templates are embedded with `//go:embed templates` and mounted with
`webapp.WithTemplates("playout", fsys)` (application) or a module's
`Templater` (`Templates() (ns, fs.FS)`). They are referenced as
`@playout/name.p2`. A module's static assets come from
`Staticer.Static() (ns, fs.FS)` and are served at `/static/<ns>/`, with
fingerprint ETag and `Cache-Control` set by the framework (DESIGN §8.5).
`a.ModuleAsset(ns, name)` gives a cache-busted URL. The theme's own assets are
under `/static/core/`. Templates must not use inline `<script>` if the theme's
CSP stance is kept (bulma AGENTS.md).

### 9. webapptest and testas

`webapptest.NewApp(t, opts...)` builds a real app with a temp SQLite database
(or `WEBAPPTEST_PG_DSN`), with logging discarded and cleanup on `t.Cleanup`.
`a.InstallAuth()` installs a real auth service. `a.Account(id, pw, groups...)`
creates accounts. `a.SignIn(id, groups...)` mints a real session cookie, which
satisfies guards. `a.Get/PostForm/PostFormValues/PostFormNoCSRF/Do/Follow`
drive requests in-process. The client keeps cookies, does not follow
redirects, and `PostForm` adds CSRF. After `SignIn`, a GET of any page is
needed to mint a CSRF token bound to the new identity
(`examples/tasks/helpers_test.go` `signInFor`).

`testas.As(req, id, groups...)` stamps an identity on a request for
handler-level tests. **It cannot satisfy a guard** (deliberately). Bearer
requests are tested with `a.Do(req)` and a real `NewToken` plaintext.
In-process `webapptest` cannot hijack connections, so WebSocket tests
(Phase 4) need a real listener: `a.Serve()` starts one on loopback (with
the configured timeouts, shut down by `t.Cleanup`) and `a.LiveClient()`
shares the in-process client's cookies. Before those existed, the tests
called `a.ServeListener(ln)` themselves.

**`a.SignIn(id, groups...)` puts the groups in the session only.** Nothing
is granted in the database, so a bearer token issued to that identity
holds no permissions. A test that needs a privileged token must
`a.Auth.Grant` first. (Phase 4 caught a test that looked like it
exercised `DisplayID` but was really refused by the guard.)

### 10. ~~Gap: `APIToken.LastUsedAt` is never written~~ (fixed in webapp)

`auth.APIToken.LastUsedAt` was documented as "updated at most once per
minute per token", but nothing wrote it (checked at webapp `1a9466f`), so
the display list's "used …" line never appeared. webapp's token mechanism
now writes it, at most once per minute. In the same change, a disabled
account's tokens stop authenticating (they used to keep working); an
identity with tokens and no account, like `display-*`, is unaffected.

### 11. ~~Gap: the request body limit is global~~ (fixed in webapp)

Fixed by `webapp.WithRouteBodyLimit(method, path, n)`, applied before
routing so the CSRF check honours it, and by the CSRF check reading a
multipart token without `ParseMultipartForm`. The original finding:


`WithMaxBodyBytes` sets one limit for every route, and there is no per-route
option. An application with one upload route has to choose between:
- a limit too small for uploads;
- an upload-sized limit on every form. The CSRF middleware parses the body
  of any POST that carries a CSRF cookie, before authentication, so this
  limit applies to anonymous clients.

Playout raises the global limit and wraps `a.Handler` to lower it again
(see Deviations). A per-route limit, or `blob.PutHandler` owning its own
limit, would remove the wrapper. Relatedly, the CSRF check's multipart
parse spools to `os.TempDir`, not to a directory the blob service chooses.

### 12. ~~Gap: no hook between server shutdown and database close~~ (fixed in webapp)

Fixed by `webapp.Stopper`: `Close` stops modules that implement it in
reverse load order, before closing the database. The original finding:


`App.Run` calls `Shutdown`, then `Close`. `Shutdown` does not wait for
hijacked connections, and it knows nothing of a module's background
goroutines. Anything those goroutines write after it returns fails against
a closed database.

Playout replaces `Run` (see Deviations). A module shutdown hook (an
`io.Closer` the app calls between the two), or `Run` taking the steps as
options, would remove the copy.

### 13. glaze v0.0.86 (the player window)

Sources: `go doc -all github.com/crgimenes/glaze` and `.../glaze/core`, and
the module source (`core/webview_linux.go`, `core/throttle_linux.go`).

- The API is in package `core`, re-exported by `glaze`:
  `glaze.NewWithOptions(glaze.Options)` returns a `WebView`.
- `Options` fields used: `Debug`, `NoBridge`, `HideUntilLoaded`, `Hidden`,
  `DisableThrottling`, `Ephemeral`, `OnNavigation`, `OnClose`,
  `OnScriptDialog`. Others: `Window`, `SchemeHandlers`,
  `OnNavigationStart`, `OnURLChange`, `OnContentShown`, `OnNewWindow`,
  `OnDownload`, `SandboxWebContent`, and more. `OnNavigation` gets a
  `NavigationEvent{Kind, URL, Err, TLS}`; kinds `NavigationFinished` and
  `NavigationFailed`.
- `Bind`/`Unbind` return `ErrBridgeDisabled` with `NoBridge`, as wanted.
- **Threading.**
  - `NewWithOptions` calls `runtime.LockOSThread` on the calling
    goroutine, and `Run` must run on that same goroutine. `cmd/player`
    locks `main` to the main thread in `init` and does both there.
  - `Eval` and `Navigate` call WebKitGTK directly, with no hop to the UI
    thread. `Eval` also returns silently while the view has no URI. So
    `player.Window` sends both through `Dispatch`, which is safe from any
    goroutine. A `Dispatch` before `Run` is queued and runs once the loop
    starts.
  - `Terminate` is safe from any goroutine.
- **`HideUntilLoaded`** holds the web view back until the load commits
  (with a spinner after a delay). Until then the GTK window background
  shows; there is no option for its colour (see Deviations, startup).
- **`Hidden` plus `DisableThrottling`** run the view off screen, unthrottled.
  `player -selftest -headless` uses them; Linux still needs a display
  session.
- **WebKitGTK passes the GTK theme's dark preference to framed pages**
  (`prefers-color-scheme`), and ignores `color-scheme` on the iframe.
- **Codecs.** Media plays through GStreamer. Here (Void packages
  libwebkit2gtk41 2.50.4, gstreamer1 and gst-libav 1.28.6) H.264 High `yuv420p` MP4 with faststart, the
  controller's transcode output, plays muted, loops, and joins mid-item.
  `avdec_h264` (gst-libav) and `openh264dec` are both installed. A player
  machine needs one of them; without them the video fails with an
  `error` event and the slideshow keeps its schedule.
- Noise on stderr, harmless: "Overriding existing handler for signal 10"
  (JSC), D-Bus machine-id warnings in a session without one, and "Failed
  to load cookie file" with `Ephemeral`.

### 14. ~~Gap: the framework Playout needs is not published~~ (fixed: webapp v0.0.3, webapp-bulma v0.0.4)

Found in Phase 10 by following the README from fresh clones. GitHub's
webapp `master` (`3b8ae1d`) has no `webapp/blob`; it is in the owner's
local checkout (`1a9466f`, two commits ahead), and webapp-bulma's checkout
is five commits ahead of GitHub. A clone of the four repositories
therefore fails to build the controller (`no required module provides
package github.com/the-maldridge/webapp/blob`). Fix in the framework
repositories (push, then tag, then bump `go.mod` here); the README says
so meanwhile.
- **The site icon needs webapp-bulma `0408a50`**, which links
  `favicon` when the application shares it. With an older theme the
  controller still serves `/favicon.ico`, but its pages carry no icon link.
  That is harmless, but one more reason the theme needs pushing.

## Phase log

### Phase 0: scaffold

Built:
- `cmd/controller`, which boots the webapp app with SQLite under
  `PLAYOUT_DATA_DIR`, the Bulma theme, auth installed, bootstrap admin, and
  login/logout.
- `GET /` renders `@playout/home.p2` (then titled "Signage controller"; now "Playout").
- Placeholder `cmd/player` and `cmd/fakeplayer`.
- `Makefile` (`all fmt vet build test player-nocgo run-controller clean`),
  `.gitignore`, `AGENTS.md`, this file, and a copy of `DESIGN.md`.

Verified:
- `make all` is green, including `player-nocgo` and its dependency check.
- `internal/controller` tests: `GET /` returns 200, contains the title, and
  links bulma.min.css; `GET /login` returns 200; config validation.
- Manual run of `bin/controller` with debug on and a bootstrap identity:
  - `/` renders with the Bulma theme.
  - POST `/login` with the CSRF field returns 303, after which `/` shows
    "Signed in as admin".
  - `playout.db` is created under the data dir.
  - SIGTERM logs `webapp: shutting down` and releases the port.
- Not opened in a GUI browser; rendering was checked over HTTP.

### Phase 1: protocol package

Built `internal/proto` (stdlib only):
- The §4 types with snake_case JSON tags. `playlist`, `page`, and
  `blank_asset` are omitted when nil.
- Mode, kind, and fit constants; `DefaultFadeMS` (600) and `MinItemDurMS`
  (1000).
- Message structs for all eight types with a `Message` interface. `Encode`
  writes a flat `{"type":...,<fields>}` envelope. `Decode` rejects a missing,
  null, or unknown type (`ErrUnknownType`), ignores unknown fields for forward
  compatibility, and returns value types for type switches.
- `Position`.
- Helpers for later phases: `State.Validate` (mode/part consistency, http(s)
  URLs with a host, image-only blank asset), `Playlist.Validate` (non-empty,
  item duration >= 1000, known fit, manifest complete with no duplicates),
  `ValidatePageURL`, `SameContent` (deep-equal ignoring Version, with fade 0
  equal to the default), `State.Assets()`, and `Asset.FileName()`.

Verified:
- Every §4 vector passes.
- Empty, nil, all-zero, and negative-duration playlists return (0, 0) without
  dividing by zero. Zero-duration items are skipped.
- Far-future and negative-epoch cases pass.
- JSON round trip passes for every message type. A test fails if a type is
  added without a case.
- Wire field names are asserted.
- Decode rejection cases pass: unknown, empty, missing, and null type,
  non-object input, wrong field type.
- Coverage is 96%.
- `make player-nocgo` now also fails if `internal/proto` imports anything
  outside the standard library. The query was checked against a package
  that does import non-stdlib code, and it reports those imports.

Deviations: clock-sync direction and nested `state` key (see Deviations
above).

### Phase 2: models and state service

Built:
- `internal/controller/models`: Display, Asset, Playlist, PlaylistItem,
  Scope, and Meta, with pinned table names. They are registered through
  `webapp.WithComponent(models.All()...)` in `WebOptions`, so the real app
  and webapptest both migrate them.
- `internal/controller/service` (gorm, no HTTP):
  - Scopes: `SetScope`, `ClearScope`, `GetScope`, `ListScopes`, `Targets`
    (displays to push to after a scope change), `Effective`, and
    `StateVersion`.
  - Displays: create, get, list, update, delete, and touch. Group CRUD was
    added in the Phase 3 amendment.
  - Assets: create, finish (with dedupe), fail, get, get by sha, list,
    list by status, and delete with an in-use check.
  - Playlists: create, rename, delete, list, get with items and assets, and
    add, update, remove, and move items.
  - `Meta.StateVersion` is incremented in the same transaction as each
    state-changing write.
  - Display IDs (and, until the Phase 3 amendment, group names) are
    normalized: trimmed, lower-cased, and
    matching `[a-z0-9][a-z0-9-]{0,62}`.

Verified (13 tests, 83% coverage, a temporary SQLite database through
`webapp/db`):
- Display beats group, group beats all, and all beats the built-in blank.
  (Amended in Phase 3: among several groups, the most recently set wins.)
  Each clear falls back exactly one level.
- The pushed `Version` always equals the global counter and never
  decreases. It rises when clearing hands control to an older, wider scope.
  Clearing an unset scope does not bump.
- A stored `EpochMS` is unchanged across repeated `Effective` calls as the
  clock advances, and re-triggering sets a new one.
- A playlist with a failed, processing, or missing asset, or with no items,
  is rejected at `SetScope` without bumping or storing anything. So are
  `javascript:` and `file:` URLs, a video or failed blank image, an unknown
  display, and a bad key.
- The manifest lists each referenced asset exactly once (6 items,
  3 assets). Default durations are 8 s for images and the clip length for
  videos.
- Mutation checks: reversing the precedence order fails `TestPrecedence`,
  and not bumping on clear fails `TestVersionIsGlobalAndMonotonic`.
- `make all` passes, and so does `GOWORK=off go test ./...`.

Deviations: numeric asset key; the wider set of version-bumping writes;
SQL-keyword-free column names (see Deviations above).

### Phase 3: admin auth, displays, tokens

Built:
- First admin: the `PLAYOUT_BOOTSTRAP_*` seed from Phase 0. Login and logout
  use the framework's handlers.
- `/` requires `CORE:ADMIN`.
- `state` module and `displays` module:
  - list, with token prefix and last use;
  - create, which shows the token once with `Cache-Control: no-store`;
  - edit name, group, and enabled;
  - replace token;
  - delete, which revokes credentials before removing the row.
- Guarded `GET /api/whoami`, answering `{"display_id": ...}`.
- Bulma templates with no inline script or style.

Verified (`internal/controller/*_test.go`, through webapptest with real
sessions and real bearer tokens on a cookie-less request path):
- Anonymous requests get 401 on admin pages, and anonymous `/` is a 303 to
  `/login`. A signed-in non-admin gets 403.
- The bootstrap account signs in through the real login form and reaches
  `/displays/`. Bootstrap is idempotent.
- The admin creates a display, and its token authenticates `whoami` as the
  normalized ID. The same token gets 403 on `/`, `/displays/`, and
  `/displays/new`. The admin's session gets 403 on `whoami`.
- Disable: 403. Re-enable: 200. Replace: the old token gets 401 and the new
  one 200. Delete: 401, and the edit page is 404. Recreating the ID issues a
  working token while pre-delete tokens stay dead.
- Neither the list nor the edit page shows the full token.
- All four display POST forms without CSRF get 403 with no effect.
- Validation failures re-render with 422 and the reason, and show no token.
- Mutation checks: dropping the `ViaToken` and prefix checks fails the
  admin-session-whoami assertion. Not revoking on disable fails the
  disabled-whoami assertion.
- Manual run of `bin/controller`:
  - anonymous `/` gives 303 to `/login`;
  - login works;
  - adding a display through the form shows the token;
  - `curl -H "Authorization: Bearer ..." /api/whoami` returns
    `{"display_id":"lobby-1"}`;
  - the token on `/displays/` gets 403;
  - the list shows only the token prefix;
  - the log has no errors.
- `make all` passes, and so does `GOWORK=off go test ./...`.

Amendment (owner's request): display groups became a typed table chosen
from a dropdown.
- Built:
  - the `Group` model, with `Display.GroupID` and scope keys `group:<id>`;
  - service group CRUD (case-insensitive unique names; delete refused
    while the group has displays) and a group-existence check in
    `SetScope`;
  - `/groups` list/create and edit/rename/delete pages (nav entry
    "Groups");
  - a dropdown on the display form, with group names on the display list;
  - the versioned migration described in Deviations.
- Verified:
  - service: renaming keeps the scope; case-insensitive duplicates are
    refused; delete is refused while in use; an empty delete removes the
    scope and bumps the version; an unknown group in `SetScope` gives
    `ErrNotFound`; non-canonical `group:` keys are rejected; regroup,
    ungroup, and regroup again each bump the version, while renames don't.
  - UI: the dropdown lists groups with "No group" preselected; the edit
    page preselects the display's group; the list names it; duplicates and
    in-use deletes re-render with 422; deleted or malformed IDs give
    404/400; all group forms require CSRF; anonymous gets 401.
  - Migration: a unit test builds the old schema and upgrades it.
  - Migration on a copy of the owner's live `./data` database (the
    original was not touched):
    - without the migration, adding a display failed with
      `NOT NULL constraint failed: displays.display_group`;
    - with it, the old column and index are gone, the existing display
      survives, the name-keyed scope is removed, and adding a group and a
      display works.
- `make all` passes, and so does `GOWORK=off go test ./...`.

Second amendment (owner's request): display ↔ group is many-to-many, and
for overlapping groups the most recent action wins.
- Built:
  - the `GroupMember` join table and `Scope.SetVersion`;
  - `winner()` resolution in `Effective`;
  - `Targets` for a group, found through memberships;
  - service methods `DisplayGroupIDs`, `Memberships`, and `GroupMembers`;
  - checkboxes on the display form and several group tags on the list;
  - migration 02.
- Verified:
  - service: a shared display follows whichever of its groups was set
    last, including when the wall clock goes backwards; a display override
    still wins; clearing the winning group falls back to the other group;
    `Targets` of each group includes the shared display; leaving a group
    bumps the version and re-saving the same set does not; duplicate IDs
    collapse; an unknown ID refuses the whole create; the tie-break is
    independent of order.
  - UI: two groups checked on create; unchecking one leaves only that
    group, as both the form and the group page show.
  - Migration: a unit test upgrades from `group_id`. On a copy of the
    owner's live `./data`, `test-1`'s Lobby membership carried over, a
    display joined two groups, and the log had no errors.
- `make all` passes, and so does `GOWORK=off go test ./...`.

### Phase 4: hub, ws endpoint, fakeplayer

Built:
- `internal/controller/hub` (no framework imports):
  - one connection per display, a newer one replacing the older;
  - waits for `hello`, then sends exactly one `state`;
  - coalescing level-triggered pushes;
  - `Switch` with prepare, ready (5 s), and commit at a shared `at_ms`,
    falling back to a plain state;
  - answers the player's clock-sync `ping` with `pong`, stamped when sent;
  - WebSocket keepalive pings every 10 s and a 10 s write timeout;
  - status tracking, throttled last-seen updates, `Disconnect`, and `Close`.
- `modules/ws`: `GET /ws/display`, guarded on `DISPLAYS:PLAY`, with the
  display ID taken from `displays.DisplayID`. `*ws.Live` adds `Push`,
  `PushScope`, `Revoke`, and `Online`.
- The `displays` module: an edit pushes; disable, delete, and token
  replacement revoke the live socket.
- Dashboard at `GET /` showing status, display, mode, version, last seen,
  and player version, refreshed every 10 s by a meta refresh (no script).
- `internal/fakeplayer` and `cmd/fakeplayer`, which log JSON lines.
- `proto` close codes 4000–4003.
- Dependency: `github.com/coder/websocket` v1.8.15, which DESIGN names.

Verified:
- Hub unit tests over real WebSocket pairs, run with `-race` and
  `-count=5`:
  - exactly one state on connect;
  - pushes reach only their targets;
  - switch: two committed with the same `at_ms`, a silent player falls
    back, an offline display is reported, and the committed state is
    applied;
  - replacement gives 4000, and the old connection's cleanup does not
    unregister the new one;
  - a hello mismatch gives 4002;
  - pong carries the server clock, status reaches `Online`, and last-seen
    is recorded on connect and disconnect;
  - `Disconnect` gives 4001, and `Close` gives 1001 and returns.
- `TestPhase4Acceptance` covers DESIGN's list, served on a real listener
  with 1 s server timeouts and three fake players:
  - one state each;
  - the socket survives past the timeouts;
  - a group scope pushes only to its group; an override wins, and
    clearing it restores the group's state;
  - `Switch` to two answering players and one silent one: identical
    `at_ms`, the silent one gets a state, and the call returns in 5.0 s
    (under 6);
  - replacement;
  - the dashboard shows 3 of 3 online, with the mode and player version;
  - a bogus token gets 401, and an administrator's token gets 403;
  - token replacement closes the socket with 4001 and the old token gets
    401;
  - disabling closes the socket with 4001 and the token gets 403;
  - `LastSeen` is persisted and the display list renders it.
- `TestDisplayEditPushes` (joining a group pushes the new state) and
  `TestWSNeedsDisplayToken` (an admin session gets 403).
- Mutation checks:
  - dropping the `DisplayID` check fails the admin-token and admin-session
    cases;
  - dropping the revoke on rotate fails the acceptance test.
- Real binaries: the controller plus `bin/fakeplayer` against a scratch
  data dir.
  - The fakeplayer log shows hello, state v1, pong (1 ms offset), and a
    status.
  - The dashboard shows "1 of 1 online" in blank mode.
  - After a fix, stopping the fakeplayer sends close 1001; the controller
    logs `peer closed: 1001` instead of EOF.
- `make all` passes, and so does `GOWORK=off go test ./...`.

Deviations: the hub API, coalescing pushes, close codes, hello matching,
revocation closing sockets, module wiring, the fakeplayer package, and
timestamps formatted in Go (see Deviations). Findings: 7 (deadlines verified),
9 (`SignIn` groups are session-only), and 10 (`LastUsedAt` gap).

### Phase 5: media ingest and playlists

Built:
- `internal/controller/media` (no framework imports):
  - `Processor`: images (JPEG, PNG, WebP, 25 MB at most) are copied to
    `assets/<sha>.<ext>`;
  - videos are probed, transcoded to H.264/AAC MP4 with faststart, and
    measured with ffprobe;
  - deduplication by source and output hash;
  - failures carry an operator-facing message.
  - `Worker`: a sequential queue; the module re-queues processing rows at
    start.
- `modules/media`:
  - `/media/` lists assets with thumbnails, kind, length, size, and status
    (with the error), and refreshes every 3 s while anything is processing;
  - the multipart upload, up to 10 files, goes through `blob.PutHandler`;
  - delete, refused with 422 while an asset is used or processing;
  - `GET /media/{sha}.{ext}` for a display token or an admin session. Only
    ready assets whose extension matches are served, with Range support, the
    sha256 ETag, `nosniff`, and immutable caching.
- `modules/playlists`:
  - list and create; rename and delete (delete refused while playing);
  - add from ready assets, with optional seconds and a fit;
  - edit seconds and fit; move up and down; remove;
  - every item route checks the item belongs to the playlist in the path;
  - changes push to the displays playing the playlist.
- Config: `PLAYOUT_MAX_UPLOAD_BYTES`, `MediaDir`, `WorkDir`, the
  `limitBodies` wrapper, and TMPDIR in `cmd/controller`.
- Service: `Asset.SourceSHA256`, `AdoptDuplicateSource`, and
  `PlaylistScopes`. `FailAsset` clears the upload key, and `DeleteAsset`
  refuses processing assets.

Verified:
- `media` package tests, run with `-race`:
  - image dedupe; oversized image;
  - video without ffmpeg fails with the explanation;
  - video with ffmpeg: a 321x241 source becomes h264 yuv420p at height
    240, about 2000 ms, and a repeat is deduplicated before any transcode;
  - not media; a missing upload; the worker.
- Controller integration tests:
  - `TestUploadImageAndVideo`: a JPEG and an MP4 become ready with `Kind`,
    `Ext`, and `DurMS`; the path is stripped from the filename; a repeat
    upload adds nothing; the page renders a thumbnail and the length. It
    skips with a message when ffmpeg is missing.
  - `TestUploadWithoutFFmpeg`: the image is ready, the video failed with
    "video uploads need ffmpeg", and the page shows it.
  - `TestMediaServing`:
    - a Range request gives 206 with the right bytes, `Content-Range`, the
      type, `nosniff`, cache headers, and the ETag;
    - a display's bearer token alone gets the whole file;
    - wrong extension, unknown hash, upload key, traversal, and non-asset
      names give 404;
    - anonymous gets 401.
  - `TestDeleteMedia`: an in-use asset gives 422; a free one is deleted and
    no longer served.
  - `TestBodyLimits`: a 4 MiB form is refused after at most 1 MiB is read,
    both as an admin and anonymously with a forged CSRF cookie. An upload
    over `MaxUploadBytes` is refused and leaves no asset.
  - `TestUploadOverOneMiB`: a 3 MiB upload goes through.
  - `TestPlaylistEditing`:
    - add three items (default 8 s, 5.5 s, 3 s), move, remove, and edit;
      the page renders them in order and the stored playlist matches;
    - bad seconds, fit, asset, and direction give 422 with reasons;
    - an item of another playlist gives 404;
    - a missing CSRF token gives 403.
  - `TestPlaylistChangePushes`: adding an item to a playing playlist pushes
    the two-item state to a connected fake player.
- Mutation check: removing the `MaxBytesReader` from `limitBodies` fails
  `TestBodyLimits`; the server then read all 4 MiB in both cases.
- Real binary with a scratch data dir:
  - TMPDIR was set to `data/tmp/spool`;
  - a curl upload of a JPEG and an MPEG-4 AVI gave two ready assets, the
    video transcoded to h264 640x360 yuv420p and shown as 0:03;
  - `uploads/` was empty afterwards;
  - `Range: bytes=0-15` gave 206 with the `ftyp` box;
  - a repeat upload added no asset;
  - a playlist with both items showed 8 s and 3 s, 11 s per loop.
- `make all` and `go test -race ./...` pass. `GOWORK=off` does not build
  until webapp releases `blob` (see Deviations).

Deviations: the storage layout, source-hash deduplication, transcode
arguments, per-route body limits, TMPDIR, seconds in forms, playlist pushes,
and `GOWORK=off` (see Deviations). Finding: 11 (the global body limit).

### Phase 6: control page and actions

Built:
- `modules/control` serves `GET`/`POST /control`, admin only, first in the
  nav.
  - Target: all, each group (with its member count), or each display.
  - Layer: content or intervention.
  - Actions:
    - Web page (URL, plus the full-navigation checkbox);
    - Playlist;
    - Blank: the fallback graphic, black, or an image (intervention only);
    - Clear layer.
  - The fallback graphic form, which pushes to every display.
  - Each action writes the layer through the service, switches the
    displays whose state changed with `Hub().Switch`, and redirects to a
    summary: applied, fell back, offline, and unchanged.
  - Invalid input re-renders with 422 and the reason, keeping what was
    entered.
  - "Currently set" table with per-layer Clear.
- Layered state:
  - `proto.State` `Layer`, `Content`, and `Fallback`, with validation and
    `Assets()`;
  - `Scope.Layer` and `BlankBlack`, and `Meta.FallbackAssetID`;
  - the migration;
  - resolution in `Service.Effective`;
  - `SetFallback` and `Fallback`. `DeleteAsset` refuses the fallback
    graphic.
- `controller.Run`: an ordered shutdown.

Verified:
- `proto` tests: layer validation (17 new cases) and the manifest of an
  intervention, covered content, and fallback.
- `TestUpgradeToScopeLayers`: an old one-state-per-key table becomes
  layers as described, keeps epochs, versions, and fades, accepts a second
  layer on a key, and a second boot is a no-op. The earlier upgrade tests
  still pass through it.
- Service tests:
  - `TestLayers`: group and all interventions cover content, a display's
    own dashboard included; the narrower intervention wins; each
    intervention carries its display's own content, with the original
    epoch; clearing each layer reveals what is under it; with nothing set,
    the fallback; one push key for a playlist on both layers.
  - `TestLayerValidation`: blank content, an unknown layer, and black with
    an image are refused.
  - `TestFallback`: setting it bumps the version and reaches every state;
    a blank shows the fallback by default, or black, or its image; it
    cannot be deleted or be a video; setting it back to black works.
  - `TestBrokenInterventionShowsContent`.
  - The single-layer tests pass unchanged, with blanks as interventions.
- `TestPhase6Acceptance`, on a real listener with fake players: two in
  Lobby, one in Cafe.
  - Content: a playlist on all switches all three with one epoch; a
    dashboard on lobby-2 switches only it.
  - A takeover intervention on Lobby: both get prepare, then commit, with
    equal `at_ms`, each carrying its own content (the playlist and the
    dashboard); Cafe gets nothing.
  - An intervention playlist on all: only Cafe switches ("applied to 1, 2
    unchanged"); its manifest holds both playlists' images.
  - Cafe reconnects to the same state, both epochs included.
  - The fallback graphic reaches all three. Blank shows an image, the
    fallback graphic, or black.
  - Clearing interventions one at a time reveals each layer down to the
    content, with the original epoch; clearing the dashboard returns
    lobby-2 to the playlist; clearing an unset layer says so and sends
    nothing.
  - Rejected with 422 and nothing sent: `javascript:`, `file:`, and empty
    URLs; an empty or unchosen playlist; an unknown action, target, or
    layer; a missing group or image; blank as content; a missing fallback
    image.
  - CSRF and a display token get 403.
- `control` unit test: every title and summary, and crafted query strings.
- Mutation checks:
  - in the service, letting content beat an intervention, or dropping
    `Content`, fails `TestLayers`;
  - in control: dropping the unchanged filter, replacing `Switch` with a
    push, or ignoring the posted layer each fail the acceptance test.
- Real binaries against the Phase 6 smoke database, with `bin/fakeplayer`:
  - the old "takeover" row migrated to an intervention;
  - a dashboard set as content arrived under the takeover as `content`;
  - ending the takeover revealed it;
  - blank as content was refused;
  - SIGTERM with the player connected closed it with 1001 and recorded
    last seen, with no errors.
- `make all` and `go test -race ./...` pass.

Deviations: layered state, the proto fields, the failure rules (with the
deferred stale bar), degraded states, the one-form page, switching only
changed displays, the 1 s lead, the summary in the query string, the
blocking post, and the controller's own `Run` (see Deviations). Finding: 12.

### Phase 7: player shell and window (standalone)

Built:
- `internal/player/shell` (embedded):
  - `index.html`, `shell.css`, and `shell.js`, the scene-based
    `window.__player` with `setClock`, `apply`, `prepare`, and `commit`;
  - `position.js`, a port of `proto.Position`;
  - `selftest.html`/`.js`/`.css`;
  - `position_vectors.json`, 17 cases shared by Go and JS:
    `proto.TestPositionSharedVectors` reads the same file.
- `internal/player`:
  - `Local`, the loopback server (§6.4, hardened; see Deviations);
  - `Window`, the glaze wrapper (§6.5; finding 13);
  - `Player`, which queues the latest state and clock until `hello` and
    passes states as a JSON string literal through `JSON.parse`;
  - `ReadStateFile` and `WatchStateFile`.
- `cmd/player`: `-state-file`, `-watch-state-file`, `-cache`, `-debug`,
  `-width`, `-height`, `-selftest`, `-headless`, and `-version`.
- `testdata/make-media.sh CACHE_DIR`:
  - ffmpeg makes flat red, green, and blue stills (1920x1080) and a 3 s
    H.264 test pattern;
  - it stores them as `CACHE_DIR/assets/<sha256>.<ext>` and rewrites
    `state-slideshow.json` (3 images and the video, 5 s each, 600 ms
    fade), `state-page.json` (example.com), and `state-blank.json` (the
    blue still) with the hashes.
  - ffmpeg output can differ by version, so the committed hashes are
    this machine's. Re-run the script elsewhere before trying the states.

Verified:
- Self-test:
  - in WebKit, `player -selftest -headless` prints `selftest PASS: 17
    vectors` and exits 0;
  - in Chromium, `TestSelftestInChromium` loads the page with `--headless
    --dump-dom` against a test `Local` and checks the title and the
    `selftest` event (skips if Chromium is missing).
  - Mutation check: changing `t < d` to `t <= d` in `position.js` makes
    the WebKit self-test fail one vector and exit 1.
- On the desktop (`DISPLAY=:0`, X11, 956x1041 window, no compositor
  kiosk), each window frame was captured about ten times a second with
  ImageMagick `import`, shrunk, and classified by mean colour.
  - Slideshow, 42 s (two full cycles, eight fades): every item held
    about 5 s, and each fade was a monotone ramp of about 600 ms. Zero
    black or white frames in 420.
  - A 60 s run showed the same on three more cycles.
  - One earlier run showed a single black frame 50 ms into the first fade
    after start. Five runs built to repeat it (start on the video 2.5 s
    before the boundary) did not. `will-change: opacity` on the layers
    was added as a precaution, and five more runs were also clean.
  - Video, alone in a 10 s item: the 3 s clip looped three times with
    motion in 98 of 99 frame pairs and no dark frame.
  - `-watch-state-file`: slideshow, then blank, then page, then the
    slideshow again (a lower version) each showed within 440–540 ms of
    the file write, with no shell errors.
  - Startup: the GTK background for 200–300 ms, then the shell's black
    for one or two frames until the first item loads (see Deviations).
- Unit tests:
  - `Local`: the shell's headers, files, and no Go source; 404 for a
    missing or wrong token, traversal, a non-hash or wrong-extension media
    name, and unknown routes; 421 for a foreign Host; Range on media; JSON
    only, with size and shape checks on hello and event.
  - `Player`: nothing evaluated before `hello`; on `hello`, the clock then
    the latest state; queued again after `Navigating`; a URL built to
    break out of the literal arrives intact.
  - State files: strict decode and validation, and the `testdata` states.
  - The watcher: a half-written or invalid file is skipped, and the same
    state is not re-applied.
- `make all`, `make player-nocgo` (forbidden deps), and
  `go test -race ./internal/player ./internal/proto` pass. The race run
  first caught the tests setting `Local` hooks after `Serve`. They now set
  them before, and `cmd/player` starts serving just before `Run`.

Deviations: scenes, no shell version check, `loadeddata` and the video
offset, media errors, the extra events, the framing sandbox, full
navigation in Phase 9, the player flags and cache name, loopback
hardening, the startup background, and the hand-edited `go.mod` (see
Deviations). Finding: 13.

### Phase 8: player connected to the controller

Built:
- `internal/player/clock.go`: `Clock`, a best-of-round offset estimate;
  `NewSample`.
- `internal/player/cache.go`: `Cache`.
  - Fetch and Prefetch, two downloads at a time, shared between callers
    and run under the cache's own context.
  - Each download goes to a `.part` file, is checked by size and sha256,
    then renamed into place.
  - `CleanParts`, `Touch`, and LRU `GC` over a limit.
- `internal/player/conn.go`: `Conn`.
  - Reconnects with backoff; sends `hello` with the applied version.
  - Takes `state`, `prepare`, and `commit` with per-connection version
    checks, applying states through a worker that waits for their assets.
  - Answers `ready` from the shell's event; sends `status` every 5 s, with
    the item on screen, pending downloads, and errors since the last one.
  - Clock rounds; `Resume` from `<cache>/state.json`.
- `Player.Prepare` and `Player.Commit`: a commit makes the prepared state
  the one a reloaded shell is sent.
- `cmd/player`: `-controller`, `-id`, the token (from the environment by
  default), and `-cache-limit-mb`; `-state-file` still runs without a
  controller.
- Fixed from Phase 7: the "player started" log line printed the loopback
  URL with its per-run token in it.

Verified:
- Unit tests:
  - **clock:** best sample of a round, and empty rounds;
  - **cache:** download and verify; a wrong-bytes then short response
    retried until the real file (the acceptance case); giving up after the
    attempts; 404, 401, and a path in an asset ID; at most two at a time,
    shared between callers; a cancelled wait leaving the download running;
    `.part` cleanup; GC by limit, age, and in-use;
  - **conn**, against a scripted fake controller whose clock runs 5 s
    ahead:
    - hello, and a playlist shown only once cached;
    - the clock offset recovered within 10 ms;
    - status with the item and errors, each error reported once;
    - the state saved;
    - a page superseding a playlist stuck downloading;
    - a failed download reported and retried until it worked;
    - a blank shown after `BlankWait`;
    - prepare, ready, commit;
    - a stale commit and an older state ignored;
    - no ready when too slow or the shell is not loaded;
    - reconnect with `applied_version`, and a lower version accepted on
      a new connection;
    - resume from disk with the controller refusing;
    - a refused token retried at `BackoffMax`.
  - Mutation checks fail the matching test:
    - no sha256 check;
    - no stale-commit check;
    - no cancelling of a superseded wait. The test first missed this one,
      because both states arrived before the worker woke; it now waits
      until the playlist download has started.
    - keeping the version floor across connections.
- `TestPlayerAgainstController` (`internal/controller`): two real `Conn`s
  and `Cache`s, with a stand-in page, against the real controller.
  - A group playlist set from the control page is downloaded, verified
    byte for byte, prepared, and committed by both players at the same
    `at_ms`.
  - Their status reaches the hub, the clock syncs, the state is saved,
    and a pushed page arrives.
- Real binaries on `DISPLAY=:0`: a fresh controller, set up through its own
  pages by a script (sign in, group, two displays and tokens, upload the
  Phase 7 media, playlist, play on the group).
  - Two players with their own `-id` and `-cache` downloaded the four
    assets (the video as transcoded by the controller) and played.
  - Offset-corrected slide times (`at_ms` of the shell's `slide` events)
    for 9 paired transitions differed by 20 ms (the first show, which
    waits for loading) and then 0–1 ms.
  - Both players share this machine's clock, so their offsets are 0. The
    clock correction itself is checked by the unit test (a 5 s skew),
    not here: `libfaketime` is not installed, and would not reach Go's
    clock anyway.
  - Controller stopped for 5 s and restarted: the player logged the close,
    two refused dials, and the reconnect with `applied_version=7`. The
    same state came back and the shell ignored it. Its window, captured
    throughout, kept to the schedule with 0 dark or white frames in 200.
  - Player restarted with the controller down: it logged "resumed saved
    state" and played the playlist from its cache.
  - A corrupted download was checked only by the unit test above. Doing it
    with the real binaries needs a proxy that corrupts `/media/` and passes
    WebSockets, which was not built.
- Power cycle (after the owner asked whether the player survives one):
  - Startup resumes `state.json` with or without the controller, but
    nothing starts the player at boot yet (Phase 10).
  - Two gaps found and fixed:
    - a clock behind the epoch froze the slideshow on its first item.
      `Position` now wraps. All 20 shared vectors pass in Go, in WebKit
      (`player -selftest`), and in Chromium. Two of the new expectations
      were first worked out by hand and were wrong; an independent
      floor-mod check agreed with the code.
    - renames were not made durable. `strace` of
      `TestConnHelloStateAndClock` shows, for an asset and for
      `state.json` alike: fsync of the file, rename, open of the
      directory, fsync of the directory.
  - Not tested: pulling the power on a real device. That belongs with the
    Phase 10 boot setup.
- `make all`, `make player-nocgo`, and `go test -race ./...` pass.

Deviations: `Position` wrapping, durable saves, per-connection versions, when a state is shown, the prepare
deadline, clock rounds, backoff on refusal, cache verification and GC,
player configuration, the saved state's path, and the URL helpers (see
Deviations).

### Phase 9: takeover and blank end to end

Built:
- `internal/player/apply.go` (split out of `conn.go`): the failure chain
  (`chain`, `check`, `resolve`), the applier, retries with backoff,
  `prepare` and `committed` through the same chain, `failed` events from
  the shell, status with the shown layer and the failure.
- `internal/player/pagecheck.go`: `CheckPage`.
- `Player`: full navigation (cover, navigate, return, timeout, prepare and
  commit while away); `Page` gains `Navigate`; `New` takes the shell URL;
  `Navigation` is wired to glaze's `OnNavigation` in `cmd/player`.
- Shell: a page that has not loaded within 8 s is not revealed; the shell
  posts `failed` and keeps what is on screen. A prepare that fails sends
  no `ready`.
- `proto.Status` gains `layer` and `failed`; the hub keeps the last error;
  the displays page has a Status column.
- Prepare/commit with the offscreen preload and delayed flip were already
  in place from Phases 7–8; blank with a static image too.

Verified:
- Unit tests:
  - **CheckPage**, against a local server: XFO DENY and SAMEORIGIN,
    `frame-ancestors` none, self, `*`, and loopback, other CSPs,
    redirects, 404, 502, full navigation ignoring framing, a timeout, a
    closed port.
  - **conn**: content failing to the fallback graphic and recovering on
    retry; an intervention falling to its content on its own epoch, then
    back to the page once the site answers; the whole chain (a refused
    frame over a 404 dashboard shows the fallback; full navigation of the
    same page works; no content goes straight to the fallback); shell
    failures moving down one level at a time, ignoring stale ones, and
    nothing below the fallback; a prepare resolved as the content.
  - **player**: full navigation (cover then navigate; same page again is
    a no-op; a stray hello ignored; prepare answered while away; commit
    returns to the shell, whose hello applies the state; a failed and a
    timed-out navigation return and report `failed`); a superseded cover
    does not navigate.
  - Mutation checks fail the matching tests: no X-Frame-Options check, no
    content level, a shell failure not moving down, no retry, navigation
    failures ignored, a superseded cover still navigating.
- `TestPlayerFailureOnDashboard` (`internal/controller`): a takeover whose
  page cannot be reached leaves the player on its fallback, and the
  reason reaches the hub and the displays page.
- Real binaries, a controller and two players set up as in Phase 8, with a
  local test server for the pages. The players ran inside a nested
  `Xephyr :5` server: on `:0` they were on a hidden workspace, where
  WebKit stops painting and window captures go stale. Windows captured at
  10 fps and classified by colour:
  - An embeddable page taken over on the group: both players faded from
    the slide to the page in the same frame; no white or loading frame.
  - An `X-Frame-Options: DENY` page with full navigation: both faded to
    black (500 ms) and showed the page in the same frame. Clear override:
    both returned on the slide the epoch dictates (green, 5.5 s in), in
    the same frame, after one black frame (the shell reload).
  - A refused URL: nothing visibly changed (prepared as the content), and
    the displays page showed the reason for both. A URL that never
    answers: the slideshow ran on in sync; the hub fell back to a plain
    state after its ready timeout and the player gave up after 8 s, 9 s
    after the post.
  - A page that answers the probe but hangs the WebView: the shell failed
    it after 8 s, the player went back to the content, about 13 s after
    the post (the hub's prepare wait, then the shell's). Before the
    shell's page timeout was cut from 15 s to 8 s, this took 20 s.
  - Blank black, then blank with an image, then a playlist: fades to black,
    to the image, and back to the slides, in step on both.
- `make all`, `make player-nocgo`, `go test -race ./...`, and
  `player -selftest -headless` pass.

Not done:
- The stale-content bar (deferred by the owner).
- While a page that answers the probe but not the WebView is retried, the
  dashboard briefly shows the intervention as shown (the check passes)
  until the shell fails it again.

Deviations: the failure chain, page checks, full navigation, the shell's
page timeout, status fields (see Deviations).

### Phase 10: hardening, docs, packaging

Built:
- Dashboard: a display connected but silent for 20 s is offline ("the
  player may be stuck"); pending downloads ("downloading N files"); the
  last error (Phase 9). `hub.StatusStale`, `DisplayStatus.Reporting`,
  `StatusAt`.
- `jittered`, the reconnect wait, split out so it can be tested.
- fakeplayer `Config.Status`, a hook to edit each status (tests).
- `make build-controller`, `make build-player-all`.
- `README.md`: building (with the workspace), controller packages and
  every configuration key (Playout's and the framework's), TLS proxying
  with WebSockets, a systemd unit for the controller; display-host
  packages (Debian and Void), adding a display, player flags, `cage`, a
  systemd unit starting `cage` on tty1; operating notes.
- NOTES framework finding 14 (the framework is not published).

Verified:
- Tests: `Reporting` (cut-off at 20 s, grace after connecting, renewed by
  a status) and `StatusAt` from the hub clock; the Displays page shows
  "downloading 3 files" from a fakeplayer; jitter bounds and spread
  (10 waits, at least 5 distinct). `.part` cleanup and GC were already
  covered (`TestCacheCleanPartsAndGC`); startup calls `CleanParts`.
- Live: a fakeplayer that never sends status showed online at 5 s and
  "offline … no status for over 20 s" at 23 s.
- `make all`, `make build-player-all` (ELF x86-64 and aarch64), and
  `go test -race ./...` pass.
- README followed in a scratch directory, in order:
  - **Gap:** cloning the framework from GitHub, as written, fails to
    build (`webapp/blob` missing; finding 14). The README now says so.
    The rest was followed with the local framework checkouts.
  - Build, then the controller with the README's environment file
    (`PLAYOUT_PRODUCTION=true`, a generated session key, bootstrap
    admin): started, created the admin, redirected `/` to `/login`.
    Without the session key it refuses to start, as written.
  - **Not followed:** the TLS proxy (no Caddy or nginx here). Sign-in
    over plain HTTP needs Secure cookies off, so the rest ran with
    `PLAYOUT_COOKIE_SECURE=false`.
  - Display added through the pages; the cross-built
    `player-linux-amd64` run exactly as written (`cage -d --`, the three
    environment variables, default cache), with a fresh `HOME` standing
    in for the `playout` user: connected, cached under
    `~/.cache/playout-player`, showed the playlist; the Displays page
    showed it online.
  - **Not followed:** the systemd units. This machine runs runit, and
    `systemd-analyze` is not available, so the units are unchecked.
    The player unit is the `cage` project's tty1 recipe. The Debian
    package names are unchecked too; the Void ones are installed here.
- Soak: one hour, one player (`player` binary, 640×360, in a nested
  `Xephyr :5`; see Phase 9), a 10-item playlist (nine solid images of
  8 s and the 3 s test video; a 75 s cycle).
  - Visual: a frame classified every 0.5 s and checked against the
    schedule from the state's epoch (skipping 800 ms after and 300 ms
    before each boundary for the fade). 7199 frames, 48 cycles, **0 off
    schedule, 0 black or white frames**. No warnings or errors in the
    player log, no reconnects.
  - Memory (RSS):
    - `player` (Go and the GTK UI process): flat, 218–220 MiB.
    - `WebKitNetworkProcess`: 56 → 60 MiB.
    - `WebKitWebProcess` (the shell): rose about 15 MiB/min from 229 to
      701 MiB at 32 min, dropped to 460 MiB at 34 min (WebKit reclaiming,
      presumably its memory-pressure handling), then 452–500 MiB to the
      end (482 MiB at 58 min).
    - So no runaway growth within the hour, but the sawtooth and the slow
      drift after the drop mean a slow leak is not ruled out. A 24-hour
      soak on display hardware is the next check, especially on a small
      ARM board, where 700 MiB before reclaiming may not fit.

Not done:
- TLS proxy and systemd units unverified (above).
- A 24-hour soak, and the power-pull test on a real device (Phase 8).

Deviations: offline means not reporting, the build targets, deployment
(see Deviations); framework finding 14.

### Saved pages (after Phase 10)

Built:
- `models.Page` and `scopes.page_id`, replacing the scope's own URL and
  flag; the `saved-pages` migration (see Deviations, "Pages are saved").
- `service`: `CreatePage`, `UpdatePage` (bumps the version), `DeletePage`
  (refused while showing), `GetPage`, `ListPages`, `PageScopes`.
  `SetScope` takes `PageID`; `build` loads the page and degrades to the
  fallback if it is gone.
- `modules/pages`: list and add, edit (pushes to the scopes showing it),
  delete; nav entry after Playlists.
- Control: a page select in place of the URL field and checkbox; the
  "Currently set" table shows the page's name and URL.

Verified:
- Service tests (validation, edits reaching effective states under a new
  version, delete refused in use, a missing page degrading), migration
  tests (from one state per key, and from layers with URLs in the scopes;
  indexes kept; a second boot is a no-op), and `TestPagesUI` (forms,
  rejected input kept, shown from Control on a fake player, an edit
  pushed to it, delete refused then done, admin and CSRF guards).
- A dev controller driven over HTTP, and the Pages, edit and Control
  pages rendered in Chromium.

Not done: pages as playlist items (Future work).

### Site icon

Built:
- A favicon of the seven broadcast colour bars over the short reverse
  ("castellated") row:
  `internal/controller/static/favicon.svg`, and `favicon.ico` (16, 32,
  and 48 px, rendered from the SVG).
- A `site` module (`internal/controller/site.go`), whose only job is to
  serve the controller's own static files at `/static/playout/`.
  `Routes` shares the SVG's build-stamped URL as `favicon` with every
  render, and serves `/favicon.ico` publicly.
- webapp-bulma `0408a50` (owner-approved): `base.p2` links `favicon` when
  the application supplies it, and nothing otherwise. It has a render
  test and is documented in the theme's README and AGENTS.

Verified: `TestFavicon` checks the link on the sign-in, admin, and
not-found pages, and that the SVG and the ICO are served to anonymous
requests. The theme's `make all` passes, as does its new test against the
published framework (`GOWORK=off`). The draft was checked at 16, 32, and 64
px on light and dark backgrounds. The owner chose the castellated variant
over plain bars. At 16 px its bottom row is busy, and the light grey first
bar is faint on a light tab bar.

### Framework findings addressed

The outstanding webapp findings were fixed in the framework (webapp
`85e9a49`..`539dbd8`, one commit per finding; webapp-bulma `72e0f4a` for
the flash notification) and Playout adopted the fixes:

- **Body limits (11).** `webapp.WithRouteBodyLimit(POST, /media/upload, …)`
  replaces the raised global limit and the `limitBodies` wrapper.
- **No upload spooling (11).** webapp's CSRF check reads a multipart
  token from the leading fields and replays the bytes; the `TMPDIR`
  override in `cmd/controller` is gone.
- **Shutdown (12).** `ws.Live` and `media.Library` implement
  `webapp.Stopper`; `controller.Run` and the tests' `stopMedia` are gone,
  and `cmd/controller` calls `a.Run()`.
- **Flash messages.** The Control summary is a flash; `readResult` and the
  query-string encoding are gone.
- **`datetime` filter.** The display list and the dashboard pass
  `*time.Time` to `|datetime`; both `formatTime` helpers are gone.
- **`LastUsedAt` (10).** The display list's "used …" line now appears.
- **webapptest (9).** `newLiveApp` uses `Serve`.

Verified: `make all`; `TestPlayerFailureOnDashboard` now checks the
token's last use and last seen on the displays page and the dashboard;
the Control integration tests see the summary through the flash. webapp's
own tests cover each framework change (the flash round trip and forged
cookies, route limits, a 40 MiB upload with nothing written to `TMPDIR`,
stop order with the database still open).

Deviation: the Control summary is now one line ("Title: summary.") in the
theme's notification, not a bold title over a summary.

### Framework releases

The framework was published: webapp v0.0.3 (everything through the
findings commits above, plus a `themetest` flash check) and webapp-bulma
v0.0.4 (the flash notification and site icon, pinned to webapp v0.0.3).
`go.mod` now requires both; authware stays v0.1.7. Finding 14 is fixed: a
plain clone builds without the sibling checkouts, and README no longer
asks for them.

No code changes were needed. Two v0.0.3 changes affect a deployment:

- **The CSRF cookie is renamed** from `csrf_token` to the
  prefix-derived name (`Service.CSRFName()`). Admin forms left open across
  the upgrade fail CSRF once (403); reloading fixes them. Playout's tests
  already read `CSRFName()`, and players use bearer tokens, which skip CSRF.
- **Disabling an account refuses its API tokens.** Display tokens belong
  to `display-` identities with no account, so they are unaffected.

Verified: `make all` (workspace, siblings at webapp `84735fc`,
webapp-bulma `0fc004a`), and `GOWORK=off go vet ./...` and
`GOWORK=off go test ./...` against the published releases. `GOWORK=off go
mod tidy` works again; the hand-editing note in Deviations is struck.

### Permissions split

The single superuser role is replaced by operator grants, all in the
`PLAYOUT` module (`internal/controller/perms`), at the owner's direction:

| Grant | Guards | Declared by |
| --- | --- | --- |
| `PLAYOUT:MEDIA` | `/media/` (list, upload, delete) | media |
| `PLAYOUT:PLAYLIST` | `/playlists/` | playlists |
| `PLAYOUT:PAGE` | `/pages/` | pages |
| `PLAYOUT:CONTROL` | `/control`: content and the fallback graphic | control |
| `PLAYOUT:OVERRIDE` | `/override`: interventions, blank included | control |
| `PLAYOUT:DISPLAYS` | `/displays/`, `/groups/`, display tokens | displays |

- `PLAYOUT:ADMIN` holds all six by the framework's module-admin rule;
  `CORE:ADMIN` holds everything. The bootstrap account is still
  `CORE:ADMIN`.
- **Override is its own page.** The Control page used to set both layers.
  `/control` and `/override` are now one template with a `surface` (path,
  layer, grant), and the layer comes from the page, never from the form, so
  each route's guard is the whole check. Both pages list everything set;
  each offers Clear only on its own layer. Blank is on Override only, the
  fallback graphic on Control only.
- **The dashboard** (`/`) and **asset files** (`/media/<sha>.<ext>`) admit
  any operator grant (`perms.AnyOf`), since every page shows thumbnails.
  Asset files also admit `DISPLAYS:PLAY` as before. `PLAYOUT:DISPLAYS`
  does not satisfy `DISPLAYS:PLAY`, as they are different modules.
- **Users page** (`/users/`, module `users`, `CORE:ADMIN` only): create
  accounts, set passwords, disable, and tick grants. It offers
  `CORE:ADMIN`, `PLAYOUT:ADMIN`, and the PLAYOUT grants that loaded modules
  declare (`App.Permissions`), leaves other groups alone, refuses
  `display-` usernames, and does not let an administrator remove their own
  `CORE:ADMIN` or disable themselves. Identities travel in a query or form
  field, since one may contain `/`.
- **Limits, from the framework:** a session carries the groups it was
  issued with, so a grant change applies at the next sign-in, and a
  disabled account's open session lasts until it expires. The page says so.
  Checking the store per request (`Service.HasPerm(ctx, …)`) would close
  that gap at a query per request; not done.
- Pages was not in the owner's list of grants; it got its own
  (`PLAYOUT:PAGE`) rather than riding on Playlist.

Verified: `make all`; `TestPermissionMatrix` (every grant against every
page and nav link), `TestControlAndOverrideLayers` (a forged `layer`
field is ignored, each page refuses the other's grant),
`TestMediaFilesForOperators`, and `TestUsersPage` (create, grant,
lockout guards, sign in as the new account, disable). Smoke test on the
binary: an Override-only account sees Override and the dashboard in the
nav, and gets 403 elsewhere. `GOWORK=off go build ./...` still passes;
nothing here needs a framework change.

### Void Linux display host (runit)

Built: a README section running the player at boot on Void, next to the
systemd unit. It is a runit service (`/etc/sv/playout`, renamed from
`playout-player`) that starts `cage` as `_playout` through `seatd`, plus a
`vlogger` log
service. The service has no PAM login session, so these choices follow:
- **Seat:** seatd, forced with `LIBSEAT_BACKEND=seatd`, because
  elogind's libseat backend needs a session.
- **Runtime directory:** the run script creates `XDG_RUNTIME_DIR` itself.
- **Groups:** `_seatd` and `video` are passed to `chpst -u`, since chpst
  drops unlisted supplementary groups. `video` was added after the
  owner's first run on hardware failed EGL setup with "permission
  denied": Mesa opens `/dev/dri` itself, not through seatd.
- **Environment:** `HOME` is set so the cache lands under `~_playout`
  (`/var/lib/playout-player`).
- **Ordering:** there is no network-online target in runit; the player
  resumes from its cache and keeps retrying the controller.

Verified on this (Void) machine:
- The documented run script passes `sh -n`.
- `cage` 0.3.0's `-d` flag exists.
- The installed libseat has both the seatd and logind backends and reads
  `LIBSEAT_BACKEND`.
- `chpst -u user:group:group…` sets the listed groups and drops the
  others (its man page).
- `socklog-unix`, `nanoklogd`, `vlogger` and `svlogtail` exist.

Not verified: the service has not been run. This machine uses elogind
and has no seatd, and installing services needs root.

### Name: Playout, not signage

The project is **Playout**. "Signage" remains only where it names the kind
of system ("a digital signage system").
- **Site title:** `SiteTitle` was "Signage controller"; it is now
  "Playout", in every page title and the navbar brand.
- **README:** examples use `playout.example.org` and a `playout` user
  instead of `signage`.
- **DESIGN.md:** names the project and its module path, and gives the
  cache as `playout-player`. The two NOTES deviations that recorded those
  differences are removed.
- **Tests:** the URL test's path prefix is `/playout/`.

Verified: `make all`.

"Playout" is capitalized where it names the project: prose, the site
title, the player window and shell titles, and the systemd unit
descriptions. Lower case stays where it is an identifier in use:
- the module path, packages and paths;
- the `playout` template and static namespaces and the permission module
  (shown as `PLAYOUT:*`);
- the `PLAYOUT_*` environment variables;
- the `playout` system user (systemd), `_playout` (Void), and
  `StateDirectory`;
- the checkout directory.

### Display host requirements (from a Chromebit trial)

The owner ran the Void runit service on an Asus Chromebit (RK3288,
Mali-T760, armv7l, **musl**, Mesa 26.2.8, cage 0.3.1).
- **Groups:** seatd worked once `video` was added (see the Void entry).
- **Crash:** `cage` then segfaulted in a loop. It crashed with `foot`
  instead of the player, and `eglinfo -B` crashed too, even with
  `LIBGL_ALWAYS_SOFTWARE=1`. So the fault is in Mesa on that machine,
  not in Playout. `WLR_RENDERER=pixman` let `cage` run. Not debugged
  further; the owner will reinstall the Chromebits with glibc.
- **On glibc** (same hardware, reinstalled), `eglinfo -B` works without
  `LIBGL_ALWAYS_SOFTWARE` and reports panfrost; only the X11 platforms
  fail, as expected without an X server. The crash is specific to musl,
  most likely musl's 128 KiB default thread stack in Mesa. No backtrace
  was taken.
- **README:** now has a troubleshooting note on `pixman` and
  `LIBGL_ALWAYS_SOFTWARE`.

Found while checking whether the player could run there:
- **musl is not supported.** purego's fake cgo hard-codes glibc names
  (`libc.so.6`, `libpthread.so.0`, `libdl.so.2`), and the binary asks
  for a glibc loader. The README's display-host requirements now say
  glibc.
- **armv7 builds**, with `GOARCH=arm GOARM=7` and `CGO_ENABLED=0`.
  - The binary asks for `/lib/ld-linux.so.3`. Void's armv7l `glibc`
    package ships it as a link to `ld-linux-armhf.so.3` (checked in the
    package's file list).
  - The ELF float-ABI flag is unset; glibc accepts that. purego passes
    floats in VFP registers unless `goarmsoftfp`, which matches hard
    float.
  - `go test ./internal/player/ ./internal/proto/` passes for
    `GOARCH=arm` under `qemu-arm` with that glibc as the sysroot.
- **Void armv7l has the packages:** `libwebkit2gtk41` 2.50.4, `cage`,
  GStreamer and `mesa-dri` (from the repository index).
- **purego** lists linux/arm as tier 2: best effort, and no structs by
  value.
- **glaze on 32-bit:** one ABI bug, in code the player doesn't use. It
  declares `g_memdup2`'s `gsize` as `uint64`, which shifts the argument
  registers on 32-bit ARM. That path only runs for custom URI schemes,
  and the player registers none. `g_signal_connect_data`'s `gulong`
  return is also declared `uint64`, and the player ignores it.
  `GdkGeometry` has the same layout on 32-bit.
- **Not verified:** the player hasn't run on real armv7 hardware, and
  WebKit's software rendering hasn't been tested on it.

### Void setup script

Built: `contrib/void/setup-player.sh`, which sets up a glibc Void display
host as root. It replaces the manual Void steps in the README.
- **Names:** the service is `playout` and the user is `_playout` (Void's
  convention for system accounts), with home `/var/lib/playout-player`.
  The systemd example keeps `playout`.
- **Steps:** it refuses musl, installs the packages, creates the user,
  installs the player and runs `-version` (so a wrong-architecture binary
  fails here), writes `player.env` with shell-quoted values, writes
  `run` and `log/run` (each through a `.new` file and rename), enables
  seatd and the log services, removes `agetty-tty1`, and links or
  restarts `playout`.
- **Prompts:** any of the three values not in the environment is asked
  for, the token without echo.
- **Re-runs** keep `player.env` unless all three values are given.
- **Extra settings:** since the run script sources `player.env`, settings
  such as `WLR_RENDERER=pixman` go there rather than into the generated
  script.

Verified:
- `shellcheck -s sh` is clean.
- Dry runs with stubbed `xbps-install`, `useradd`, `chown` and `sv`, and
  paths rewritten into a scratch root:
  - a first run writes the expected `player.env`; a token containing `'`
    round-trips through `.`;
  - a re-run keeps `player.env` and restarts the service;
  - with no values and no terminal it stops before installing anything;
  - existing (and dangling) service links are left alone.

Not verified: a run on a real Void host as root.

### Chromebit on glibc: first run

The owner's Chromebit, reinstalled with glibc and set up with the script:
the player connected and showed still images. Two apparent problems, both
explained:
- **Web pages:** the test page was Google, which refuses framing. That
  is expected; such pages need full navigation (see the README).
  - `glib-networking` was already installed on the device, pulled in by
    another package.
  - Void's `libwebkit2gtk41` doesn't depend on it (checked in the
    armv7l repository index), and without it WebKit can't load
    `https://` pages. So it is now listed explicitly in the setup script
    and the README's package lists.
- **Cursor:** cage 0.3.0 (`seat.c`, read upstream) draws a cursor only
  while the seat has a pointer device. The device had one attached.
  Without one, cage shows no cursor.
  - With one attached, the client chooses the cursor once cage sends
    pointer-enter on map. The shell's `cursor: none` only takes effect
    after a pointer event over the page.
  - Left as is: a sign has no pointer attached.

### Fades and large images (Chromebit)

On the Chromebit (RK3288, Mali-T764 on panfrost, 1920x1080), a switch
to a playlist of one 1080p image faded, but switching to playlists of
12–16 MP camera photos (4608x3456 and similar, 3–5 MB) cut, and so did
slide changes between those photos.
- **Not the shell's logic.** Driven directly in WebKitGTK 2.50 and
  Chromium, every switch (apply, prepare/commit, mid-cycle, video) runs
  its CSS transition. The controller sends the same prepare/commit for
  every playlist (checked with a throwaway end-to-end test).
- **Image size.** Images are stored as uploaded, and the first frame of
  a fade is where WebKit first draws one. Screen captures in WebKit on
  a desktop: a 16 MP photo loses the first 160–200 ms of a 600 ms fade
  (the ramp starts a third of the way in); the same photos at
  1440x1080 ramp cleanly from the first frame. On the Chromebit the
  loss is the whole fade.
- **Drawing the waiting layer underneath** (opaque and covered, rather
  than at opacity 0) did not remove the stall on the desktop; reverted.
- **FHD copies on the Chromebit** (the same photos resized by ffmpeg to
  1440x1080, in a playlist of their own)
  fade inconsistently: some cleanly, some jump partway through.
- **The GPU is in use.** `WebKitWebProcess` holds `renderD128`
  (panfrost); `card0` is rockchip-drm. `Xwayland` is also running under
  cage, which something (likely `dbus-launch`) started.

Diagnostics added (branch `fade-diagnostics`):
- **`fade` shell event.** `shell.js` `watchFade` counts the
  `requestAnimationFrame` callbacks during each fade (scene and slide)
  and reports frames against the 60 Hz count, the delay to the first,
  the longest gap and where it fell, media loads in flight, the media
  (asset prefix and natural size), and the viewport and
  `devicePixelRatio`. The player logs it at Info (`msg=fade report=...`).
  rAF counts main-thread frames; an animation WebKit ran on its
  compositor thread would not show there.
- **`make build-player-all` builds `bin/player-linux-armv7`** (GOARM=7).

Chromebit reports (59 fades, `screen=1920x1080@1`, so not HiDPI): every
fade loses its time in one stall right after its first frame, then runs
at frame rate, so the GPU blends fine and the cost is WebKit drawing the
new image the first time it is visible.
- 16 MP originals: 2–3 of 36 frames, a 560–1020 ms stall. The next
  item's decode was often still in flight 4.5 s later (`loading=1`).
- 1440x1080 copies: 18–25 frames, 180–300 ms, when the fit is cover
  (scaled up); 27–32 frames, 100–180 ms, when contain (drawn at size).
- A single 1920x1080 image: 21–31 frames, 93–219 ms.
- The player is on Wayland (`WAYLAND_DISPLAY` set, no `GDK_BACKEND`, so
  GTK 3 takes Wayland first). Xwayland is for something else.

**Fix: prime before fading** (`shell.js` `fadeIn`). A layer about to fade
in is first put on top at opacity 0.012 for two frames, so the first
draw happens then, unseen; the fade starts after it. 0.012 rather than
lower because WebKit's compositor treats an opacity under 0.01 as
invisible and skips the layer (TextureMapperLayer, from memory of the
source, not checked). A 1.5 s timer starts the fade anyway if frames
stop (a hidden window). The fade, and the `slide` and `shown` events,
start later by the priming time: on a Chromebit up to ~300 ms for a
1080p image, so displays of different speeds fade that far apart.
- Desktop WebKit, full-size photos: priming took 63–84 ms on a photo's
  first draw; every fade then had 38 frames and no gap over 17 ms
  (before: 53–79 ms gaps at the start).
- `fade` reports now carry `primed=`.
- **Chromebit, with priming:** every fade got 33–37 of 36 frames, its
  longest gap 20–57 ms. Priming took 90–320 ms for the 1440x1080
  copies and 600–950 ms for the 16 MP originals, which now fade too,
  that much late.

**A replaced scene holds** (`hold()`). Switching from the full-size
playlist to the resized one as the first reached a slide boundary: the
old scene's slide change
(a 16 MP photo, primed 583 ms) stalled alongside the new scene's first
draw and got 1 frame, visible just before the new scene faded in over
it. On reveal the old scene now stops its schedule, and a slide change
it is still priming is dropped (`fadeIn`'s `alive`); its video keeps
playing under the fade. Checked in WebKit with a commit at a slide
boundary: no old slide change, the switch fades with 38 frames.

**The hold starts when the replacement starts loading**, not at reveal.
On the Chromebit an old slide change began priming (713 ms) just before
a prepare arrived; its fade started before the commit and stalled
611 ms on the new scene's loading (1 frame).
- `newScene` holds the scene on screen. `discard` (a failed load, a
  superseded prepare) calls `settle`, which resumes it once no scene
  younger than `holdMaxMS` (15 s) is waiting; `newScene` also schedules
  a `settle` at 15 s, so a prepare that is never committed (a lost
  commit, a prepare that raced a plain state) freezes slides for 15 s at
  most, not for good.
- A slide change dropped while priming leaves the playlist as it was:
  `active` only moves to the new slot once its fade starts, and `shown`
  goes back to the item on screen, so `resume` shows the item due.
- `discard` skipped entries with no scene (a prepare of the state
  already on screen) only by luck: with such an entry in `prepared`, an
  `apply` called `.stop()` on `undefined`. Guarded.
- Checked in WebKit: a prepare 0.6 s before an old slide boundary and
  committed after it (no old slide change; the switch 39 frames), and a
  prepare never committed (slides held, resumed on schedule after 15 s).

Owner's decisions so far: images will be resized at ingest to fit
1920x1080, with ffmpeg. With priming, that is for decode time and
memory (a 16 MP photo takes seconds to decode on the Chromebit), not
for the fade itself.

### Images resized at ingest

An uploaded image larger than 1920x1080 as shown is stored resized to fit
(`media.MaxImageWidth`, `MaxImageHeight`), keeping its aspect and format
(JPEG at `-q:v 2`, PNG, WebP at quality 90), with lanczos scaling. One that
fits is stored as uploaded, EXIF and all.
- **Sizes are recorded.** `Asset.Width`/`Height` (new columns, added by
  AutoMigrate, default 0) are the stored size as shown; 0 means not
  measured.
- **EXIF orientation is read in Go** (`jpegOrientation`, a small APP1/TIFF
  reader) and applied as explicit filters with `-noautorotate`. ffmpeg 6.1
  applies JPEG orientation by itself, but older releases (Debian's 5.x) do
  not, and ffprobe reports the raw size either way. The filter table
  (2 `hflip` … 8 `transpose=2`) was checked against ImageMagick's
  `-auto-orient`, and `TestImageOrientation` checks all eight by where a
  marked corner lands. A re-encoded file has no EXIF, so it is not turned
  twice.
- **Dedupe still works on the upload.** The resized file has its own
  `SHA256`; `SourceSHA256` is the upload's, so uploading the same photo
  again is caught before any resizing.
- **Without ffmpeg or ffprobe**, or when ffmpeg cannot read or resize an
  image, it is stored as uploaded and a warning logged (once, for a
  missing ffmpeg). DESIGN 5.5's "images still work" holds.
- **Images already stored are resized on start.** `Library.QueueUnmeasured`
  (called by `New`, only when ffmpeg is present) queues every ready image
  with no recorded size as a refit job on the ingest worker, behind any
  uploads. A refit measures the stored file and, if too large, stores the
  resized one and calls `Service.RefitAsset`, which swaps the asset's file
  and bumps the version in one transaction; the old file is then deleted
  and every display pushed (`PushScope(all)`: any of them may show it).
  The media module therefore depends on `ws` by name, as playlists does.
  A resized file identical to another asset's (`ErrContentExists`) leaves
  the asset as it was, measured. A refit never fails a ready asset: errors
  are logged and the image stays as it is, to be tried on the next start
  if it was not measured.
- Players fetch the resized file as a new asset; the old one stays in
  their caches until `Cache.GC` needs the room (least recently used
  first, once the cache is over its limit).

Verified: `TestJPEGOrientation` (both byte orders, bad input),
`TestImageResize` (JPEG and PNG resized, repeat upload of the original
deduplicated), `TestImageThatFits`, `TestImageOrientation` (all eight),
`TestRefit` (resized, fits, conflict, missing file),
`TestImageWithoutFFmpeg`, `service.TestRefitAsset` (version bump and the
new file in the manifest only when the file changes; conflict and
non-images refused), and end to end `TestUploadResizesImages` and
`TestRefitStoredImages` (a pre-existing 3000x2000 image resized to
1620x1080, pushed to a connected fake player, served, the original
deleted).

### Chromebit installer, read-only root

Built: `contrib/void/install-chromebit.sh` and `chromebit.conf.example`,
growing out of the owner's `chromebit-install.sh` (void checkout), whose
partition layout, write probes and package list it keeps.
- **One service definition.** It runs `setup-player.sh` in the target
  chroot; `PLAYOUT_IN_CHROOT=1` enables services in `runsvdir/default`
  and starts nothing.
- **`setup-player.sh` links `supervise` into `/run/runit`** for the
  service and its log, as Void packages do; runsv can't create them on a
  read-only root.
- **Read-only root.** Void's `03-filesystems.sh` remounts `/` read-write
  whatever fstab says, so a last core service (`zz-playout-readonly.sh`)
  remounts it read-only. Another (`04-playout-volatile.sh`) fills the
  `/var/log` and `/var/lib/iwd` tmpfs mounts.
- **A third partition, `/data`,** holds the player cache (it must survive
  a power cut), chrony's drift file and the random seed.
- **`mesa-dri` and `noto-fonts-ttf`** are in `setup-player.sh`'s packages.
  A Chromebit installed without them showed glaze's loading spinner
  forever: no `WebKitWebProcess` ran, the player's log held only
  "player started", and the headend still said "fallback", because that
  status is the Go side's, not proof the shell painted.
- **VT switching** is off in cage unless started with `-s`; `PLAYOUT_VT_SWITCH=1`
  in `player.env` (installer: `VT_SWITCH=1`) turns it on. Off by default,
  as a kiosk's console should be; with no root password hash there is
  nothing to log in with on the other terminals either.
- **Network on the live system:** a default route (or an iwd station that
  is `connected`) means the network is up and iwd is left alone. The
  clock is fixed before the first HTTPS fetch, since the Chromebit has no
  clock battery and a wrong date fails every TLS check; an earlier
  version fetched first, read the failure as "no network" and rewrote the
  live iwd profile. A clock earlier than the script's own mtime counts as
  wrong.
- **Beyond the owner's script:** `NameResolvingService=resolvconf` for
  IWD with `resolv.conf` in `/run`; chrony (no clock battery); SSH host
  keys made at install; root has no password unless a hash is given;
  `--make-rslave` before unmounting the target.

Verified: shellcheck; every package is in the armv7l repository index;
the installer run with every system command stubbed (partition
arithmetic, fstab, IWD profile naming and escaping); `setup-player.sh`
twice in chroot mode with paths rewritten.

Not verified: **nothing has run on a Chromebit.** To check on the first
install: it boots; `findmnt /` says `ro`; Wi-Fi and DNS; the clock;
the player plays and resumes after a power cut; what in the logs fails
to write.

### Display provisioning token

Built: `POST /api/provision`, a provisioning token made on the Displays
page, **Allow re-provisioning** on a display, and
`PLAYOUT_PROVISION_TOKEN` in the Chromebit installer.
- The token is the framework's own (identity `provisioner`, grant
  `DISPLAYS:PROVISION`, never expires). The username is refused on Users.
- Owner's choices: new displays are enabled at once; an existing one is
  re-issued if never connected or marked. A disabled one is refused.
- The mark is cleared when used, so an install that fails after
  provisioning a previously connected display needs it ticked again. The
  installer provisions after downloads and confirmation, before erasing.
- No CSRF change: the framework skips the check for a verified bearer
  token.

Verified: `make all`; `TestProvisioning`. Not verified: the installer's
`curl` step on a Chromebit.

