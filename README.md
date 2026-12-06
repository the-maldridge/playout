# Playout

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

To work on the framework alongside Playout, clone webapp, webapp-bulma,
and authware beside it and run `go work init . ../webapp ../webapp-bulma
../authware`; the workspace then builds against those checkouts.

```sh
make build-controller   # bin/controller, for this machine
make build-player-all   # bin/player-linux-{amd64,arm64,armv7}
make all                # format check, vet, build, tests, CGo check
```

The player has no CGo, so it cross-compiles for any Linux display host from
any machine. It is still dynamically linked: it loads WebKitGTK at run time.

## Controller host

### Packages

- `ffmpeg` (with `ffprobe`), to transcode uploaded video and to resize
  uploaded images to fit 1920x1080. It is looked up on `PATH` when an
  upload is processed. Without it, video uploads fail and images are
  stored full size, which slow display hosts draw slowly.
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
playout.example.org {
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
Description=Playout controller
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

### Requirements

- **glibc.** The player loads WebKit without CGo, through a library that
  asks for glibc by name (`libc.so.6`, `libdl.so.2`). It does not start
  on musl (Alpine, Void's musl images).
- **Architecture.**
  - amd64 and arm64 are built by `make build-player-all` and tested.
  - 32-bit ARM (armv7, hard-float) is built by `make build-player-all` as
    `bin/player-linux-armv7`, and runs on an Asus Chromebit (RK3288) under
    Void's armv7l glibc. The loader it asks for (`/lib/ld-linux.so.3`)
    exists there as a link to `ld-linux-armhf.so.3`; other distributions
    may lack that link.

### Packages

- WebKitGTK (the 4.1 API; 4.0 and 6.0 are also found) and GTK.
- `glib-networking`, WebKit's TLS support. Without it no `https://` page
  loads. Void's WebKit package doesn't depend on it.
- GStreamer with plugins for H.264 video and AAC audio, which is what the
  controller transcodes video to.
- `cage`, a kiosk compositor that shows one application full screen. The
  player has no full-screen mode of its own.
- Mesa's DRI drivers (`mesa-dri` on Void), for the GPU. Without them
  `cage` and WebKit cannot render, and the player sits on glaze's
  loading spinner.
- At least one font (`noto-fonts-ttf` on Void), which a minimal install
  lacks and web pages need.

Debian/Ubuntu/Raspberry Pi OS:

```sh
apt install libwebkit2gtk-4.1-0 glib-networking gstreamer1.0-plugins-base gstreamer1.0-plugins-good \
    gstreamer1.0-plugins-bad gstreamer1.0-libav cage
```

Void: `xbps-install libwebkit2gtk41 glib-networking gst-plugins-base1 gst-plugins-good1
gst-plugins-bad1 gst-libav mesa-dri noto-fonts-ttf cage`.

### Adding a display

On the controller: **Displays → Add display**. Give it an ID (for example
`lobby-1`) and groups. The page then shows the display's token once; copy
it. **Edit → Replace token** replaces a lost one and disconnects the
player using the old one.

### Provisioning from an installer

**Displays → Create token** under *Provisioning token* makes one
long-lived token that can only provision displays. An installer sends it
to the controller and gets a display token back:

```sh
curl -H "Authorization: Bearer $PROVISION_TOKEN" \
    -d '{"display_id":"lobby-1","name":"Lobby"}' \
    https://playout.example.org/api/provision
# {"display_id":"lobby-1","token":"…"}
```

A new ID is added at once, enabled and in no group. An existing display
gets a new token (the old one stops working) only if it is enabled and
has never connected, or **Allow re-provisioning** is ticked on its edit
page; the tick is used up by one request. Otherwise the answer is 409.
Use it over TLS only, and revoke the token if a copy is lost.

### Running the player

```sh
PLAYOUT_CONTROLLER=https://playout.example.org \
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
user `playout` (`useradd -m playout`), instead of a login prompt.

`/etc/playout/player.env` (mode 0600, owned by `playout`):

```sh
PLAYOUT_CONTROLLER=https://playout.example.org
PLAYOUT_DISPLAY_ID=lobby-1
PLAYOUT_DISPLAY_TOKEN=<the token>
```

`/etc/systemd/system/playout-player.service`:

```ini
[Unit]
Description=Playout player (cage kiosk on tty1)
After=systemd-user-sessions.service plymouth-quit-wait.service network-online.target
Wants=network-online.target
Conflicts=getty@tty1.service

[Service]
User=playout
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

### Void Linux (runit, start at boot)

Void has no systemd. On a glibc install, `contrib/void/setup-player.sh`
sets the display host up as root:

```sh
PLAYOUT_CONTROLLER=http://controller.lan:8080 PLAYOUT_DISPLAY_ID=lobby-1 \
    ./setup-player.sh player-linux-arm64      # or -amd64, -armv7
```

It asks for any value not given, the token without echo. Then it:
- installs WebKitGTK, `glib-networking`, GStreamer, `mesa-dri`, Noto fonts, `cage`, `seatd` and `socklog-void`;
- creates the system user `_playout` (home `/var/lib/playout-player`,
  where the cache lives);
- installs the player as `/usr/local/bin/playout-player` and checks that
  it runs (`-version`);
- writes `/etc/playout/player.env` (mode 0600, owned by `_playout`);
- writes the runit service `/etc/sv/playout` and its log service;
- enables `seatd`, the log services and `playout`, and removes the login
  prompt on tty1.

The service runs `cage`, and the player inside it, as `_playout`.
`seatd` gives `cage` the screen and input devices without a login
session.

Running the script again is safe. It updates the player and the service.
It rewrites `player.env` only when all three values are given.

Notes:

- **Groups.** `chpst` drops every supplementary group it is not given, so
  the run script lists them. Adding `_playout` to them in `/etc/group` is
  not enough.
  - `_seatd` may use seatd's socket.
  - `video` is needed because Mesa (EGL) opens the `/dev/dri` devices
    itself, not through seatd. Without it, `cage` fails to initialize
    EGL with "permission denied".
- **elogind.** The run script sets `LIBSEAT_BACKEND=seatd`, so `cage`
  stays on seatd even on a machine that also runs elogind. elogind's
  backend needs a login session, which a service does not have.
- **Extra settings.** `player.env` is sourced by the run script, and every
  variable in it reaches `cage` and the player. Quote values the shell
  way.
- **GPU driver crashes.** If `cage` dies with a segmentation fault and
  `eglinfo -B` (from `mesa-demos`) crashes too, the fault is in the
  machine's Mesa driver. Add `WLR_RENDERER=pixman` to `player.env` so
  `cage` renders on the CPU. WebKit uses EGL as well, so check that
  `LIBGL_ALWAYS_SOFTWARE=1 eglinfo -B` runs; if it does, add
  `LIBGL_ALWAYS_SOFTWARE=1` too. Both are slower, noticeably so for video.
- **Restarts.** runit restarts the player whenever it exits. The service
  doesn't wait for the network; the player shows its cached state and
  retries the controller until it connects.
- **Logs.** `svlogtail daemon | grep playout` follows the log; it never
  exits, so don't pipe it into `tail` or a file. To search what is
  already logged, read socklog's file:
  `grep -h playout /var/log/socklog/daemon/current | tail -50`.
- **Changes.** After editing `player.env`, run `sv restart playout`.

The display appears as online on the controller's Displays page within a
few seconds. A display that is connected but has sent no status for 20 s
is shown as offline, as it may be stuck. Each display also shows what it
is showing, its pending downloads, and its last error.

### Asus Chromebit (Void, read-only root)

`contrib/void/install-chromebit.sh` installs a Chromebit (veyron-mickey)
from Void boot media in one step: Void armv7l glibc, the player service
(through `setup-player.sh`), and the Wi-Fi network for IWD. **It erases
the eMMC, ChromeOS included.**

1. Boot Void on the Chromebit from USB (developer mode, Ctrl+U).
2. Copy all of `contrib/void` to it, and copy `chromebit.conf.example`
   to `chromebit.conf` there. Fill in the controller, its provisioning
   token (or a display's ID and token), the Wi-Fi network, and an SSH
   public key.
3. As root: `./install-chromebit.sh` (`-n` first shows the plan and
   changes nothing).

It asks for any missing required setting, and for the device name before
erasing. With a complete file and `ASSUME_YES=1` (or `-y`) it asks
nothing.

With `PLAYOUT_PROVISION_TOKEN`, one file serves every device: each becomes
the display `cb-<wlan MAC>` unless told otherwise. Reinstalling one that
has connected needs **Allow re-provisioning** first, and again if that
install fails after provisioning. Without a provisioning token, per-device
IDs and tokens can go in `chromebit.d/<wlan MAC without colons>.conf`.

The player binary comes from the latest GitHub release, checked against
its `SHA256SUMS`, unless `player-linux-armv7` is beside the script or
`PLAYER_BINARY` names one. Without a network, the live system joins the
configured Wi-Fi.

The installed system:

| Path | Where | Survives reboot |
| --- | --- | --- |
| `/` | eMMC partition 2, read-only | yes |
| `/var/lib/playout-player` (media cache), clock drift, random seed | eMMC partition 3 (`/data`) | yes |
| `/var/log`, `/tmp`, `/var/tmp`, `/var/lib/iwd` | RAM | no |

- **Logs are lost at reboot.** `svlogtail` works as above.
- **Changes:** log in over SSH as root, run `root-rw`, make the change,
  then `root-ro` or reboot. That covers `xbps-install -Su`, editing
  `/etc/playout/player.env`, and re-running the player setup
  (`playout-setup <binary>`, to update the player).
- **Wi-Fi:** the profile is in `/etc/playout/iwd`, copied into
  `/var/lib/iwd` at each boot. Change it there; what `iwctl` saves is
  forgotten at reboot.
- **Staying writable:** create `/etc/playout/stay-rw`.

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
