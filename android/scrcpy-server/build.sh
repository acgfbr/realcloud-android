#!/bin/sh
# Builds Real Cloud's scrcpy-server: the official scrcpy (tag below, verified by SHA-256) with
# realcloud.patch (video bitrate change while the encoder runs, see README.md), without Gradle. The
# result goes to agent/scrcpyserver, which the agent embeds.
set -e
cd "$(dirname "$0")"
TAG=5.0.1
SHA256=a24b996ac23d0f674d3237c00b39a97829d8acbe9e1657a6c216fd51ea488ee5
VERSION="${TAG}r1" # the agent sends this version and the server only accepts its own (short: the Samsung command line is limited to 240 bytes)
SDK=${ANDROID_HOME:-$HOME/Library/Android/sdk}

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
curl -sfL -o "$WORK/src.tar.gz" "https://github.com/Genymobile/scrcpy/archive/refs/tags/v$TAG.tar.gz"
echo "$SHA256  $WORK/src.tar.gz" | shasum -a 256 -c - >/dev/null
tar xzf "$WORK/src.tar.gz" -C "$WORK"
SRC="$WORK/scrcpy-$TAG"
(cd "$SRC" && patch -s -p1 < "$OLDPWD/realcloud.patch")
sed -i '' "s/^SCRCPY_VERSION_NAME=.*/SCRCPY_VERSION_NAME=$VERSION/" "$SRC/server/build_without_gradle.sh"
mkdir -p "$WORK/build"
# the official script asks for platform 36; 35 is enough (the server uses hidden API via reflection)
ANDROID_HOME="$SDK" ANDROID_PLATFORM=${ANDROID_PLATFORM:-35} ANDROID_BUILD_TOOLS=${ANDROID_BUILD_TOOLS:-35.0.0} \
  BUILD_DIR="$WORK/build" "$SRC/server/build_without_gradle.sh" >/dev/null 2>&1
cp "$WORK/build/scrcpy-server" ../../agent/scrcpyserver/scrcpy-server
printf '%s\n' "$VERSION" > ../../agent/scrcpyserver/VERSION
echo "ok: scrcpy-server $VERSION → agent/scrcpyserver"
