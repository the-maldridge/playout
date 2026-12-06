#!/bin/sh
# install-chromebit.sh: turn an ASUS Chromebit (veyron-mickey) into a
# Playout display, from Void Linux boot media.
#
# THIS ERASES THE INTERNAL eMMC, ChromeOS included.
#
# It installs Void (armv7l glibc), the Playout player service (through
# setup-player.sh, which must be beside this script) and an IWD Wi-Fi
# profile. The installed system runs with a read-only root.
#
# Usage, as root on the Chromebit:
#
#   ./install-chromebit.sh [-n] [-y] [-c config] [disk]
#
#   -n  dry run: check the configuration and show the plan; change nothing
#   -y  don't ask before erasing the disk (also ASSUME_YES=1)
#   -c  configuration file (default: chromebit.conf beside this script)
#
# See chromebit.conf.example for the settings. With a complete
# configuration and -y or ASSUME_YES=1 it asks nothing.
#
# Layout of the disk (default /dev/mmcblk0):
#   p1  ChromeOS kernel partition
#   p2  root, ext4, read-only in service
#   p3  data, ext4: the media cache, clock drift and random seed

set -eu

die() { echo "install-chromebit: ERROR: $*" >&2; exit 1; }
say() { echo "install-chromebit: $*"; }
warn() { echo "install-chromebit: WARNING: $*" >&2; }

HERE=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
DRY=0
YES=0
CONF=$HERE/chromebit.conf
while getopts nyc: opt; do
	case $opt in
	n) DRY=1 ;;
	y) YES=1 ;;
	c) CONF=$OPTARG ;;
	*) die "usage: $0 [-n] [-y] [-c config] [disk]" ;;
	esac
done
shift $((OPTIND - 1))

[ "$(id -u)" -eq 0 ] || die "run as root"
command -v xbps-install >/dev/null || die "boot Void Linux to run this"

# --- Configuration -------------------------------------------------------------

# load FILE: source a settings file.
load() {
	case $1 in */*) f=$1 ;; *) f=./$1 ;; esac
	say "reading $f"
	# shellcheck disable=SC1090
	. "$f"
}

if [ -f "$CONF" ]; then
	load "$CONF"
else
	warn "no configuration at $CONF"
fi
# One boot stick for many devices: chromebit.d/<wlan MAC, no colons>.conf
# overrides the shared settings on that device.
MAC=$(cat /sys/class/net/wlan0/address 2>/dev/null | tr -d : || true)
if [ -n "$MAC" ]; then
	say "this device's Wi-Fi MAC is $MAC"
	dev_conf=$(dirname -- "$CONF")/chromebit.d/$MAC.conf
	[ ! -f "$dev_conf" ] || load "$dev_conf"
fi

DISK=${1:-${DISK:-/dev/mmcblk0}}
[ "${ASSUME_YES:-0}" != 1 ] || YES=1
MIRROR=${MIRROR:-https://repo-default.voidlinux.org/current}
REPOS=${REPOS:-}
KERNEL=${KERNEL:-linux-veyron}
ROOT_MIB=${ROOT_MIB:-5120}
RELEASE=${PLAYOUT_RELEASE:-latest}
RELEASE_URL=${PLAYOUT_RELEASE_URL:-https://github.com/the-maldridge/playout/releases}
# The installed system's; the live system may differ (musl, say).
TARGET_ARCH=armv7l

# ask VAR PROMPT [silent]: fill an empty VAR from the terminal.
ask() {
	eval "cur=\${$1:-}"
	[ -n "$cur" ] && return 0
	[ -t 0 ] || die "$1 is not set (see chromebit.conf.example)"
	printf '%s: ' "$2"
	[ "${3:-}" != silent ] || stty -echo
	read -r val || true
	if [ "${3:-}" = silent ]; then
		stty echo
		echo
	fi
	[ -n "$val" ] || die "$1 is needed"
	eval "$1=\$val"
}

# Everything is asked for before anything is changed.
ask PLAYOUT_CONTROLLER "Controller URL (http://… or https://…)"
if [ -z "${PLAYOUT_DISPLAY_TOKEN:-}" ] && [ -n "${PLAYOUT_PROVISION_TOKEN:-}" ]; then
	# The controller makes the display and its token, further down.
	PROVISION=1
	[ -n "${PLAYOUT_DISPLAY_ID:-}" ] || [ -z "$MAC" ] || PLAYOUT_DISPLAY_ID=cb-$MAC
	ask PLAYOUT_DISPLAY_ID "Display ID"
	case $PLAYOUT_DISPLAY_ID in
	*[!A-Za-z0-9-]*) die "a display ID is letters, digits and hyphens" ;;
	esac
	case $PLAYOUT_CONTROLLER in
	https://* | wss://*) ;;
	*) warn "the controller is not https: both tokens cross the network in the clear" ;;
	esac
else
	PROVISION=0
	ask PLAYOUT_DISPLAY_ID "Display ID"
	ask PLAYOUT_DISPLAY_TOKEN "Display token" silent
fi
if [ -z "${WIFI_PROFILE:-}" ]; then
	ask WIFI_SSID "Wi-Fi network name"
	if [ "${WIFI_OPEN:-0}" != 1 ]; then
		ask WIFI_PASSPHRASE "Wi-Fi passphrase" silent
		len=${#WIFI_PASSPHRASE}
		{ [ "$len" -ge 8 ] && [ "$len" -le 64 ]; } || die "a WPA passphrase is 8 to 63 characters"
	fi
else
	[ -f "$WIFI_PROFILE" ] || die "WIFI_PROFILE $WIFI_PROFILE: no such file"
	case $WIFI_PROFILE in
	*.psk | *.open | *.8021x) ;;
	*) die "WIFI_PROFILE must be named as IWD names it: <network>.psk, .open or .8021x" ;;
	esac
fi

HOSTNAME_=${HOSTNAME_:-$(printf '%s' "$PLAYOUT_DISPLAY_ID" | tr '[:upper:]' '[:lower:]' |
	tr -c 'a-z0-9-' - | cut -c1-63)}
SSH_KEYS=${SSH_AUTHORIZED_KEYS:-}
if [ -n "${SSH_AUTHORIZED_KEYS_FILE:-}" ]; then
	SSH_KEYS=$(cat "$SSH_AUTHORIZED_KEYS_FILE")
fi

SETUP=$HERE/setup-player.sh
[ -f "$SETUP" ] || die "$SETUP is missing; copy all of contrib/void to the boot media"

# --- Safety checks -------------------------------------------------------------

if [ "${FORCE_HARDWARE:-0}" != 1 ]; then
	grep -qa 'google,veyron-mickey' /proc/device-tree/compatible 2>/dev/null ||
		die "this is not a Chromebit (veyron-mickey); set FORCE_HARDWARE=1 to override"
fi
[ -b "$DISK" ] || die "$DISK is not a block device"
case $DISK in
*[0-9]) P=${DISK}p ;;
*) P=$DISK ;;
esac
KPART=${P}1
RPART=${P}2
DPART=${P}3

for src in $(findmnt -rn -o SOURCE); do
	case $src in "$DISK"*) die "$src is mounted; boot from other media and unmount $DISK" ;; esac
done
case $(findmnt -n -o SOURCE /) in "$DISK"*) die "$DISK holds the running system" ;; esac

say "target     $DISK (will be ERASED)"
say "hostname   $HOSTNAME_"
say "controller $PLAYOUT_CONTROLLER, display $PLAYOUT_DISPLAY_ID"
say "Wi-Fi      ${WIFI_PROFILE:-$WIFI_SSID}"
say "root       ${ROOT_MIB} MiB, read-only; the rest is data (the player's cache)"
[ -n "$SSH_KEYS${ROOT_PASSWORD_HASH:-}" ] ||
	warn "no SSH key and no root password hash: you may not be able to log in"
if [ "$DRY" -eq 1 ]; then
	say "dry run: nothing changed"
	exit 0
fi

# --- Wi-Fi profile -------------------------------------------------------------

# wifi_profile DIR: write the IWD network configuration into DIR.
wifi_profile() {
	if [ -n "${WIFI_PROFILE:-}" ]; then
		install -m 0600 "$WIFI_PROFILE" "$1/$(basename -- "$WIFI_PROFILE")"
		return
	fi
	# IWD names the file after the network, in hex if the name has
	# anything but letters, digits, space, - and _.
	case $WIFI_SSID in
	*[!A-Za-z0-9\ _-]*) name="=$(printf '%s' "$WIFI_SSID" | od -An -v -tx1 | tr -d ' \n')" ;;
	*) name=$WIFI_SSID ;;
	esac
	ext=psk
	[ "${WIFI_OPEN:-0}" != 1 ] || ext=open
	# A network this system already joined as hidden stays hidden.
	if [ -z "${WIFI_HIDDEN:-}" ] && grep -qs '^Hidden=true' /var/lib/iwd/"$name".*; then
		say "the live system knows $WIFI_SSID as a hidden network"
		WIFI_HIDDEN=1
	fi
	(
		umask 077
		{
			if [ "$ext" = psk ]; then
				echo '[Security]'
				if [ ${#WIFI_PASSPHRASE} -eq 64 ]; then
					printf 'PreSharedKey=%s\n' "$WIFI_PASSPHRASE"
				else
					# Backslashes and a leading space are escaped.
					printf 'Passphrase=%s\n' "$(printf '%s' "$WIFI_PASSPHRASE" |
						sed -e 's/\\/\\\\/g' -e 's/^ /\\s/')"
				fi
			fi
			if [ "${WIFI_HIDDEN:-0}" = 1 ]; then
				printf '[Settings]\nHidden=true\n'
			fi
		} >"$1/$name.$ext"
	)
}

iwd_main_conf() {
	printf '[General]\nEnableNetworkConfiguration=true\n\n[Network]\nNameResolvingService=resolvconf\n'
}

# --- The live system: network, clock, tools -------------------------------------

WORK=$(mktemp -d /tmp/chromebit.XXXXXX)
MNT=$WORK/root

cleanup() {
	status=$?
	trap - EXIT
	stty echo 2>/dev/null || true
	if mountpoint -q "$MNT" 2>/dev/null; then
		umount -R "$MNT" || warn "could not unmount $MNT"
	fi
	mountpoint -q "$MNT" 2>/dev/null || rm -rf "$WORK"
	exit "$status"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

# The live system's own state is checked before anything is fetched: the
# Chromebit has no clock battery, so until the clock is right every HTTPS
# fetch fails, and that must not be mistaken for having no network.
have_route() { ip route show default 2>/dev/null | grep -q .; }
wifi_connected() { command -v iwctl >/dev/null && iwctl station list 2>/dev/null | grep -qw connected; }
reachable() { xbps-fetch -o "$WORK/probe" "$MIRROR/$TARGET_ARCH-repodata" >"$WORK/probe.log" 2>&1; }

# wait_for COMMAND SECONDS: run COMMAND until it succeeds.
wait_for() {
	n=0
	until "$1"; do
		n=$((n + 1))
		[ "$n" -le "$(($2 / 2))" ] || return 1
		sleep 2
	done
}

if ! have_route; then
	if wifi_connected; then
		say "Wi-Fi is connected; waiting for an address"
	else
		say "no network; bringing up Wi-Fi on the live system"
		command -v iwctl >/dev/null || die "no network, and the boot media has no iwd"
		install -d -m 0700 /var/lib/iwd
		install -d /etc/iwd
		wifi_profile /var/lib/iwd
		[ -e /etc/iwd/main.conf ] || iwd_main_conf >/etc/iwd/main.conf
		for s in dbus iwd; do
			[ -e "/var/service/$s" ] || ln -s "/etc/sv/$s" /var/service/
		done
		sleep 5
		sv restart iwd || true
	fi
	wait_for have_route 90 || die "no default route; Wi-Fi is up but nothing gave it an address (is DHCP running?)"
fi

# Roughly the right time is needed for TLS. A clock earlier than this script
# was written is certainly wrong.
clock_ok() { [ "$(date +%s)" -ge "$(stat -c %Y -- "$0" 2>/dev/null || echo 1767225600)" ]; }
if ! clock_ok; then
	say "the clock is wrong ($(date)); setting it"
	if command -v chronyd >/dev/null; then
		chronyd -q 'pool pool.ntp.org iburst' || true
	fi
	if ! clock_ok && command -v curl >/dev/null; then
		# Plain HTTP: the Date header of any web server will do.
		d=$(curl -sI --max-time 15 http://repo-default.voidlinux.org/ | sed -n 's/^[Dd]ate: *//p' | tr -d '\r')
		[ -z "$d" ] || date -u -s "$d" >/dev/null || true
	fi
	clock_ok || die "the clock is wrong ($(date)); set it with: date -s 'YYYY-MM-DD HH:MM'"
	say "the clock is now $(date)"
fi

wait_for reachable 60 || die "the network is up, but $MIRROR cannot be fetched: $(tail -n 3 "$WORK/probe.log")"

say "installing the tools the installer needs"
set -- vboot-utils e2fsprogs util-linux curl
if ! xbps-install -Sy "$@"; then
	# xbps refuses to install anything while it is itself out of date.
	xbps-install -Syu xbps
	xbps-install -Sy "$@"
fi

# The player is fetched and checked before the disk is touched.
if [ -n "${PLAYER_BINARY:-}" ]; then
	cp -- "$PLAYER_BINARY" "$WORK/player-linux-armv7"
elif [ -f "$HERE/player-linux-armv7" ]; then
	cp "$HERE/player-linux-armv7" "$WORK/"
else
	if [ "$RELEASE" = latest ]; then
		url=$RELEASE_URL/latest/download
	else
		url=$RELEASE_URL/download/$RELEASE
	fi
	say "downloading the player ($RELEASE)"
	(
		cd "$WORK"
		xbps-fetch -o player-linux-armv7 "$url/player-linux-armv7"
		xbps-fetch -o SHA256SUMS "$url/SHA256SUMS"
		grep ' player-linux-armv7$' SHA256SUMS | sha256sum -c -
	) || die "could not download and verify the player"
fi

# --- Partition -----------------------------------------------------------------

# The first part of this eMMC is write-protected by the card (WP_VIOLATION):
# writes below sector 32768 fail. Keep every partition at or above it.
KERN_START=32768 # sectors (16 MiB)
KERN_SIZE=65536  # sectors (32 MiB)
ROOT_START=$((KERN_START + KERN_SIZE))
ROOT_SIZE=$((ROOT_MIB * 2048))
DATA_START=$((ROOT_START + ROOT_SIZE))
GPT_RESERVE=64 # sectors left free for the backup GPT
TOTAL=$(blockdev --getsz "$DISK")
DATA_SIZE=$(((TOTAL - DATA_START - GPT_RESERVE) / 8 * 8))
[ "$DATA_SIZE" -ge 6291456 ] || die "$DISK is too small for a ${ROOT_MIB} MiB root and 3 GiB of data"

if [ "$YES" -ne 1 ]; then
	printf 'Type the device name (%s) to ERASE it: ' "$DISK"
	read -r answer
	[ "$answer" = "$DISK" ] || die "confirmation did not match"
fi

# provision: have the controller make this display and give us its token.
# It comes before the disk is touched, so a refusal costs nothing.
provision() {
	base=${PLAYOUT_CONTROLLER%/}
	case $base in
	ws://*) base=http://${base#ws://} ;;
	wss://*) base=https://${base#wss://} ;;
	esac
	name=$(printf '%s' "${PLAYOUT_DISPLAY_NAME:-}" | sed 's/[\\"]/\\&/g')
	# The token goes in a file: arguments show in the process list.
	(
		umask 077
		printf 'Authorization: Bearer %s\n' "$PLAYOUT_PROVISION_TOKEN" >"$WORK/auth"
	)
	code=$(curl -sS --max-time 30 -o "$WORK/provision" -w '%{http_code}' \
		-H "@$WORK/auth" -H 'Content-Type: application/json' \
		--data-raw "{\"display_id\":\"$PLAYOUT_DISPLAY_ID\",\"name\":\"$name\"}" \
		"$base/api/provision") || die "could not reach $base"
	rm "$WORK/auth"
	[ "$code" = 200 ] || die "the controller refused ($code): $(head -c 300 "$WORK/provision")"
	PLAYOUT_DISPLAY_TOKEN=$(sed -n 's/.*"token":"\([^"]*\)".*/\1/p' "$WORK/provision")
	rm "$WORK/provision"
	[ -n "$PLAYOUT_DISPLAY_TOKEN" ] || die "the controller's answer had no token"
}
if [ "$PROVISION" = 1 ]; then
	say "provisioning display $PLAYOUT_DISPLAY_ID"
	provision
fi

say "partitioning $DISK"
# The primary GPT header is marked "IGNOREME" and sits in the write-protected
# region: cgpt writes only the secondary table, which vboot and Linux use.
cgpt create "$DISK"
cgpt add -i 1 -t kernel -b "$KERN_START" -s "$KERN_SIZE" -l KERN-A -S 1 -T 5 -P 10 "$DISK"
cgpt add -i 2 -t data -b "$ROOT_START" -s "$ROOT_SIZE" -l ROOT-A "$DISK"
cgpt add -i 3 -t data -b "$DATA_START" -s "$DATA_SIZE" -l DATA "$DISK"
if cgpt show "$DISK" 2>&1 | grep WARNING | grep -qv 'Primary GPT header is being ignored'; then
	die "cgpt reports a problem; see: cgpt show -v $DISK"
fi

# Read the backup header back past the cache: a card rejecting writes can
# otherwise look like it succeeded.
sync
blockdev --flushbufs "$DISK" || die "flushing $DISK failed (check dmesg)"
SIG=$(dd if="$DISK" bs=512 skip=$((TOTAL - 1)) count=1 iflag=direct status=none | head -c 8)
[ "$SIG" = "EFI PART" ] || die "the new partition table is not on the disk (check dmesg)"

# Rewrite one sector in place at each end of each partition.
probe_write() {
	dd if="$DISK" of="$WORK/sector" bs=512 skip="$1" count=1 iflag=direct status=none &&
		dd if="$WORK/sector" of="$DISK" bs=512 seek="$1" count=1 oflag=direct conv=notrunc status=none
}
for sec in "$KERN_START" $((ROOT_START - 1)) "$ROOT_START" $((DATA_START - 1)) \
	"$DATA_START" $((DATA_START + DATA_SIZE - 1)); do
	probe_write "$sec" || die "the card rejected a write at sector $sec"
done

# Drop the partitions the kernel remembers from the old table, then add.
partx -d "$DISK" || true
partx -a "$DISK" || true
udevadm settle || true
i=0
until [ -b "$KPART" ] && [ -b "$RPART" ] && [ -b "$DPART" ]; do
	i=$((i + 1))
	[ "$i" -lt 20 ] || die "the new partitions did not appear; reboot the boot media and run again"
	sleep 1
done

wipefs -a "$KPART"
mkfs.ext4 -F -L void-root "$RPART"
mkfs.ext4 -F -L playout-data "$DPART"

# --- Install -------------------------------------------------------------------

say "installing Void"
mkdir -p "$MNT"
mount "$RPART" "$MNT"
mkdir -p "$MNT/dev" "$MNT/proc" "$MNT/sys" "$MNT/data" "$MNT/var/db/xbps" "$MNT/etc/xbps.d"
mount "$DPART" "$MNT/data"
echo 'ignorepkg=dracut' >"$MNT/etc/xbps.d/10-ignore-dracut.conf"
cp -a /var/db/xbps/keys "$MNT/var/db/xbps/"

# nonfree carries firmware-google-veyron-brcm.
set -- -R "$MIRROR" -R "$MIRROR/nonfree"
for r in $REPOS; do set -- "$@" -R "$r"; done
if [ "$MIRROR" != https://repo-default.voidlinux.org/current ]; then
	echo "repository=$MIRROR" >"$MNT/etc/xbps.d/00-repository-main.conf"
	echo "repository=$MIRROR/nonfree" >"$MNT/etc/xbps.d/10-repository-nonfree.conf"
fi
for r in $REPOS; do echo "repository=$r"; done >"$MNT/etc/xbps.d/20-repository-extra.conf"

# The player's packages are listed in setup-player.sh, which installs them.
XBPS_ARCH=$TARGET_ARCH xbps-install -Sy -r "$MNT" "$@" \
	base-voidstrap "$KERNEL" void-repo-nonfree veyron-mickey-kernel-hooks \
	linux-firmware-broadcom firmware-google-veyron-brcm \
	u-boot-tools vboot-utils dtc lz4 acpid dbus iwd openresolv openssh chrony

for d in dev proc sys; do
	mount --rbind "/$d" "$MNT/$d"
	# So that unmounting the target does not unmount the live system's.
	mount --make-rslave "$MNT/$d"
done
cp -L /etc/resolv.conf "$MNT/etc/resolv.conf"

say "configuring the system (this writes the kernel partition)"
VBOOT_TARGET_DISK=$DISK chroot "$MNT" xbps-reconfigure -fa
# The kernel hook only stages a file when it cannot see the partition.
[ "$(dd if="$KPART" bs=8 count=1 status=none)" = CHROMEOS ] ||
	die "no signed kernel on $KPART; the system would not boot"

echo "$HOSTNAME_" >"$MNT/etc/hostname"

# Writable state: a data partition for what must survive, tmpfs for the rest.
install -d "$MNT/data/player" "$MNT/data/chrony" "$MNT/data/seedrng" \
	"$MNT/var/lib/playout-player" "$MNT/var/lib/chrony" "$MNT/var/lib/seedrng" "$MNT/var/lib/iwd"
chmod 0700 "$MNT/data/seedrng"
mount --bind "$MNT/data/player" "$MNT/var/lib/playout-player"
chroot "$MNT" chown chrony:chrony /data/chrony

say "installing the player"
install -m 0755 "$SETUP" "$MNT/usr/local/bin/playout-setup"
cp "$WORK/player-linux-armv7" "$MNT/root/player-linux-armv7"
PLAYOUT_IN_CHROOT=1 \
	PLAYOUT_CONTROLLER=$PLAYOUT_CONTROLLER \
	PLAYOUT_DISPLAY_ID=$PLAYOUT_DISPLAY_ID \
	PLAYOUT_DISPLAY_TOKEN=$PLAYOUT_DISPLAY_TOKEN \
	PLAYOUT_VT_SWITCH=${VT_SWITCH:-} \
	chroot "$MNT" /bin/sh /usr/local/bin/playout-setup /root/player-linux-armv7
rm "$MNT/root/player-linux-armv7"

say "writing the network configuration"
install -d "$MNT/etc/iwd" "$MNT/etc/playout"
iwd_main_conf >"$MNT/etc/iwd/main.conf"
# The master copy; each boot copies it into a tmpfs at /var/lib/iwd.
install -d -m 0700 "$MNT/etc/playout/iwd"
wifi_profile "$MNT/etc/playout/iwd"

for s in udevd acpid dbus iwd sshd chronyd; do
	ln -sfn "/etc/sv/$s" "$MNT/etc/runit/runsvdir/default/$s"
done

# Login: keys, a password hash, both, or neither.
if [ -n "$SSH_KEYS" ]; then
	install -d -m 0700 "$MNT/root/.ssh"
	printf '%s\n' "$SSH_KEYS" >"$MNT/root/.ssh/authorized_keys"
	chmod 0600 "$MNT/root/.ssh/authorized_keys"
fi
# "*" allows no password, without locking the account against SSH keys.
printf 'root:%s\n' "${ROOT_PASSWORD_HASH:-*}" | chroot "$MNT" chpasswd -e
# Host keys can't be made on a read-only root.
chroot "$MNT" ssh-keygen -A

say "making the root read-only"
ROOT_UUID=$(blkid -s UUID -o value "$RPART")
DATA_UUID=$(blkid -s UUID -o value "$DPART")
cat >"$MNT/etc/fstab" <<FSTAB
UUID=$ROOT_UUID /     ext4  ro,noatime 0 1
UUID=$DATA_UUID /data ext4  rw,noatime,nosuid,nodev,commit=60 0 2
tmpfs /tmp         tmpfs nosuid,nodev,mode=1777 0 0
tmpfs /var/tmp     tmpfs nosuid,nodev,mode=1777,size=64m 0 0
tmpfs /var/log     tmpfs nosuid,nodev,noexec,mode=0755,size=64m 0 0
tmpfs /var/lib/iwd tmpfs nosuid,nodev,noexec,mode=0700,size=4m 0 0
/data/player  /var/lib/playout-player none bind 0 0
/data/chrony  /var/lib/chrony         none bind 0 0
/data/seedrng /var/lib/seedrng        none bind 0 0
FSTAB

# resolvconf writes where it can.
echo 'resolv_conf=/run/resolv.conf' >>"$MNT/etc/resolvconf.conf"
ln -sfn /run/resolv.conf "$MNT/etc/resolv.conf"

# Stage 1 of runit remounts / read-write after fsck, so fstab alone does not
# keep it read-only. These run among the core services: the first after the
# filesystems are mounted, the second after everything else.
cat >"$MNT/etc/runit/core-services/04-playout-volatile.sh" <<'CORE'
# Fill the tmpfs mounts. Written by install-chromebit.sh.
msg "Populating volatile directories..."
cp -a /usr/share/playout/varlog/. /var/log/
cp -a /etc/playout/iwd/. /var/lib/iwd/
CORE
cat >"$MNT/etc/runit/core-services/zz-playout-readonly.sh" <<'CORE'
# Written by install-chromebit.sh. /etc/playout/stay-rw keeps / writable.
if [ ! -e /etc/playout/stay-rw ]; then
	msg "Remounting rootfs read-only..."
	mount -o remount,ro / || msg_warn "/ is still read-write"
fi
CORE

cat >"$MNT/usr/local/bin/root-rw" <<'HELPER'
#!/bin/sh
# Make / writable for maintenance; root-ro (or a reboot) undoes it.
exec mount -o remount,rw /
HELPER
cat >"$MNT/usr/local/bin/root-ro" <<'HELPER'
#!/bin/sh
sync
exec mount -o remount,ro /
HELPER
chmod 0755 "$MNT/usr/local/bin/root-rw" "$MNT/usr/local/bin/root-ro"

# Last, so that every package's log directory is in it.
install -d "$MNT/usr/share/playout/varlog"
cp -a "$MNT/var/log/." "$MNT/usr/share/playout/varlog/"

if xbps-query -r "$MNT" dracut >/dev/null 2>&1; then
	warn "dracut ended up installed in the target"
fi

sync
umount -R "$MNT" || die "could not unmount the new system"

say "done. Remove the boot media; press Ctrl+D at the developer-mode screen."
if [ "${POWEROFF:-0}" = 1 ]; then
	poweroff
fi
