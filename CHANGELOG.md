# Changelog

All notable changes to this project are documented here. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses [Semantic Versioning](https://semver.org).

## [0.15.1] - 2026-12-16

### Fixed

- Smoke test keyboard step: also accepts the keyboard window drawn on the virtual display (WindowManager). On the Galaxy S20+ and moto g73 the keyboard showed on the virtual display but the test screen never received the IME insets, so every phone failed certification. It still fails if the keyboard shows on the phone's own screen.

## [0.15.0] - 2026-12-15

### Added

- Renter network through a proxy: the platform can send a SOCKS5/HTTP proxy with the session and the phone app makes itself the work profile's always-on VPN with lockdown, sending every connection of the profile through it. If the proxy or the VPN fails, the profile has no network: it never falls back to the host's internet. The host's own apps are not affected.
- `realtun` (android/realtun): the VPN engine, a userspace TCP/IP stack (gVisor via tun2socks) that runs inside the phone app. DNS goes as DNS-over-TCP through the proxy, since most proxy plans refuse SOCKS5 UDP.
- Phone app 0.26: `PROXY_SET` and `PROXY_STATE` commands.

## [0.14.9] - 2026-12-15

### Fixed

- Commands to the phone app go through the foreground broadcast queue: right after a work profile is created, the background queue is full of system broadcasts and a command could wait past its timeout.
- Phone app 0.25: no longer hangs or crashes on older Android versions (permission and exact-alarm APIs that do not exist there).

### Changed

- Hosts need Android 13 or newer: before it, the virtual display cannot keep the renter's apps isolated from the phone's own screen.

## [0.14.8] - 2026-12-15

### Fixed

- Linux installer: enables systemd linger so the agent keeps running after the SSH session that installed it closes.

### Changed

- All code comments, test messages, scripts and docs are now in English.
- Local MCP error messages are in English.
- README banner with Pixel, the Real Cloud mascot.

## [0.14.7] - 2026-12-09

First public release.

### Added

- Local MCP server for your own phones: `realagent mcp` (HTTP on `127.0.0.1:7070/mcp`) and `realagent mcp -stdio` (started by Claude Code and other MCP clients). If an agent is already running, `-stdio` forwards to it.
- Tools compatible with mobile-mcp: device list, screen size, screenshot, on-screen elements with tap coordinates, app list, launch app, open URL, tap, double tap, long press, swipe, type text, press button.
- The local MCP only accepts connections from the same computer, checks the `Host` header and refuses requests from websites (`Origin`).
- Personal mode does not change the phone: no settings, no apps installed, state kept in the user's config folder.

[0.14.8]: https://github.com/acgfbr/realcloud-android/releases/tag/v0.14.8
[0.14.7]: https://github.com/acgfbr/realcloud-android/releases/tag/v0.14.7
