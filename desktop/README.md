# AgentsView Desktop (Tauri)

This directory contains an experimental Tauri desktop wrapper for AgentsView.

The wrapper does not reimplement the web app. Instead, it:

1. Builds the existing Go `agentsview` binary.
1. Packages it as a Tauri sidecar.
1. Starts it with `serve --background --host 127.0.0.1 --port 0` so the system
   can choose a free port.
1. Loads the local URL in a native webview.
1. Restores your remote server or your choice to use the local server before
   loading sessions. Desktop saves the address and token in
   `remote-settings.json` in the app configuration directory. The file
   contains the token in plain text and is readable only by its owner on Unix.

Desktop saves the theme, contrast, sidebar width and grouping, message layout,
reading width, and up to 500 sessions' read markers in `ui-preferences.json` in
the same directory. It batches updates during scrolling and resizing. Other
browser preferences still belong to the current address and port.

On macOS and Windows, the same desktop process also provides a system tray item
for showing the AgentsView window, opening logs, checking for updates, and
quitting.

## Requirements

- Rust toolchain (`rustc`, `cargo`)
- Bun 1.4.5
- Go (with CGO enabled; same requirements as the main project)

## Usage

```bash
bun install --frozen-lockfile
bun run tauri:dev
bun run tauri:build
bun run tauri:build:macos-app
bun run tauri:build:windows
```

The `prepare-sidecar` step runs automatically for `tauri:dev` and `tauri:build`.
It builds `agentsview` and copies it to
`src-tauri/binaries/agentsview-<target-triple>`.

## Updates

The app checks
`https://github.com/kenn-io/agentsview/releases/download/updater/latest.json`
for new versions. It installs an update only when the update's signature matches
the public key in `plugins.updater.pubkey` in `src-tauri/tauri.conf.json`. That
key belongs to the AgentsView release pipeline. Set
`disable_update_check = true` in `config.toml` to turn off automatic checks.
`AGENTSVIEW_DESKTOP_AUTOUPDATE` overrides that: `0` turns them off, any other
value turns them on, and an empty value counts as unset. **Check for Updates**
in the app menu always works.

A build that publishes its own updates passes its public key and its own update
manifest URL at build time. The manifest must list updates signed with the
matching private key:

```bash
bun run tauri build --config '{"plugins":{"updater":{"pubkey":"<base64 key>","endpoints":["https://example.com/latest.json"]}}}'
```

The build stops with an error if the key is missing or is not a minisign public
key, because that updater would refuse every update.

## Deep Links

The desktop app registers the `agentsview://` URL scheme. External tools can
open a specific session in the app:

```bash
open "agentsview://sessions/<session-id>"
```

An optional `?msg=<ordinal>` or `?msg=last` query scrolls to that message in the
session; other query parameters are dropped.

If the app is already running, the existing window is focused and navigated to
the session. If it is not running, the app starts, waits for the backend, and
then opens the session. URLs outside `agentsview://sessions/<session-id>` are
ignored.

On Windows and Linux a second launch forwards its URL to the running instance
and exits, so only one app instance runs at a time.

If a link appears to do nothing, deep link handling is recorded in
`agentsview-desktop.log` (File > Open Logs Folder, or the tray menu). On macOS
the scheme is registered through the bundled app's `Info.plist`, so dev builds
(`tauri:dev`) do not receive deep links; use a bundled build.

## Window Behavior (macOS and Windows)

Closing the main window hides AgentsView instead of quitting; the tray item
keeps the backend running. The window comes back through the tray menu, a deep
link, or (on macOS) standard reopen gestures: clicking the Dock icon or
activating the app with no visible windows. The tray menu provides Show
AgentsView, Open Logs Folder, Check for Updates, and Quit; Quit is the only
explicit way to exit. Both platforms share one status-item setup path and one
close-handler path, with a platform-specific icon: the monochrome template asset
on macOS and Tauri's packaged default window icon on Windows.

Tray and close-to-tray setup failures are logged and do not abort the desktop
wrapper; close interception is registered only after tray creation succeeds, so
a tray setup failure preserves normal close behavior instead of hiding the
window without a way to restore it.

Linux keeps normal close behavior and does not build in Tauri's `tray-icon`
feature, which avoids adding Linux AppIndicator packaging requirements.

AgentsView appears in the Dock and Cmd-Tab on macOS while running, even with the
window hidden. To make it behave like a menu-bar app whenever the window is
closed, check "Hide from Dock and Cmd-Tab when window closed" in the tray menu.
The choice persists across relaunches, takes effect immediately, and applies to
every restore path (tray menu, dock click, deep links, and second launches). It
is off by default.

## Environment Notes (Desktop)

When launched from Finder/Explorer, desktop apps usually do not inherit your
shell profile (`.zshrc`, `.bashrc`), which can hide CLIs like `claude`, `codex`,
and `gemini` from `PATH`.

On macOS/Linux, the Tauri wrapper loads login-shell env (`$SHELL -lic 'env -0'`)
for the sidecar (with a short timeout to avoid startup hangs). On Windows this
probing is skipped by default.

Optional escape hatch:

- Add overrides in `~/.agentsview/desktop.env`:
    - Example: `PATH=/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin`
    - Example: `ANTHROPIC_API_KEY=...`
- Windows WSL bridge example:
    - `CODEX_SESSIONS_DIR=wsl:Ubuntu:/home/me/.codex/sessions` (becomes
      `\\wsl.localhost\Ubuntu\home\me\.codex\sessions` in desktop wrapper env)
- On Windows, this file resolves to `%USERPROFILE%\\.agentsview\\desktop.env`.
- Force a custom PATH with `AGENTSVIEW_DESKTOP_PATH`. On Windows, the user PATH
    is still appended to it.
- Skip login-shell env loading with `AGENTSVIEW_DESKTOP_SKIP_LOGIN_SHELL_ENV=1`.
