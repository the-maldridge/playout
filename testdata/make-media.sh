#!/bin/sh
# make-media.sh CACHE_DIR
#
# Generates the media the sample states show, stores each file in
# CACHE_DIR/assets/<sha256>.<ext> (where the player looks), and rewrites
# testdata/state-*.json to name them by hash. Needs ffmpeg and sha256sum.
#
# The images are flat red, green, and blue, so a white or black flash in a
# crossfade is easy to see (and to detect in a screenshot). The video is a
# 3 s moving test pattern, shorter than its 5 s slot, so it must loop.
#
# ffmpeg's output can differ between versions, so a run on another machine
# may change the hashes in the state files; that is expected.
set -eu

cache=${1:?usage: make-media.sh CACHE_DIR}
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$cache/assets"

ff() { ffmpeg -nostdin -hide_banner -loglevel error -y "$@"; }
ff -f lavfi -i color=c=0xd03030:s=1920x1080 -frames:v 1 "$work/red.png"
ff -f lavfi -i color=c=0x30a040:s=1920x1080 -frames:v 1 "$work/green.png"
ff -f lavfi -i color=c=0x3050d0:s=1920x1080 -frames:v 1 -q:v 2 "$work/blue.jpg"
ff -f lavfi -i testsrc2=s=1280x720:r=25:d=3 -c:v libx264 -profile:v high -pix_fmt yuv420p \
	-movflags +faststart "$work/pattern.mp4"

# store FILE: copy into the cache under its hash; print "sha ext bytes".
store() {
	sha=$(sha256sum "$1" | cut -d' ' -f1)
	ext=${1##*.}
	cp "$1" "$cache/assets/$sha.$ext"
	echo "$sha $ext $(wc -c <"$1" | tr -d ' ')"
}
set -- $(store "$work/red.png");   red=$1;   red_b=$3
set -- $(store "$work/green.png"); green=$1; green_b=$3
set -- $(store "$work/blue.jpg");  blue=$1;  blue_b=$3
set -- $(store "$work/pattern.mp4"); vid=$1; vid_b=$3

asset() { printf '{"id": "%s", "kind": "%s", "ext": "%s", "bytes": %s, "dur_ms": %s}' "$1" "$2" "$3" "$4" "$5"; }
A_RED=$(asset "$red" image png "$red_b" 0)
A_GREEN=$(asset "$green" image png "$green_b" 0)
A_BLUE=$(asset "$blue" image jpg "$blue_b" 0)
A_VID=$(asset "$vid" video mp4 "$vid_b" 3000)

cat >"$here/state-slideshow.json" <<JSON
{
  "version": 1,
  "mode": "playlist",
  "layer": "content",
  "fade_ms": 600,
  "playlist": {
    "epoch_ms": 0,
    "items": [
      {"asset_id": "$red", "dur_ms": 5000, "fit": "cover"},
      {"asset_id": "$green", "dur_ms": 5000, "fit": "cover"},
      {"asset_id": "$vid", "dur_ms": 5000, "fit": "contain"},
      {"asset_id": "$blue", "dur_ms": 5000, "fit": "cover"}
    ],
    "assets": [
      $A_RED,
      $A_GREEN,
      $A_VID,
      $A_BLUE
    ]
  },
  "fallback": $A_BLUE
}
JSON

cat >"$here/state-blank.json" <<JSON
{
  "version": 2,
  "mode": "blank",
  "layer": "intervention",
  "fade_ms": 600,
  "blank_asset": $A_BLUE,
  "fallback": $A_BLUE
}
JSON

cat >"$here/state-page.json" <<JSON
{
  "version": 3,
  "mode": "page",
  "layer": "content",
  "fade_ms": 600,
  "page": {"url": "https://example.com/", "navigate": false},
  "fallback": $A_BLUE
}
JSON

echo "media in $cache/assets; states in $here/state-*.json"
