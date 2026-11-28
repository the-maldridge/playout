# playout

Digital signage. A **controller** (a web application) decides what every
screen shows; **players** (one per screen) show it, in sync, from a local
cache.

- Playlists of images and videos, played in step across screens.
- Web pages, framed or (for sites that refuse framing) by full navigation.
- Blank screens, a fallback graphic, and per-display or per-group
  overrides that end cleanly back to the slideshow.
- Players keep playing what they last had when the controller or the
  network is down, and after a power cut.

This document covers building, installing, and running both. `DESIGN.md`
is the design, `NOTES.md` the decisions and findings behind it.

## Building

You need Go 1.27.1 or later and, for the controller, a C compiler (the
controller links SQLite through CGo).

`go.mod` requires the published framework releases (webapp v0.0.3,
webapp-bulma v0.0.4), so a plain clone builds:

```sh
git clone https://github.com/the-maldridge/playout
cd playout
```

To work on the framework alongside playout, clone webapp, webapp-bulma,
and authware beside it and run `go work init . ../webapp ../webapp-bulma
../authware`; the workspace then builds against those checkouts.

```sh
make build-controller   # bin/controller, for this machine
make build-player-all   # bin/player-linux-amd64, bin/player-linux-arm64
make all                # format check, vet, build, tests, CGo check
```

The player has no CGo, so it cross-compiles for any Linux display host from
any machine. It is still dynamically linked: it loads WebKitGTK at run time.

## Controller host

### Packages

- `ffmpeg` (with `ffprobe`), to probe and transcode uploaded video. It is
  looked up on `PATH` when a video is uploaded; images need nothing.
  Debian/Ubuntu: `apt install ffmpeg`. Void: `xbps-install ffmpeg6`.

### Configuration

Everything is set in the environment.

| Variable | Default | Meaning |
| --- | --- | --- |
| `PLAYOUT_ADDR` | `:8080` | Listen address. |
| `PLAYOUT_DATA_DIR` | `./data` | Database, media store, and scratch space. Give it room for every uploaded file, plus a transcode's worth. |
| `PLAYOUT_DB` | `$PLAYOUT_DATA_DIR/playout.db` | SQLite file. |
| `PLAYOUT_PRODUCTION` | `false` | Hardening: refuses to start without a session key, generic error pages, secure cookies. Set it in any real deployment. |
| `AUTHWARE_SESSION_KEY` | generated per run | Encrypts sign-in cookies; at least 32 bytes (`openssl rand -hex 32`). Without it every restart signs everyone out. Not prefixed. |
| `AUTHWARE_SESSION_LIFETIME` | `1h` | How long an admin stays signed in. |
| `PLAYOUT_COOKIE_SECURE` | `true` (unless debug) | Cookies only over HTTPS. Leave it on and put the controller behind TLS (below). |
| `PLAYOUT_DEBUG` | `false` | Development only: detailed errors, cookies over plain HTTP. |
| `PLAYOUT_MAX_UPLOAD_BYTES` | `1073741824` | Largest media upload request (1 GiB). Every other request is limited to 1 MiB. |
| `PLAYOUT_FFMPEG`, `PLAYOUT_FFPROBE` | from `PATH` | Paths to the binaries. |
| `PLAYOUT_BOOTSTRAP_IDENTITY`, `PLAYOUT_BOOTSTRAP_PASSWORD` | unset | Create this administrator at startup if it does not exist. Set both for the first start, then remove them. |
| `PLAYOUT_TRUSTED_PROXY_CIDRS`, `PLAYOUT_CLIENT_IP_HEADER`, `PLAYOUT_TRUSTED_PROXY_COUNT` | unset | Which proxies to believe about client addresses (for logs). See `go doc github.com/the-maldridge/webapp Config`. |

Uploads are streamed into `$PLAYOUT_DATA_DIR/media`, never spooled to
`/tmp`.

### TLS

The controller speaks plain HTTP; put a TLS proxy in front of it. Players
use a WebSocket at `/ws/display`, so the proxy must pass WebSocket
upgrades. Caddy does by default:

```
signage.example.org {
	reverse_proxy 127.0.0.1:8080
}
```

With nginx, add `proxy_http_version 1.1;`, `proxy_set_header Upgrade
$http_upgrade;`, and `proxy_set_header Connection "upgrade";` to the
location, and raise `client_max_body_size` for uploads.

### systemd

`/etc/playout/controller.env` (mode 0600, owned by root):

```sh
PLAYOUT_ADDR=127.0.0.1:8080
PLAYOUT_DATA_DIR=/var/lib/playout
PLAYOUT_PRODUCTION=true
AUTHWARE_SESSION_KEY=<output of: openssl rand -hex 32>
# First start only; remove after signing in:
PLAYOUT_BOOTSTRAP_IDENTITY=admin
PLAYOUT_BOOTSTRAP_PASSWORD=<a strong password>
```

`/etc/systemd/system/playout-controller.service`:

```ini
[Unit]
Description=playout controller
After=network-online.target
Wants=network-online.target

[Service]
EnvironmentFile=/etc/playout/controller.env
ExecStart=/usr/local/bin/playout-controller
DynamicUser=yes
StateDirectory=playout
WorkingDirectory=/var/lib/playout
Restart=on-failure
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes

[Install]
WantedBy=multi-user.target
```

```sh
install -m 0755 bin/controller /usr/local/bin/playout-controller
systemctl daemon-reload
systemctl enable --now playout-controller
```

Sign in at the controller's address with the bootstrap administrator,
then remove the two `BOOTSTRAP` lines and restart.

Create the other operators' accounts on the **Users** page (superuser
only) and tick what each may do:

| Permission | Allows |
| --- | --- |
| Media (`PLAYOUT:MEDIA`) | Uploading and deleting images and videos |
| Playlists (`PLAYOUT:PLAYLIST`) | Building playlists |
| Pages (`PLAYOUT:PAGE`) | Saving web pages |
| Control (`PLAYOUT:CONTROL`) | Setting what targets normally show, and the fallback graphic |
| Override (`PLAYOUT:OVERRIDE`) | Setting and clearing interventions (blank included) on the Override page |
| Displays (`PLAYOUT:DISPLAYS`) | Displays, groups, and display tokens |
| Playout administrator (`PLAYOUT:ADMIN`) | All of the above |
| Superuser (`CORE:ADMIN`) | Everything, including the Users page |

A change applies when the account next signs in.

## Display host

### Packages

- WebKitGTK (the 4.1 API; 4.0 and 6.0 are also found) and GTK.
- GStreamer with plugins for H.264 video and AAC audio, which is what the
  controller transcodes video to.
- `cage`, a kiosk compositor that shows one application full screen. The
  player has no full-screen mode of its own.

Debian/Ubuntu/Raspberry Pi OS:

```sh
apt install libwebkit2gtk-4.1-0 gstreamer1.0-plugins-base gstreamer1.0-plugins-good \
    gstreamer1.0-plugins-bad gstreamer1.0-libav cage
```

Void: `xbps-install libwebkit2gtk41 gst-plugins-base1 gst-plugins-good1
gst-plugins-bad1 gst-libav cage`.

### Adding a display

On the controller: **Displays → Add display**. Give it an ID (for example
`lobby-1`) and groups. The page then shows the display's token once; copy
it. **Edit → Replace token** replaces a lost one and disconnects the
player using the old one.

### Running the player

```sh
PLAYOUT_CONTROLLER=https://signage.example.org \
PLAYOUT_DISPLAY_ID=lobby-1 \
PLAYOUT_DISPLAY_TOKEN=<the token> \
cage -- player
```

| Flag | Environment | Default | Meaning |
| --- | --- | --- | --- |
| `-controller` | `PLAYOUT_CONTROLLER` | | Controller URL, `https://…` (or `http://`, `ws(s)://`). |
| `-id` | `PLAYOUT_DISPLAY_ID` | | The display's ID. |
| `-token` | `PLAYOUT_DISPLAY_TOKEN` | | The display's token. Prefer the environment: flags are visible to every user of the machine. |
| `-cache` | | `~/.cache/playout-player` | Downloaded media and the last state. Keep it on persistent storage: the player resumes from it at boot even with the controller unreachable. |
| `-cache-limit-mb` | | `2048` | Unused media are removed above this size. |
| `-width`, `-height` | | `1280`, `720` | Window size, when not under a kiosk compositor. |
| `-debug` | | off | Debug logging and the WebKit inspector. |
| `-version` | | | Print the version and exit. |
| `-selftest -headless` | | | Check the shell's scheduling in this WebKit, then exit. |

Under `cage` the player fills the screen. Its logs go to standard error.

### systemd (start at boot)

This runs `cage` and the player on the first console, as an unprivileged
user `signage` (`useradd -m signage`), instead of a login prompt.

`/etc/playout/player.env` (mode 0600, owned by `signage`):

```sh
PLAYOUT_CONTROLLER=https://signage.example.org
PLAYOUT_DISPLAY_ID=lobby-1
PLAYOUT_DISPLAY_TOKEN=<the token>
```

`/etc/systemd/system/playout-player.service`:

```ini
[Unit]
Description=playout player (cage kiosk on tty1)
After=systemd-user-sessions.service plymouth-quit-wait.service network-online.target
Wants=network-online.target
Conflicts=getty@tty1.service

[Service]
User=signage
PAMName=login
TTYPath=/dev/tty1
UtmpIdentifier=tty1
UtmpMode=user
StandardInput=tty-fail
StandardOutput=journal
StandardError=journal
EnvironmentFile=/etc/playout/player.env
ExecStart=/usr/bin/cage -d -- /usr/local/bin/playout-player
Restart=always
RestartSec=2

[Install]
WantedBy=graphical.target
```

```sh
install -m 0755 bin/player-linux-arm64 /usr/local/bin/playout-player   # or -amd64
systemctl daemon-reload
systemctl disable getty@tty1.service
systemctl enable --now playout-player
systemctl set-default graphical.target
```

The display appears as online on the controller's Displays page within a
few seconds. A display that is connected but has sent no status for 20 s
is shown as offline, as it may be stuck. Each display also shows what it
is showing, its pending downloads, and its last error.

## Operating

- **Pages** holds the web pages displays can show, each a name and a URL.
  Editing one changes it on every display showing it.
- **Control** sets what a display or group shows: a playlist, a saved
  page, or blank, as its content or as an override (an intervention) on
  top of it. **Clear layer** ends an override; the content comes back at
  the point its schedule has reached.
- A page that refuses to be framed (most sites with a login) needs **The
  page blocks embedding; use full navigation** ticked on the page. The
  players check a page before showing it and fall back if it cannot be
  shown.
- If an override cannot be shown, the display stays on its content; if
  content cannot be shown, the fallback graphic. Displays retry after
  30 s, backing off to 5 min, and the Displays page says why.
