//go:build !realcloud

package main

// Public build: no extra APK source; the profile copies the apps from another phone in the fleet.
func newAPKSource(string, string) apkSource { return nil }
