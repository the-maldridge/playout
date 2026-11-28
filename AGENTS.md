# Instructions for coding agents

This repository is **playout**, a digital signage system. A **controller** (a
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
make all                                # fmt, vet, build, test, player-nocgo
make run-controller                     # dev run: PLAYOUT_DEBUG=true, data in ./data
```

`CGO_ENABLED=1` is required for controller builds and tests (SQLite). A
controller test run without it fails for reasons unrelated to your change.

First dev run needs an admin:
`PLAYOUT_BOOTSTRAP_IDENTITY=admin PLAYOUT_BOOTSTRAP_PASSWORD=... make run-controller`.

## Module graph

One Go module, `github.com/the-maldridge/playout`.

- `cmd/controller` → `internal/controller` (webapp, gorm, sqlite, bulma theme).
- `cmd/player`, `cmd/fakeplayer` → `internal/player`, `internal/proto`. **CGo-free.**
- `internal/proto`: wire types, envelope, `Position()`. **Standard library only.**
- `internal/controller/{service,hub,media}`: logic with no HTTP; `hub` and
  `media` import no framework packages.
- `internal/controller/modules/*`: webapp modules (displays, media, playlists,
  control, ws).

External: `github.com/the-maldridge/webapp` (published release; see `go.mod`),
`github.com/the-maldridge/webapp-bulma` (theme), `github.com/coder/websocket`,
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
| Phase 7: player shell + window (standalone) | DESIGN §6.4–6.7; `go doc github.com/crgimenes/glaze` and its `core` package |
| Phase 8: player ↔ controller | DESIGN §6.2, §6.3 |
| Phase 9: takeover and blank end to end | DESIGN §6.5, Phase 9 |
| Phase 10: hardening, docs, packaging | DESIGN Phase 10 |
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
  `Version`) is a no-op.
- **`State.Version` is the global change counter** (Meta row, incremented in
  the same transaction as any Scope write), never a per-scope value.
- **Playlist `EpochMS` is stored with the scope** when triggered and is never
  recomputed on read.
- **Never reload the shell to switch modes**, except full-navigation takeover.
- **Admin routes guard on `auth.CoreAdmin()`.** Display routes guard on the
  displays module's `DISPLAYS:PLAY` and derive the display ID from the
  authenticated identity (`display-<slug>`), never from a parameter.
- Identities are trimmed and lower-cased. Display IDs are stored lower case.
- Never disable CSRF. Forms render `{{ csrfInput }}`.
- Logic with no HTTP (service, hub, media) stays framework-free and
  unit-tested directly.

## Don'ts

- No npm, no JS build step, no frontend framework. Admin pages are
  server-rendered pongo2 through the Bulma theme. No inline `<script>` in
  templates.
- Don't guess webapp or glaze APIs: `go doc` and the source win over
  `DESIGN.md`. Record differences in `NOTES.md`.
- Don't add a `go.work` pointing at sibling checkouts. It would test against
  unreleased framework code.
- Don't push or tag unless asked.

## Definition of done (each phase)

`gofmt -l .` prints nothing; `make vet`, `make test`, and `make player-nocgo`
pass. Append a `## Phase log` entry to `NOTES.md` (built, verified,
deviations). Commit as `phaseN: <summary>`.
