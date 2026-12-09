# host-splash

Phone-side app embedded in the agent (`agent/hostapk`). It is used by the host mode only; `realagent mcp` does not install or use it.

Build with `./build.sh` (Android build-tools and `android.jar`, no Gradle). Without the Real Cloud signing key the APK is signed with a debug key; point the agent at your build with `-host-apk`.
