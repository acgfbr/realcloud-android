#!/bin/sh
# Gera o leitor da tela (rcui.jar, dex) e copia para o agente (agent/uiserver/), que o embute.
# Só build-tools + android.jar, sem Gradle (como android/host-splash).
set -e
cd "$(dirname "$0")"
SDK=${ANDROID_HOME:-$HOME/Library/Android/sdk}
BT=$SDK/build-tools/35.0.0
JAR=$SDK/platforms/android-35/android.jar
rm -rf build && mkdir -p build/classes build/dex
javac -source 11 -target 11 -nowarn -classpath "$JAR" -d build/classes $(find src -name '*.java')
"$BT/d8" --min-api 30 --lib "$JAR" --output build/dex $(find build/classes -name '*.class')
(cd build/dex && zip -q ../rcui.jar classes.dex)
mkdir -p ../../agent/uiserver
cp build/rcui.jar ../../agent/uiserver/rcui.jar
echo "ok: build/rcui.jar → agent/uiserver/rcui.jar"
