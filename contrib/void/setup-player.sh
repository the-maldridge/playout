#!/bin/sh
# setup-player.sh: set up a Void Linux (glibc) display host for Playout.
#
# Installs the packages, creates the _playout system user, installs the
# player, writes /etc/playout/player.env, and creates and enables the
# runit service "playout": cage, through seatd, on the first console.
# It replaces the login prompt on tty1.
#
# Usage, as root:
#
#   PLAYOUT_CONTROLLER=http://controller:8080 PLAYOUT_DISPLAY_ID=lobby-1 \
#       ./setup-player.sh bin/player-linux-armv7
#
# Values not given in the environment are asked for, the token without
# echo. Re-running the script is safe: it updates the binary and service.
# It keeps an existing player.env unless all three values are given.
#
# Any other variable in player.env, such as WLR_RENDERER=pixman, reaches
# cage and the player. PLAYOUT_VT_SWITCH=1 there lets Ctrl+Alt+F2 (and so
# on) leave the player for a login prompt; cage forbids that by default.
# Give PLAYOUT_VT_SWITCH in the environment to have it written to player.env.
#
# PLAYOUT_IN_CHROOT=1 is for installing into a system that is not running,
# from a chroot (install-chromebit.sh does): services are enabled for the
# next boot and nothing is started.

set -eu

SVC=playout
USER_NAME=_playout
HOME_DIR=/var/lib/playout-player
BIN=/usr/local/bin/playout-player
ENV_DIR=/etc/playout
ENV_FILE=$ENV_DIR/player.env
SV_DIR=/etc/sv/$SVC
if [ "${PLAYOUT_IN_CHROOT:-0}" = 1 ]; then
	ENABLED=/etc/runit/runsvdir/default
else
	ENABLED=/var/service
fi

die() { echo "setup-player: $*" >&2; exit 1; }
say() { echo "setup-player: $*"; }

[ "$(id -u)" -eq 0 ] || die "run as root"
[ $# -eq 1 ] || die "usage: $0 <player binary>"
PLAYER=$1
[ -f "$PLAYER" ] || die "$PLAYER: no such file"
command -v xbps-install >/dev/null || die "this script is for Void Linux"
# The player loads WebKit through glibc by name; it does not start on musl.
if ls /lib/ld-musl-* >/dev/null 2>&1; then
	die "this is a musl system; the player needs glibc"
fi

# ask VAR PROMPT [silent]: set VAR from the terminal if it is empty.
ask() {
	eval "cur=\${$1:-}"
	[ -n "$cur" ] && return 0
	[ -t 0 ] || return 0
	printf '%s: ' "$2"
	# shellcheck disable=SC2034 # val is read through eval
	if [ "${3:-}" = silent ]; then
		stty -echo
		read -r val || true
		stty echo
		echo
	else
		read -r val || true
	fi
	eval "$1=\$val"
}

# quote VALUE: VALUE in single quotes, safe to source.
quote() { printf "'%s'" "$(printf '%s' "$1" | sed "s/'/'\\\\''/g")"; }

if [ ! -f "$ENV_FILE" ] || [ -n "${PLAYOUT_CONTROLLER:-}${PLAYOUT_DISPLAY_ID:-}${PLAYOUT_DISPLAY_TOKEN:-}" ]; then
	ask PLAYOUT_CONTROLLER "Controller URL (http://… or https://…)"
	ask PLAYOUT_DISPLAY_ID "Display ID"
	ask PLAYOUT_DISPLAY_TOKEN "Display token" silent
	[ -n "${PLAYOUT_CONTROLLER:-}" ] && [ -n "${PLAYOUT_DISPLAY_ID:-}" ] && [ -n "${PLAYOUT_DISPLAY_TOKEN:-}" ] ||
		die "PLAYOUT_CONTROLLER, PLAYOUT_DISPLAY_ID, and PLAYOUT_DISPLAY_TOKEN are all needed"
	WRITE_ENV=1
else
	WRITE_ENV=0
fi

say "installing packages"
xbps-install -Sy libwebkit2gtk41 glib-networking gst-plugins-base1 gst-plugins-good1 \
	gst-plugins-bad1 gst-libav mesa-dri noto-fonts-ttf cage seatd socklog-void

if ! id "$USER_NAME" >/dev/null 2>&1; then
	say "creating system user $USER_NAME"
	useradd -r -m -d "$HOME_DIR" -s /sbin/nologin -c "Playout player" "$USER_NAME"
fi
install -d -m 0750 -o "$USER_NAME" -g "$USER_NAME" "$HOME_DIR"

say "installing the player as $BIN"
install -m 0755 "$PLAYER" "$BIN"
# A binary for another architecture, or one the loader can't start, fails here.
"$BIN" -version || die "$BIN does not run on this machine (wrong architecture?)"

install -d -m 0755 "$ENV_DIR"
if [ "$WRITE_ENV" = 1 ]; then
	say "writing $ENV_FILE"
	umask 077
	{
		echo "PLAYOUT_CONTROLLER=$(quote "$PLAYOUT_CONTROLLER")"
		echo "PLAYOUT_DISPLAY_ID=$(quote "$PLAYOUT_DISPLAY_ID")"
		echo "PLAYOUT_DISPLAY_TOKEN=$(quote "$PLAYOUT_DISPLAY_TOKEN")"
		[ -z "${PLAYOUT_VT_SWITCH:-}" ] || echo "PLAYOUT_VT_SWITCH=$(quote "$PLAYOUT_VT_SWITCH")"
	} >"$ENV_FILE.new"
	umask 022
	mv "$ENV_FILE.new" "$ENV_FILE"
else
	say "keeping $ENV_FILE"
fi
chown "$USER_NAME:$USER_NAME" "$ENV_FILE"
chmod 0600 "$ENV_FILE"

say "writing $SV_DIR"
install -d -m 0755 "$SV_DIR" "$SV_DIR/log"
cat >"$SV_DIR/run.new" <<EOF
#!/bin/sh
# Playout player: cage on the first console, through seatd.
# Written by contrib/void/setup-player.sh.
exec 2>&1
sv check seatd >/dev/null || exit 1
# Keep cage on seatd even where elogind also runs (it needs a session).
export LIBSEAT_BACKEND=seatd
# Nothing else creates the runtime directory, and cage needs it.
export XDG_RUNTIME_DIR=/run/user/\$(id -u $USER_NAME)
install -d -m 0700 -o $USER_NAME -g $USER_NAME "\$XDG_RUNTIME_DIR"
export HOME=$HOME_DIR
set -a
. $ENV_FILE
set +a
# cage -s allows switching to the other virtual terminals.
CAGE_ARGS=-d
[ "\${PLAYOUT_VT_SWITCH:-0}" = 1 ] && CAGE_ARGS="-d -s"
# chpst drops unlisted groups: _seatd for seatd's socket, video because
# Mesa opens /dev/dri itself.
exec chpst -u $USER_NAME:$USER_NAME:_seatd:video cage \$CAGE_ARGS -- $BIN
EOF
cat >"$SV_DIR/log/run.new" <<EOF
#!/bin/sh
exec vlogger -t $SVC -p daemon
EOF
chmod 0755 "$SV_DIR/run.new" "$SV_DIR/log/run.new"
mv "$SV_DIR/run.new" "$SV_DIR/run"
mv "$SV_DIR/log/run.new" "$SV_DIR/log/run"
# As Void's packages do, keep runsv's state in /run: / may be read-only.
for d in "$SV_DIR:$SVC" "$SV_DIR/log:$SVC-log"; do
	link=${d%:*}/supervise
	[ -e "$link" ] || [ -L "$link" ] || ln -s "/run/runit/supervise.${d#*:}" "$link"
done

say "enabling services"
for s in seatd socklog-unix nanoklogd; do
	[ -e "$ENABLED/$s" ] || [ -L "$ENABLED/$s" ] || ln -s "/etc/sv/$s" "$ENABLED/"
done
if [ -L "$ENABLED/agetty-tty1" ] || [ -e "$ENABLED/agetty-tty1" ]; then
	say "disabling the login prompt on tty1"
	rm "$ENABLED/agetty-tty1"
fi
if [ -L "$ENABLED/$SVC" ] || [ -e "$ENABLED/$SVC" ]; then
	[ "$ENABLED" != /var/service ] || sv restart "$SVC"
else
	ln -s "$SV_DIR" "$ENABLED/"
fi

say "done. Logs: svlogtail daemon | grep $SVC"
