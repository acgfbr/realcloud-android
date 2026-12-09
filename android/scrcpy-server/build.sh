#!/bin/sh
# Gera o scrcpy-server da Real Cloud: o scrcpy oficial (tag abaixo, conferida por SHA-256) com
# realcloud.patch (bitrate do vídeo com o encoder rodando, ver README.md), sem Gradle. O resultado
# vai para agent/scrcpyserver, que o agente embute.
set -e
cd "$(dirname "$0")"
TAG=5.0.1
SHA256=a24b996ac23d0f674d3237c00b39a97829d8acbe9e1657a6c216fd51ea488ee5
VERSION="${TAG}r1" # o agente manda esta versão e o servidor só aceita a dele (curta: a linha de comando dos Samsung tem limite de 240 bytes)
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
# o script oficial pede a plataforma 36; a 35 basta (o servidor usa API escondida por reflexão)
ANDROID_HOME="$SDK" ANDROID_PLATFORM=${ANDROID_PLATFORM:-35} ANDROID_BUILD_TOOLS=${ANDROID_BUILD_TOOLS:-35.0.0} \
  BUILD_DIR="$WORK/build" "$SRC/server/build_without_gradle.sh" >/dev/null 2>&1
cp "$WORK/build/scrcpy-server" ../../agent/scrcpyserver/scrcpy-server
printf '%s\n' "$VERSION" > ../../agent/scrcpyserver/VERSION
echo "ok: scrcpy-server $VERSION → agent/scrcpyserver"
