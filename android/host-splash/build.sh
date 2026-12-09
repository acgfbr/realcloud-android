#!/bin/sh
# Gera build/real-cloud-host.apk sem Gradle (só build-tools + android.jar).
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
cp build/base.apk build/unsigned.apk
(cd build/dex && zip -q ../unsigned.apk classes.dex)
"$BT/zipalign" -f 4 build/unsigned.apk build/aligned.apk
DEBUG_KS=$HOME/.android/debug.keystore
[ -f "$DEBUG_KS" ] || keytool -genkeypair -keystore "$DEBUG_KS" -storepass android -keypass android -alias androiddebugkey \
  -dname "CN=Android Debug,O=Android,C=US" -keyalg RSA -validity 10000 >/dev/null 2>&1

# Chave de produção (P0.8), fora do repositório: ~/.config/realcloud/apk (ou APK_KEYS=...).
#   host-release.p12 + host-release.pass: chave da Real Cloud (guardar cópia: sem ela, nenhum
#   celular de host recebe atualização do app)
#   host-lineage: prova de que a chave da Real Cloud sucede a de depuração (APK Signature
#   Scheme v3, rotação). Assim os celulares que já têm o app atualizam sem desinstalar.
# Com a chave presente, todo build sai assinado com ela (um APK só com a chave de depuração não
# instala mais por cima depois da rotação) e vai para o agente (agent/hostapk), que o embute.
KEYS=${APK_KEYS:-$HOME/.config/realcloud/apk}
if [ -f "$KEYS/host-release.p12" ]; then
  "$BT/apksigner" sign --ks "$DEBUG_KS" --ks-pass pass:android \
    --next-signer --ks "$KEYS/host-release.p12" --ks-pass "file:$KEYS/host-release.pass" \
    --lineage "$KEYS/host-lineage" --rotation-min-sdk-version 28 --out build/real-cloud-host.apk build/aligned.apk
  "$BT/apksigner" verify --print-certs build/real-cloud-host.apk | grep -q "CN=Real Cloud Host" || { echo "assinatura de produção ausente" >&2; exit 1; }
  VC=$("$BT/aapt2" dump badging build/real-cloud-host.apk | sed -n "s/.*versionCode='\([0-9]*\)'.*/\1/p")
  mkdir -p ../../agent/hostapk
  cp build/real-cloud-host.apk ../../agent/hostapk/real-cloud-host.apk
  printf '%s\n' "$VC" > ../../agent/hostapk/VERSION
  echo "ok: build/real-cloud-host.apk (produção, versão $VC) → agent/hostapk"
else
  "$BT/apksigner" sign --ks "$DEBUG_KS" --ks-pass pass:android --out build/real-cloud-host.apk build/aligned.apk
  echo "ok: build/real-cloud-host.apk (só chave de depuração: $KEYS/host-release.p12 não encontrado; o agente não foi atualizado)"
fi
