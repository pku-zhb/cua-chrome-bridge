# cua-chrome-bridge

A lightweight Chrome MV3 extension and transparent Go plugin-mode router for [`cua-driver`](https://github.com/trycua/cua).

Run browser automation in your **real, logged-in Google Chrome profile** silently in the background — without remote-debugging consent popups, without the persistent *"Chrome is being controlled by automated test software"* infobar, without stealing window focus, and without replacing or re-signing the official `CuaDriver.app` binary.

## Why

Attaching `cua-driver` to an existing Chrome profile via external remote debugging (`--remote-debugging-port` / `chrome://inspect/#remote-debugging`) triggers per-session consent prompts, displays a persistent automation infobar, and can bring Chrome to the foreground.

`cua-chrome-bridge` solves this by keeping the official signed `CuaDriver.app` untouched for desktop/window automation while transparently routing `browser_*` and `get_browser_state` calls through a local Chrome extension over Native Messaging:

```
Agent (CLI or MCP)
   │  cua-driver ...
   ▼
cua-chrome-bridge (transparent Go router at ~/.local/bin/cua-driver)
   ├── Desktop / window / input / update calls ──▶ official signed CuaDriver.app
   └── Browser calls (when extension connected) ──▶ Unix socket (0600)
                                                        │ Native Messaging (stdio)
                                                        ▼
                                            CUA Chrome Bridge (MV3 Extension)
                                             • Per-session colored Tab Groups
                                             • Background tabs (active: false)
                                             • On-demand chrome.debugger + 25s idle auto-detach
                                             • Background pixel screenshots (Page.captureScreenshot)
```

If the extension is not connected—or if the caller explicitly requests an `isolated_new` / `isolated_named` profile—browser calls automatically fall back to the official `cua-driver`.

## Features

- **Single transparent entrypoint (`cua-driver`)**: Works with both CLI (`cua-driver call ...`) and MCP (`cua-driver mcp`). Agents do not need to learn a separate tool.
- **Zero consent popups & no "being controlled" infobar**: Uses Chrome Native Messaging + extension permissions instead of external remote debugging.
- **Per-session colored Tab Groups**: Pass `session` (e.g. an agent name) and Chrome automatically places that session's background tabs into its own labeled, color-coded Tab Group (8-color rotation).
- **100% background execution & screenshots**: Opens tabs with `active: false`, clicks/types/scrolls via CDP `Input.*`, and captures hidden background tab PNG/JPEG screenshots via `Page.captureScreenshot` (`fromSurface: true`).
- **Auto-detach**: Automatically detaches `chrome.debugger` after 25 seconds of idle time (or immediately via `browser_detach`).
- **Preserves macOS TCC grants**: Official `CuaDriver.app` stays signed and upgradable via `cua-driver update --apply`.

## Supported Browser Tools

All standard `cua-driver` browser tools are routed automatically:

- `browser_prepare`
- `get_browser_state` (Mode 1: list tabs; Mode 2: interactive DOM refs `p<snap>:<idx>`, page text, optional `include_screenshot`)
- `browser_navigate` (supports `new_tab: true` + `session` for colored background Tab Groups)
- `browser_click` (by `ref` or `x, y`)
- `browser_type` (optional `ref`, `clear`, `submit`)
- `browser_pointer` (`hover`, `right_click`, `double_click`, `scroll`, `drag`)
- `browser_select` (by `label` or `value`)
- `browser_dialog` (`inspect`, `accept`, `dismiss`)
- `browser_download`

Plus four plugin-mode convenience tools:

- `browser_screenshot` — capture background tab PNG/JPEG (optional `output_path`, `full_page: true`)
- `browser_eval` — evaluate JavaScript (`awaitPromise: true`) in any tab
- `browser_close_tab` — close a tab cleanly
- `browser_detach` — detach `chrome.debugger` immediately

## Quick Start (macOS)

Prerequisites: Go 1.24+, Google Chrome, and official [`cua-driver`](https://github.com/trycua/cua).

```bash
git clone https://github.com/pku-zhb/cua-chrome-bridge.git
cd cua-chrome-bridge

# 1. Build and install the binary + extension files
mkdir -p ~/.local/share/cua-chrome-bridge/bin ~/.local/share/cua-chrome-bridge/extension
go build -o ~/.local/share/cua-chrome-bridge/bin/cua-chrome-bridge ./cmd/cua-chrome-bridge
cp -R extension/* ~/.local/share/cua-chrome-bridge/extension/

# 2. Register the Chrome Native Messaging host manifest
~/.local/share/cua-chrome-bridge/bin/cua-chrome-bridge plugin install

# 3. Point ~/.local/bin/cua-driver at the transparent router
ln -sf ~/.local/share/cua-chrome-bridge/bin/cua-chrome-bridge ~/.local/bin/cua-driver
```

4. Load the extension once in Chrome:
   - Open `chrome://extensions`
   - Enable **Developer mode**
   - Click **Load unpacked** and select `~/.local/share/cua-chrome-bridge/extension`

5. Verify the connection:

```bash
cua-driver plugin status
```

## Usage Examples

```bash
# Open a background tab in a colored Tab Group named "research"
cua-driver call browser_navigate '{"session":"research","url":"https://example.com","new_tab":true}'

# Inspect interactive elements and text from that background tab
cua-driver call get_browser_state '{"tab_id":"tab_12345","max_elements":50}'

# Capture a PNG screenshot of the hidden background tab
cua-driver call browser_screenshot '{"tab_id":"tab_12345","output_path":"/tmp/page.png"}'

# Close the tab and detach debugger
cua-driver call browser_close_tab '{"tab_id":"tab_12345"}'
cua-driver call browser_detach '{}'
```

## Configuration

| Environment Variable | Default | Purpose |
| :--- | :--- | :--- |
| `CUA_DRIVER_OFFICIAL_BIN` | `/Applications/CuaDriver.app/Contents/MacOS/cua-driver` | Path to the official `cua-driver` binary |
| `CUA_CHROME_BRIDGE_SOCK` | `~/Library/Caches/cua-chrome-bridge/bridge.sock` | Local Unix socket path (`0600`) |
| `CUA_CHROME_BRIDGE_DISABLE` | *(unset)* | Set to `1` to bypass plugin mode and pass all calls to official `cua-driver` |

## Security Notes

- The local Unix socket is created with `0600` permissions (current user only).
- `extension/manifest.json` includes a public RSA key (`"key"`) solely so Chrome derives a deterministic unpacked extension ID (`fpcdnkahmnejhmilncjbjmmdablmhkok`) matching the Native Messaging host's `allowed_origins`. No private key is committed or retained.

## License

MIT
