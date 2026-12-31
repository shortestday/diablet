# Diablet Desktop (Linux)

Optional native Linux client wrapping Diablet's chat alongside an isolated WebKitGTK browser pane and local VTE terminal tabs. Uses zero Go module dependencies (`go.mod` stays pure stdlib) and links only OS-native GTK3, WebKitGTK 4.1 (≥ 2.40), and VTE 2.91 libraries.

## Build & Run

From the repository root with Go, a C compiler, and the OS-native development packages providing `pkg-config` targets `gtk+-3.0`, `webkit2gtk-4.1`, and `vte-2.91` (verified live on Debian 13 with VTE 0.80 and Pop!_OS/Ubuntu 24.04 with VTE 0.76):

```sh
# Debian / Ubuntu / Pop!_OS / Mint
sudo apt install libgtk-3-dev libwebkit2gtk-4.1-dev libvte-2.91-dev pkg-config

# Fedora
sudo dnf install gtk3-devel webkit2gtk4.1-devel vte291-devel pkgconf-pkg-config

# Arch / CachyOS / Manjaro
sudo pacman -S gtk3 webkit2gtk-4.1 vte3 pkgconf

# openSUSE
sudo zypper install gtk3-devel webkit2gtk4-devel vte-devel pkgconf
```

Then install or update `diablet-desktop` (installs `~/.local/bin/diablet-desktop` + desktop launcher, no Docker or `sudo` required, preserving your config and browser sessions):

```sh
./install-desktop.sh
diablet-desktop
```

Or build manually into the current directory:

```sh
go build -o diablet-desktop ./cmd/desktop
./diablet-desktop
```

The first-run dialog asks for your **Server URL** and **Master key** and saves them (along with `start_url`) in `~/.config/diablet-desktop/config.json` (`0600`). Precedence: `--url`, `--token`, `--start-url` > `DIABLET_URL`, `DIABLET_AUTH_TOKEN` > config file. Use a trusted HTTPS origin with no path (HTTP for local testing only). Avoid `--token` on shared machines because CLI arguments are visible in process lists.

**Which token to use:** you do **not** need to create a separate token. Enter Diablet's **master key**—the same key printed by `./install.sh` (it never expires; scoped device keys from **Ctx → Keys** do not work for the desktop bridge). You can re-read your master key anytime on the Diablet host with:

```sh
docker exec diablet cat /config/auth.token
```

The chat unlocks on its own login page (with the same master key, keeping a 90-day session cookie); the desktop bridge never injects the master key into web views, and `DIABLET_AUTH_TOKEN` is removed from the process environment before WebKit or VTE starts. The `chat/` and `browser/` WebKit profiles are stored separately under `~/.local/share/diablet-desktop/`.

## Browser & Bookmarks

The browser pane toggles via **Browser** or `Ctrl+B` (new tabs open via the `+` button on the tab bar or `Ctrl+T`; browser tabs include WebKit DevTools via `F12` / `Ctrl+Shift+I` / *Inspect Element*, and `Ctrl+scroll` zoom). Next to the URL bar, two controls manage local bookmarks:

- **`☆` / `★`:** adds or removes the active tab (disabled on `about:blank` and non-`http(s)` URLs). Uses the page title, falling back to the hostname.
- **`▾`:** opens a popover listing saved bookmarks. Left-click opens in the active tab; middle-click opens in a new tab; `×` removes immediately.

Bookmarks are saved atomically (`0600`) under `"bookmarks"` in `config.json`, preserving `server_url`, `token`, `start_url`, `terminals`, and any unknown keys. Only `http://` and `https://` URLs with a host are accepted (deduplicated by exact URL). The sharing bridge cannot read or modify bookmarks.

```json
{
  "bookmarks": [
    {"name": "Docs", "url": "https://docs.example.org/"},
    {"name": "Local", "url": "http://127.0.0.1:8080/"}
  ]
}
```

## Clipboard Screenshot Paste in Chat

With focus in the chat pane, **`Ctrl+V`** pastes text natively. When the clipboard contains only an image (for example, from a screenshot tool), `diablet-desktop` encodes it as PNG in memory (up to 10 MiB) and forwards it to the chat composer as `screenshot-YYYYMMDD-HHMMSS.png`—matching drag-and-drop without modifying the server or `index.html`. This only applies to the chat view, never the browser pane or VTE terminals.

## Voice Dictation (Optional BYO-STT)

When you configure a Speech-to-Text endpoint in **Models**, `diablet-desktop` grants audio-only microphone permission exclusively to the chat view (never camera, never the browser pane). On Linux, Bluetooth headsets kept in high-quality A2DP audio mode do not expose their microphone—use a dedicated USB/USB-C microphone (or a wireless mic with a USB-C dongle) instead of switching Bluetooth to low-quality Handsfree/HFP mode.

## Local Terminals & Presets

The terminal drawer starts hidden. **Terminal** or `Ctrl+J` toggles it without stopping running processes. Opening it with no tabs starts the first preset. Each `+ name` pill launches a new tab; `×` closes it, exiting the child process closes it automatically, and closing the last tab hides the drawer. Drag the splitters to resize the browser width and terminal height.

Click **`⚙`** on the right of the preset pills to open **Terminal presets**: enter a unique **Name** and **Command** (for example, `ssh user@host`, or leave empty for your default shell) and click **Add**. Click `×` on a row to delete a preset (removing the last preset restores `Local`). Changes save atomically to `config.json` and update the launcher pills immediately without restarting or closing open tabs.

Single and double quotes group arguments (e.g., `ssh -i "my key" user@host`), and `\` outside single quotes escapes the next character. There is no shell expansion (`$VAR`, globs, `|`, `>` are passed literally as argv). The sharing bridge cannot create, edit, delete, or launch presets.

**Advanced option:** you can also edit `"terminals"` in `config.json` while the client is closed:

```json
{
  "server_url": "https://diablet.example.org",
  "token": "REPLACE_ME",
  "start_url": "about:blank",
  "terminals": [
    {"name": "Local", "cmd": []},
    {"name": "Python", "cmd": ["/usr/bin/python3", "-i"]}
  ]
}
```

An empty `cmd` launches `$SHELL` (or `/bin/bash`). Every process runs in `$HOME` **on your host PC** with your local user permissions—not inside the Diablet container. Use only trusted presets. Neither WebKit nor VTE inherits `DIABLET_AUTH_TOKEN`.

## Shortcuts

- `Ctrl+B` / `Ctrl+J`: toggle the browser / terminal pane.
- Outside VTE: `Ctrl+T` / `Ctrl+W` open / close a browser tab; `Ctrl++`, `Ctrl+-`, `Ctrl+0`, or `Ctrl+scroll` adjust or reset browser zoom; `F12` or `Ctrl+Shift+I` (and right-click *Inspect Element*) toggle WebKit DevTools in the browser pane.
- Inside VTE: `Ctrl+Shift+C` copies, `Ctrl+Shift+V` pastes, `Ctrl+Shift+W` closes the tab, and `Ctrl+Shift++` / `Ctrl+Shift+-` / `Ctrl+Shift+0` adjust or reset terminal font size. `Ctrl+C`, `Ctrl+D`, `Ctrl+W`, and `Ctrl+T` pass straight through to the shell.

## Privacy & desktop bridge

All three header switches start **OFF**. Grants apply to every process with access to `/tmp/diablet-scout.sock`, not just one conversation. **Read sharing follows the active tab and stays on when a pane is hidden.**

- **Share tab:** `desktop-tab` reads URL, title and visible text, `--screenshot path.png` captures the visible page, and `desktop-tab snapshot [--interactive] [--selector CSS]` lists semantic elements. The latest snapshot assigns refs such as `[ref=e3]` (CLI: `@e3`). Password values are redacted; other fields may contain secrets.
- **Control tab: OFF** by default. Turning it on reveals the browser, enables **Share tab** and highlights the header and navigation bar. `desktop-tab --help` lists typed actions including `click`, `fill`, `wait` and HTTP(S) `goto`. Control resets on switching tabs (including a popup), closing the active tab, hiding the browser or disabling **Share tab**. It stays on across navigation in that tab. No arbitrary JS evaluation, password fills or file-input clicks/fills. The bridge never targets chat, background tabs, bookmarks or presets.
- **Share term:** `desktop-term` reads the active terminal title and plain text up to the cursor, including ~500 recent scrollback lines (128 KiB UTF-8 tail; `--json` outputs JSON and `--lines N` trims locally). This can include secrets printed before sharing. Terminal access is always read-only.

Turning all sharing off disconnects the stream. If another desktop replaces it, all three switches reset to **OFF**. Revocation cannot undo actions already dispatched to a site.
