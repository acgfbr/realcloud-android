<p align="right">
  <img src=".github/flags/us.svg" width="19" height="10" alt=""> <b>English</b> ·
  <a href="README.pt-BR.md"><img src=".github/flags/br.svg" width="20" height="14" alt=""> Português (Brasil)</a>
</p>

# realagent

<p align="center"><img src=".github/banner.jpg" alt="Pixel, the Real Cloud mascot, holding an Android phone connected to a laptop" width="100%"></p>

**Let Claude Code use your real Android phone.** Plug a phone into your computer over USB, add one line to Claude Code, and ask it to open apps, read the screen, tap, swipe and type — on the real device, not an emulator.

`realagent` is a single binary for macOS, Linux and Windows. It talks to the phone through `adb` and exposes an [MCP](https://modelcontextprotocol.io) server with `mobile_*` tools. No account, no cloud, nothing installed on the phone.

It is the core of the Android runtime of [Real Cloud](https://real.cloud), open-sourced.

## About Real Cloud

[Real Cloud](https://real.cloud) rents real Android phones by the minute, straight from the browser, with an API and an MCP server for AI agents. Phone owners can list their own phones and earn from them.

`realagent` is the heart of our Android runtime: the same code that finds phones, drives them over `adb`, reads the screen and executes actions on Real Cloud. We open it so anyone can automate their own phone with an AI agent, and so phone owners can read exactly what runs on their computer.

## Quick start

**1. Turn on USB debugging on the phone.** Settings → About phone → tap *Build number* 7 times → back to Settings → Developer options → *USB debugging*. Plug the phone in and tap **Allow** on the prompt.

**2. Install `adb`.**

| System | Command |
|---|---|
| macOS | `brew install --cask android-platform-tools` |
| Ubuntu / Debian | `sudo apt install adb` |
| Windows | Download [Platform Tools](https://developer.android.com/tools/releases/platform-tools) and add the folder to `PATH` |

Check with `adb devices`: your phone should show up as `device`.

**3. Download `realagent`** from the [latest release](https://github.com/acgfbr/realcloud-android/releases/latest):

| System | File |
|---|---|
| macOS (Apple Silicon) | `realagent-darwin-arm64` |
| macOS (Intel) | `realagent-darwin-amd64` |
| Linux (x86_64) | `realagent-linux-amd64` |
| Linux (ARM64) | `realagent-linux-arm64` |
| Windows | `realagent-windows-amd64.exe` |

```bash
# macOS / Linux: put it on your PATH
chmod +x realagent-darwin-arm64
sudo mv realagent-darwin-arm64 /usr/local/bin/realagent
xattr -d com.apple.quarantine /usr/local/bin/realagent   # macOS only
```

**4. Add it to Claude Code.**

```bash
claude mcp add --scope user realagent -- realagent mcp -stdio
```

Open Claude Code and run `/mcp`: `realagent` should be connected. Claude Code starts and stops the agent by itself.

## Using it in Claude Code

Just ask in plain language. Some prompts that work well:

```text
Take a screenshot of my phone and tell me what's on the screen.
```

```text
On my phone, open YouTube, search for "lofi hip hop" and play the first result.
```

```text
Open Settings on my phone and tell me the Android version and how much storage is free.
```

```text
Open https://example.com on my phone and check whether the page looks right on mobile.
Take a screenshot of anything that looks broken.
```

```text
Test my app com.example.shop on the phone: open it, add the first product to the cart,
go to checkout and stop before paying. Report every step that fails or looks wrong,
with screenshots.
```

```text
List the apps installed on my phone that I can open.
```

What happens behind the scenes:

```text
❯ On my phone, open YouTube and search for "lofi hip hop".

● realagent - mobile_launch_app (packageName: "com.google.android.youtube")
  ⎿ opened com.google.android.youtube
● realagent - mobile_list_elements_on_screen
  ⎿ {"width":1080,"height":2400,"elements":[{"desc":"Search","x":905,"y":180,"clickable":true}, …]}
● realagent - mobile_click_on_screen_at_coordinates (x: 905, y: 180)
● realagent - mobile_type_keys (text: "lofi hip hop", submit: true)
● realagent - mobile_take_screenshot
  ⎿ [image]

● YouTube is open with the results for "lofi hip hop". The first one is …
```

**Tips**

- Claude Code asks before each tool call. To stop asking for this server, run `/permissions` and allow `mcp__realagent`.
- With more than one phone plugged in, say which one ("on the Pixel…") or let Claude call `mobile_list_available_devices` first.
- `mobile_list_elements_on_screen` gives exact coordinates and is more reliable than guessing from the screenshot.
- `mobile_type_keys` types ASCII only (Android's `input text` limitation): no accents or emoji yet.
- Banking and DRM apps may show a black screenshot (the app blocks screen capture).

### Other ways to connect

Keep the agent running and connect over HTTP:

```bash
realagent mcp                       # serves http://127.0.0.1:7070/mcp
claude mcp add --transport http realagent http://127.0.0.1:7070/mcp
```

Or share it with your team in the project's `.mcp.json`:

```json
{
  "mcpServers": {
    "realagent": { "command": "realagent", "args": ["mcp", "-stdio"] }
  }
}
```

Any MCP client works (Cursor, Claude Desktop, VS Code): use the command `realagent mcp -stdio`.

## Tools

| Tool | What it does |
|---|---|
| `mobile_list_available_devices` | Phones plugged in and whether they can be controlled |
| `mobile_get_screen_size` | Screen size in pixels |
| `mobile_take_screenshot` | Screenshot (JPEG) of the real screen |
| `mobile_list_elements_on_screen` | Texts, buttons and fields on screen, with tap coordinates |
| `mobile_list_apps` | Apps that can be opened |
| `mobile_launch_app` | Open an app by package name |
| `mobile_open_url` | Open an http(s) link |
| `mobile_click_on_screen_at_coordinates` | Tap |
| `mobile_double_tap_on_screen` | Double tap |
| `mobile_long_press_on_screen_at_coordinates` | Long press |
| `mobile_swipe_on_screen` | Swipe up, down, left or right |
| `mobile_type_keys` | Type into the focused field (optionally press Enter) |
| `mobile_press_button` | BACK, HOME, APP_SWITCH, ENTER, volume, D-pad |

The names follow [mobile-mcp](https://github.com/mobile-next/mobile-mcp), so prompts and skills written for it work here too.

## Is it safe on my personal phone?

Yes, with the usual care for anything that controls your phone:

- **`realagent mcp` does not change the phone.** It only uses `adb` to capture the screen, read what is on it, tap, type and open apps. No settings changed, no apps installed, nothing left behind.
- **What is on the screen goes to your AI model**, the same as pasting a screenshot into the chat. Close anything private before asking.
- **The AI acts with your accounts.** It can send messages or buy things if you ask (or if it misunderstands). Keep Claude Code's confirmation on for anything that matters.
- **Only your computer can reach it.** The server listens on `127.0.0.1`, refuses other machines and refuses requests from websites open in your browser.
- **USB debugging is powerful.** Turn it off when you are not using it. Some banking apps refuse to open while developer options are on.
- Use `realagent mcp` on personal phones. The other modes of the binary are for phones dedicated to [Real Cloud](https://real.cloud).

## Build from source

Requires Go 1.27+.

```bash
cd agent
go build -o realagent .
go test ./...
./realagent mcp -stdio
```

The Android pieces live in `android/` (each folder has a `build.sh`; needs the Android SDK). The phone-side app embedded in the binary (`agent/hostapk`) is signed by Real Cloud; it is not used by `realagent mcp`.

| Folder | What it is |
|---|---|
| `agent/` | The agent (Go): device discovery, `adb`, MCP, video and control |
| `android/scrcpy-server/` | [scrcpy](https://github.com/Genymobile/scrcpy) 5.0.1 server with a small patch (bitrate changes on a running encoder) |
| `android/ui-server/` | Fast on-device screen reader |
| `android/host-splash/` | Phone-side app |

## Contributing

Issues and pull requests are welcome. Read [CONTRIBUTING.md](CONTRIBUTING.md) first; commits need a DCO sign-off (`git commit -s`). Please follow the [Code of Conduct](CODE_OF_CONDUCT.md). Found a security issue? See [SECURITY.md](SECURITY.md) and do not open a public issue.

## License

[Apache License 2.0](LICENSE). Includes code from [scrcpy](https://github.com/Genymobile/scrcpy) (Apache 2.0, © Genymobile and Romain Vimont); see [NOTICE](NOTICE).
