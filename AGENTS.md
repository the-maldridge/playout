# Instructions for coding agents

This repository is **Playout**, a digital signage system. A **controller** (a
server-rendered webapp application) drives any number of **players** (CGo-free
Go programs that show a full-screen glaze WebView). `DESIGN.md` is the build
spec, worked through in phases. `NOTES.md` records framework findings,
deviations from the spec, and a log per phase. Read the relevant phase in
`DESIGN.md` §7 and the findings in `NOTES.md` before starting work.

## Commands

```bash
gofmt -l .                              # must print nothing
make vet                                # go vet ./... (CGO_ENABLED=1)
make test                               # CGO_ENABLED=1 go test -count=1 ./...
make player-nocgo                       # CGO-free player build + forbidden-deps check
make build-player-all                   # bin/player-linux-{amd64,arm64}
make build-controller                   # bin/controller for this host
make all                                # fmt, vet, build, test, player-nocgo
make run-controller                     # dev run: PLAYOUT_DEBUG=true, data in ./data
```

`CGO_ENABLED=1` is required for controller builds and tests (SQLite). A
controller test run without it fails for reasons unrelated to your change.

First dev run needs an admin:
`PLAYOUT_BOOTSTRAP_IDENTITY=admin PLAYOUT_BOOTSTRAP_PASSWORD=... make run-controller`.

## Branches

`master` is the golden branch. Do feature work on a feature branch cut from
`master`, named for the work (`phase1-proto`, `display-tokens`), and merge it
back when the phase's definition of done passes. Don't commit, push, or merge
without being asked; feature work never goes directly to `master`.

History is linear. **Every merge into `master` is a strict fast-forward**:
`git merge --ff-only <branch>`, never a merge commit. If `master` has moved
since the branch was cut, rebase the branch onto `master` first
(`git rebase master`), re-run `make all` on the rebased branch, then
fast-forward. If `--ff-only` refuses, rebase. Never fall back to a merge
commit.

## Workspace: framework developed in tandem

The framework is developed alongside this application. `go.mod` requires
published releases (webapp v0.0.3, webapp-bulma v0.0.4, authware v0.1.7),
but work happens in a **gitignored `go.work`** that resolves the framework
from the owner's sibling checkouts, so a framework change can be used here
before it is released:

```
go 1.27.1

use (
	.
	../authware
	../webapp
	../webapp-bulma
)
```

Create it with `go work init . ../webapp ../webapp-bulma ../authware` if it is
missing. Consequences:

- While `go.work` exists, `go.mod`'s `require` versions are overridden.
  Builds and tests run against whatever those checkouts have checked out, so
  look at their state (`git -C ../webapp log -1`) when something changes
  unexpectedly.
- **Never commit `go.work` or `go.work.sum`.** They name directories that exist
  only on this machine. `.gitignore` covers both.
- `GOWORK=off go build ./...` resolves the published releases instead, and
  passes today; keep it passing on `master`. Once Playout uses an
  unreleased framework API, that build fails until the framework is tagged.
  When it is, bump `go.mod` (`go get
  github.com/the-maldridge/webapp@vX.Y.Z`) so a clone without the siblings
  builds again.
- If a framework change is needed, it is made and committed in the framework's
  own repository, following that repository's `AGENTS.md`, not worked around
  here. Ask before editing a sibling repository.

## Module graph

One Go module, `github.com/the-maldridge/playout`.

- `cmd/controller` → `internal/controller` (webapp, gorm, sqlite, bulma theme).
- `cmd/player` → `internal/player`; `cmd/fakeplayer` → `internal/fakeplayer`
  (importable, so tests run fake players in-process). Both use
  `internal/proto`. **CGo-free.**
- `internal/proto`: wire types, envelope, `Position()`, close codes.
  **Standard library only.**
- `internal/controller/{service,hub,media}`: logic with no HTTP; `hub` and
  `media` import no framework packages.
- `internal/controller/perms`: the `PLAYOUT:*` grants and `AnyOf`.
- `internal/controller/modules/*`: webapp modules (state, displays, ws, media,
  playlists, pages, control, users). `ws` owns the one hub (`*ws.Live`). A module that
  needs it depends on `"ws"` by name and asserts an interface it declares,
  because `ws` imports `displays`; don't import `modules/ws` from a module
  it depends on.

`contrib/void/setup-player.sh` sets up a Void (glibc) display host: the
runit service `playout`, user `_playout`. Keep it `shellcheck -s sh`
clean, and keep the README's Void section in step with it.
`contrib/void/install-chromebit.sh` installs a Chromebit from boot media
with a read-only root, and runs `setup-player.sh` in a chroot
(`PLAYOUT_IN_CHROOT=1`). Same rules: shellcheck clean, README in step.
Anything the player or a service writes at run time needs a place in its
fstab.

External: `github.com/the-maldridge/webapp` and `github.com/the-maldridge/authware`
(local checkouts through `go.work`; see "Workspace" above),
`github.com/the-maldridge/webapp-bulma` (theme, also local), `github.com/coder/websocket`,
`github.com/crgimenes/glaze`. Anything else needs a reason written in `NOTES.md`.

## Task index

| Task | Start here |
| --- | --- |
| Phase 0: scaffold, framework findings | DESIGN §7 Phase 0; NOTES "Framework findings" |
| Phase 1: `internal/proto`, `Position` | DESIGN §4 |
| Phase 2: models, state service | DESIGN §5.2, §5.3; NOTES findings 1–2 |
| Phase 3: admin auth, displays, tokens | DESIGN Phase 3; NOTES findings 5–6 |
| Phase 4: hub, `/ws/display`, fakeplayer | DESIGN §5.4; NOTES finding 7 |
| Phase 5: media ingest, playlists | DESIGN §5.5, §5.6; NOTES findings 4, 7, 8 |
| Phase 6: control page | DESIGN §5.6, Phase 6 |
| Permissions, Users page | NOTES "Permissions split"; `internal/controller/perms` |
| Phase 7: player shell + window (standalone) | DESIGN §6.4–6.7; `go doc github.com/crgimenes/glaze` and its `core` package; NOTES finding 13 |
| Phase 8: player ↔ controller | DESIGN §6.2, §6.3; NOTES finding 13, Phase 7 deviations (scenes, no shell version check) |
| Phase 9: takeover and blank end to end | DESIGN §6.5, Phase 9; NOTES failure rules, page checks, full navigation |
| Phase 10: hardening, docs, packaging | DESIGN Phase 10 |
| Saved pages; pages in playlists (future) | NOTES "Pages are saved", "Future work" |
| Any webapp API question | `go doc github.com/the-maldridge/webapp/...` and the package `example_test.go` files; NOTES findings |

## Invariants

- **CGo boundary.** The player and fakeplayer build with `CGO_ENABLED=0` and
  never import webapp, gorm, or sqlite. `make player-nocgo` enforces it. Shared
  code goes in `internal/proto`, stdlib only.
- **`NoBridge: true` always** in glaze. Go-to-page is `Eval` via `Dispatch`.
  Page-to-Go is `fetch()` to the player's loopback server, under a per-run
  token path.
- **Level-triggered state.** Players receive the full effective state and
  apply it idempotently. A state deep-equal to the current one (ignoring
  `Version`) is a no-op. After a state change, push to the affected displays
  (`ws.Live.PushScope`, `Push`, or `Hub().Switch`); the hub resolves the
  state at send time, so never build a state and queue it yourself.
- **Layers: fallback, content, intervention.** Every scope key has a content
  layer (playlist or page, never blank) and an intervention layer (playlist,
  page, or blank). Any intervention that applies to a display beats any
  content; within a layer, display beats most-recent group beats all; with
  neither, the org fallback graphic. An intervention's state carries the
  content it covers (`State.Content`) so the player can drop back to it on
  failure; failed content shows the fallback and retries. Resolution lives
  in `Service.Effective` only.
- **Revoking a display's credentials also closes its socket**
  (`ws.Live.Revoke`). The token is checked only at upgrade.
- **`State.Version` is the global change counter** (Meta row, incremented in
  the same transaction as any Scope write), never a per-scope value.
- **Playlist `EpochMS` is stored with the scope** when triggered and is never
  recomputed on read.
- **Never reload the shell to switch modes**, except full-navigation takeover.
- **glaze threading.** `NewWindow` and `Run` on the main goroutine (locked
  in `cmd/player`'s `init`); everything else through `player.Window`, which
  sends `Eval` and `Navigate` through `Dispatch`. Set `Local` hooks before
  `Serve`.
- **The shell shows the last state it is given**; version ordering is the
  Go player's job, done per connection in `player.Conn`: the first state
  on a new connection is always taken.
- **`player.Conn` reaches the page only through `Screen`** (`SetState`,
  `Prepare`, `Commit`, `SetClock`), so it is tested without a window. A
  state is shown once it passes its check (a playlist's assets cached, a
  page's `CheckPage`, a blank's image within at most `BlankWait`); never
  block the applier on anything else.
- **Failure handling lives in `internal/player/apply.go`**: a state's
  `chain` (intervention, its content, the fallback) is walked from the
  top, the first level that passes is shown, anything lower is reported
  in `status.failed` and retried with backoff. Prepare goes through the
  same chain. The shell never decides what replaces a failed state; it
  posts `failed` and keeps the screen as it is.
- **Full navigation is `Player`'s** (cover, `Page.Navigate`, return to the
  shell URL); `Conn` does not know about it.
- **The player cache** is `<cache>/assets/<sha256>.<ext>`, written only
  by `player.Cache` (`.part`, size and sha256 check, rename). The loopback
  server serves from it; nothing else writes there. States reach the page only as a JSON string literal
  through `JSON.parse` (`callJS`), never as code.
- **Shell changes keep the shared vectors in step**: `position.js` and
  `proto.Position` both pass `internal/player/shell/position_vectors.json`.
  Check the shell with `player -selftest -headless` (WebKit) as well as
  `make test` (Chromium, if installed).
- **Operator routes guard on their `PLAYOUT:*` grant** (`internal/controller/perms`):
  `MEDIA`, `PLAYLIST`, `PAGE`, `CONTROL` (`/control`: content and the
  fallback), `OVERRIDE` (`/override`: interventions), `DISPLAYS` (displays,
  groups, tokens). Each is declared by the module it guards. `PLAYOUT:ADMIN`
  holds them all; `/users/` is `CORE:ADMIN` only. A page shared by
  several grants uses `perms.AnyOf`. The layer a control action changes
  comes from the page, never from a form field. A new operator page gets a
  grant, a row in `perms`, and a line on the Users page (`described`).
- Display routes guard on
  `displays.PermPlay` (`DISPLAYS:PLAY`) **and** call
  `displays.DisplayID(authSvc, r)`, which requires a bearer token and the
  `display-` identity prefix. The guard alone admits administrators, because
  `CORE:ADMIN` satisfies everything. The display ID always comes from the
  authenticated identity, never from a parameter.
- Every feature module depends on the `state` module and gets the one
  `*service.Service` through `state.From(scope)`.
- **Provisioning** (`POST /api/provision`) guards on `DISPLAYS:PROVISION`
  and, like display routes, also requires a bearer token and the
  `provisioner` identity. It may re-token an existing display only through
  `Service.ProvisionDisplay`'s rules.
- Identities are trimmed and lower-cased. Display IDs are stored lower case.
- Never disable CSRF. Forms render `{{ csrfInput }}`.
- **Request bodies are 1 MiB except `POST /media/upload`**, which
  `WebOptions` raises with `webapp.WithRouteBodyLimit`. A new upload route
  gets its own `WithRouteBodyLimit`, never a raised default. Upload forms
  render `{{ csrfInput }}` before the file input: the CSRF check reads
  only the front of a multipart body.
- Logic with no HTTP (service, hub, media) stays framework-free and
  unit-tested directly.

## Don'ts

- No npm, no JS build step, no frontend framework (the player shell
  included: plain ES5-style JS, no inline scripts, CSP `script-src 'self'`). Admin pages are
  server-rendered pongo2 through the Bulma theme. No inline `<script>` in
  templates.
- No `box` or `card` panels in the admin pages. A page is a title, then
  sections headed `<h2 class="subtitle">` and separated by `<hr>`; forms
  and paragraphs take `class="block"` for spacing.
- Don't guess webapp or glaze APIs: `go doc` and the source win over
  `DESIGN.md`. Record differences in `NOTES.md`.
- Don't commit `go.work` or `go.work.sum`.
- Don't commit, push, tag, or merge unless asked.

## Definition of done (each phase)

`gofmt -l .` prints nothing; `make vet`, `make test`, and `make player-nocgo`
pass. Append a `## Phase log` entry to `NOTES.md` (built, verified,
deviations). **Do not commit** unless the owner asks. Leave the work on the
phase's feature branch, uncommitted, and propose a message
(`phaseN: <summary>`). This overrides DESIGN.md §0.1, which says to commit.
