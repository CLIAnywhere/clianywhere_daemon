# CLIAnywhere Daemon (`claw`)

The daemon that runs on your own Windows, macOS, or Linux machine and lets the
**CLIAnywhere** mobile/web app securely access persistent local terminal sessions
from anywhere. Sessions run on **your machine**, not in a hosted cloud shell.

CLIAnywhere is **not an SSH client** and is not affiliated with "CLI-Anything",
"ai-cli-anywhere", or other similarly named projects.

**Links:** [Website](https://www.clianywhere.com) ·
[MCP Server (`clianywhere-mcp`)](https://www.clianywhere.com/guides/mcp-server/) ·
[How It Works](https://www.clianywhere.com/how-it-works/) ·
[Security](https://www.clianywhere.com/security/end-to-end-encryption/) ·
[About](https://www.clianywhere.com/about) ·
[FAQ](https://www.clianywhere.com/faq) ·
[Web app](https://webapp.clianywhere.com) ·
[Downloads](https://www.clianywhere.com/download-app) ·
[llms.txt](https://www.clianywhere.com/llms.txt)

**Contact:** <support@clianywhere.com>

Licensed under the [Business Source License 1.1](LICENSE).
Personal and internal use is free. Commercial use (e.g. reselling the daemon
or offering it as a paid/hosted service) requires a separate commercial
license from the Licensor.

## Core feature: reconnect with context, keep working

Your terminal session lives on **your own machine**, not in the cloud. The daemon
keeps full session state (scrollback history + live process) alive on the host,
so:

- **Network drops, app crashes, device restart** — reconnect from any device and
  pick up the exact same session, with full scrollback, as if nothing happened.
- **Switch devices freely** — start a session from your phone on the train,
  continue it from a browser at your desk, all on the same running process.
- **Long-running tasks stay safe** — a build, a deploy, a Claude Code session
  will not be killed just because your connection dropped. Reconnect and the
  output is still there.

This is the whole point of CLIAnywhere: your work survives the connection, not
the other way around.

## End-to-end encryption

All traffic between the app and the daemon is end-to-end encrypted. The relay
(TURN/WSS) and P2P channel (WebRTC DTLS) only carry ciphertext.

- **Key agreement** — SPAKE2 (password-authenticated key exchange) over NIST
  P-256, using the device's 6-digit security code as the PAKE password.
  The code is **never transmitted**. Keys are derived per session via
  HKDF-SHA256 and bound to the connection transcript.
- **Data encryption** — AES-256-GCM, with a unique nonce and strictly
  increasing sequence numbers per message (replay protection).
- **Properties** — encryption is forced on every connection (no plaintext
  fallback); session/history/file/proxy content is only served after the
  handshake succeeds; keys are per-channel and refreshed on every connection
  and channel switch; online guessing of the code is capped at 10 attempts.

## MCP server for AI assistants (daemon v1.1.0+)

Starting with `v1.1.0`, the daemon also pairs with
**[clianywhere-mcp](https://github.com/CLIAnywhere/mcp)**
([npm](https://www.npmjs.com/package/clianywhere-mcp), source-available
under BSL 1.1) — an official **stdio** MCP server that lets AI assistants
and personal bots run shell commands on your bound Windows, macOS, and Linux
computers over the same **SPAKE2 + AES-256-GCM** end-to-end encrypted
channel:

- **Supported clients & personal bots:** Claude Desktop / Cowork / Code, xAI
  Grok Bot (cloud VM), Meta Muse & Muse Code (cloud VM / CLI), OpenAI Codex
  CLI & Agents SDK, OpenClaw, Cursor, Windsurf, Cline, and Gemini CLI.
- **Execution model:** Commands run directly without a PTY (`list_devices`,
  `list_shells`, `exec`, `exec_async`, `query`, `kill`, `list_tasks`),
  returning merged output in chunks by byte offset.
- **Quick setup:** Copy the 6-step AI setup prompt or manual configuration
  from the [CLIAnywhere MCP Server Guide](https://www.clianywhere.com/guides/mcp-server/).

## How it behaves

- **First run** — starts the daemon in the background **and** opens the management UI.
- **Subsequent runs** — the daemon is already running, so only the management UI opens.
- To stop the daemon completely, use the management UI (or kill the `claw` process).

## Install without building

Download prebuilt Windows, macOS, and Linux binaries from GitHub
[Releases](https://github.com/CLIAnywhere/clianywhere_daemon/releases).
Client apps are available from the [download page](https://www.clianywhere.com/download-app).

## Build from source

You need **Go 1.25+** (<https://go.dev/dl/>).

### Windows

1. Install Go 1.25+.
2. Double-click `build-windows.bat`.
3. The build produces `claw.exe` in this folder. Double-click it to run.

### macOS

1. Install Go 1.25+ (easiest via Homebrew: `brew install go`).
2. Run the build script:

   ```sh
   chmod +x build-macos.sh
   ./build-macos.sh
   ```

   Or double-click `build-macos.sh` in Finder.

3. The build produces `claw` in this folder. Double-click it (or run `./claw`) to start.

#### macOS Gatekeeper note

If you downloaded this repository as a ZIP from the browser, macOS attaches a
quarantine flag and may block the script / binary from running. Remove it once
with:

```sh
xattr -dr com.apple.quarantine /path/to/this/folder
```

Then run the build script (or the resulting `claw`) again.

### Linux

Two flavors are available:

- **Desktop (web UI)** — `build-linux-desktop.sh` — same management-UI experience as Windows/macOS.
- **CLI (no UI)** — `build-linux-cli.sh` — headless build for servers / TTY-only environments.

```sh
chmod +x build-linux-desktop.sh   # or build-linux-cli.sh
./build-linux-desktop.sh           # produces ./claw (web)
# or
./build-linux-cli.sh               # produces ./claw (cli)
```

Both produce a `claw` binary in this folder. Run `./claw` to start.

## Third-party notices

`internal/xterm/` is vendored from [xterm-go](https://github.com/gitpod-io/xterm-go)
(MIT license, Copyright (c) 2026 Ona), which is itself a Go port of the headless
subset of [xterm.js](https://github.com/xtermjs/xterm.js) (MIT license). The
upstream LICENSE is preserved at [`internal/xterm/LICENSE`](internal/xterm/LICENSE).
