#!/bin/sh
# Builds build/real-cloud-host.apk without Gradle (only build-tools + android.jar).
set -e
cd "$(dirname "$0")"
SDK=${ANDROID_HOME:-$HOME/Library/Android/sdk}
BT=$SDK/build-tools/35.0.0
JAR=$SDK/platforms/android-35/android.jar
rm -rf build && mkdir -p build/classes build/dex
"$BT/aapt2" compile --dir res -o build/res.zip
"$BT/aapt2" link -o build/base.apk -I "$JAR" --manifest AndroidManifest.xml build/res.zip
javac -source 11 -target 11 -nowarn -classpath "$JAR" -d build/classes src/cloud/real/host/*.java
"$BT/d8" --min-api 29 --lib "$JAR" --output build/dex $(find build/classes -name '*.class')
# librealtun.so: the profile's VPN engine (android/realtun, Go, static). Executable shipped as a
# "native library" so Android extracts it to nativeLibraryDir, the only place an app may exec from.
mkdir -p build/lib/lib/arm64-v8a
(cd ../realtun && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o ../host-splash/build/lib/lib/arm64-v8a/librealtun.so .)
cp build/base.apk build/unsigned.apk
(cd build/dex && zip -q ../unsigned.apk classes.dex)
(cd build/lib && zip -q -r ../unsigned.apk lib)
"$BT/zipalign" -f 4 build/unsigned.apk build/aligned.apk
DEBUG_KS=$HOME/.android/debug.keystore
[ -f "$DEBUG_KS" ] || keytool -genkeypair -keystore "$DEBUG_KS" -storepass android -keypass android -alias androiddebugkey \
  -dname "CN=Android Debug,O=Android,C=US" -keyalg RSA -validity 10000 >/dev/null 2>&1

# Production key (P0.8), outside the repository: ~/.config/realcloud/apk (or APK_KEYS=...).
#   host-release.p12 + host-release.pass: Real Cloud's key (keep a copy: without it, no
#   host phone receives app updates)
#   host-lineage: proof that the Real Cloud key succeeds the debug key (APK Signature
#   Scheme v3, rotation). That way phones that already have the app update without uninstalling.
# With the key present, every build is signed with it (an APK with only the debug key no longer
# installs over it after the rotation) and goes to the agent (agent/hostapk), which embeds it.
KEYS=${APK_KEYS:-$HOME/.config/realcloud/apk}
if [ -f "$KEYS/host-release.p12" ]; then
  "$BT/apksigner" sign --ks "$DEBUG_KS" --ks-pass pass:android \
    --next-signer --ks "$KEYS/host-release.p12" --ks-pass "file:$KEYS/host-release.pass" \
    --lineage "$KEYS/host-lineage" --rotation-min-sdk-version 28 --out build/real-cloud-host.apk build/aligned.apk
  "$BT/apksigner" verify --print-certs build/real-cloud-host.apk | grep -q "CN=Real Cloud Host" || { echo "production signature missing" >&2; exit 1; }
  VC=$("$BT/aapt2" dump badging build/real-cloud-host.apk | sed -n "s/.*versionCode='\([0-9]*\)'.*/\1/p")
  mkdir -p ../../agent/hostapk
  cp build/real-cloud-host.apk ../../agent/hostapk/real-cloud-host.apk
  printf '%s\n' "$VC" > ../../agent/hostapk/VERSION
  echo "ok: build/real-cloud-host.apk (production, version $VC) → agent/hostapk"
else
  "$BT/apksigner" sign --ks "$DEBUG_KS" --ks-pass pass:android --out build/real-cloud-host.apk build/aligned.apk
  echo "ok: build/real-cloud-host.apk (debug key only: $KEYS/host-release.p12 not found; the agent was not updated)"
fi
