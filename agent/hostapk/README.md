# hostapk

The phone-side app (`android/host-splash`) embedded in the agent with `go:embed`. **Do not edit by hand.**

`android/host-splash/build.sh` generates both files:

- `real-cloud-host.apk`: the app signed with the Real Cloud key (APK Signature Scheme v3 with key rotation from the debug key, so phones that already have the app update without uninstalling).
- `VERSION`: the `versionCode` of that APK. The agent installs it on phones that have a lower version.

To change the app: edit the code, bump `android:versionCode` in the manifest, run `build.sh` and rebuild the agent.
