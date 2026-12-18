---
title: Installation
description: Install the bd CLI, Claude Code plugin, and MCP server on macOS, Linux, Windows, and FreeBSD via Homebrew, npm, or go install
---

Install `bd` once, then use it in each project. The prebuilt CLI includes
Dolt, a database that keeps a history of issue changes.

<Warning>
Already have a Beads database? [Back up before updating](/getting-started/upgrading).
Beads 1.4.0 can refuse even `bd export` on an older database.
</Warning>

## Components Overview

| Component | What It Is | When You Need It |
|-----------|------------|------------------|
| **bd CLI** | Core command-line tool | Always - this is the foundation |
| **Claude Code Plugin** | Slash commands + enhanced UX | Optional - if you want `/beads:ready`, `/beads:create` commands |
| **MCP Server (beads-mcp)** | Model Context Protocol interface | For clients without shell access, such as Claude Desktop |

Most users only need the CLI. Both the [Claude Code plugin](/integrations/claude-code-plugin)
and the [MCP server](/integrations/mcp-server) require `bd`. Install it on
the machine that runs the integration. Agents can install the CLI without
cloning the Beads repository.

## Quick Install (Recommended)

Choose one method. After installing, [check your version](#verifying-installation).

### Homebrew (macOS/Linux)

```bash
brew install beads
```

Homebrew core's `beads` formula is the supported Homebrew package. If you
previously installed the old tap formula as `bd`, see
[Migrating from the old Homebrew tap](/getting-started/upgrading#homebrew) to
switch to the core formula.

### npm (macOS/Linux/Windows)

If you have Node.js, you can install the CLI with npm.

```bash
npm install -g @beads/bd
```

### Mise-en-place (macOS/Linux/Windows)

You can install beads using [mise](https://mise.jdx.dev) from the latest GitHub release:

```bash
mise install github:gastownhall/beads
mise use -g github:gastownhall/beads
```

The `-g` enables beads globally. To enable project-specific versions, omit it.

Mise's Go backend follows the same caveats as `go install`. Use the release backend above for embedded Dolt.

### Quick Install Script (macOS/Linux/FreeBSD)

```bash
curl -fsSL https://raw.githubusercontent.com/gastownhall/beads/main/scripts/install.sh | bash
```

The installer will:
- Detect your platform (macOS/Linux/FreeBSD, amd64/arm64)
- Verify downloaded release archives against release `checksums.txt`
- Fall back to the supported `go install` modes if Go is available
- Fall back to building from source if needed
- Guide you through PATH setup if necessary

On macOS, the script preserves the downloaded binary signature by default. If you explicitly want ad-hoc local re-signing, opt in:

```bash
curl -fsSL https://raw.githubusercontent.com/gastownhall/beads/main/scripts/install.sh | BEADS_INSTALL_RESIGN_MACOS=1 bash
```

### Comparison of Installation Methods

| Method | Best For | Updates | Prerequisites | Notes |
|--------|----------|---------|---------------|-------|
| **Homebrew** | macOS/Linux users | `brew upgrade beads` | Homebrew | Recommended. Handles everything automatically |
| **Mise** | All platforms | `mise up` | mise | Installs the latest GitHub release |
| **npm** | JS/Node.js projects | `npm update -g @beads/bd` | Node.js | Convenient if npm is your ecosystem |
| **bun** | JS/Bun.js projects | `bun install -g --trust @beads/bd` | Bun.js | Convenient if bun is your ecosystem |
| **Install script** | Quick setup, CI/CD | Re-run script | curl, bash | Good for automation and one-liners |
| **go install (nocgo)** | Go developers, simplest install | Re-run command | Go 1.27.4+ | **Server-mode only** (no embedded Dolt) |
| **go install (cgo)** | Go developers wanting embedded mode | Re-run command | Go 1.27.4+, C compiler | Full embedded-Dolt support |
| **From source** | Contributors only | `make install` | Go 1.27.4+, Git, Make | Full control, can modify code |
| **AUR (Arch)** | Arch Linux users | `yay -Syu` | yay/paru | Community-maintained |

## Go Install and Build Dependencies

Use Homebrew, npm, or the install script if you do not specifically need `go install`.

`go install` has two supported modes that give different capabilities:

- **Server-mode only (nocgo, simplest):** `CGO_ENABLED=0 go install github.com/steveyegge/beads/cmd/bd@latest`. No C compiler needed. Produces a server-mode-only binary — you must run an external `dolt sql-server` and use `bd init --server`. See [Dolt](/architecture/dolt) for server-mode setup.
- **Embedded-capable (cgo):** `CGO_ENABLED=1 GOFLAGS=-tags=gms_pure_go go install github.com/steveyegge/beads/cmd/bd@latest`. Requires a C compiler (gcc/clang on Unix, MinGW on Windows). Produces a binary with the default embedded-Dolt backend — run `bd init` to start a project.

ICU headers are not required. The embedded-capable command uses `gms_pure_go` so go-mysql-server uses Go's stdlib regexp instead of ICU.

Use the `github.com/steveyegge/beads` path for `go install`. The repository now lives under `gastownhall/beads`, but released Go modules still declare `github.com/steveyegge/beads` for compatibility.

If you don't have a preference, `brew install beads` or the install script give you the embedded-capable build with no fuss.

### Build Dependencies (Contributors Only)

<Note>
These dependencies are only needed if you build from source. If you installed via Homebrew, npm, or the install script, skip this section entirely.
</Note>

Building from source requires a C compiler (for CGO / embedded Dolt). ICU is
not required — all builds use the `gms_pure_go` tag which selects Go's
stdlib `regexp` instead of ICU regex. See
[ICU-POLICY.md](https://github.com/gastownhall/beads/blob/main/engdocs/ICU-POLICY.md)
for details.

macOS (Homebrew):
```bash
brew install zstd
```

Linux (Debian/Ubuntu):
```bash
sudo apt-get install -y libzstd-dev
```

Linux (Fedora/RHEL):
```bash
sudo dnf install -y libzstd-devel
```

For maintainers only: if you intentionally need to run
[scripts/test-icu-path.sh](https://github.com/gastownhall/beads/blob/main/scripts/test-icu-path.sh)
(which exercises the leftover ICU code path), install ICU headers:
`brew install icu4c` (macOS) or `sudo apt-get install -y libicu-dev` (Linux).
This is not needed for normal development.

## Platform-Specific Installation

### macOS

**Via Homebrew** (recommended):
```bash
brew install beads
```

**Via go install** (server-mode only):
```bash
CGO_ENABLED=0 go install github.com/steveyegge/beads/cmd/bd@latest
```

**Via go install** (embedded-capable, needs Xcode CLI tools):
```bash
CGO_ENABLED=1 GOFLAGS=-tags=gms_pure_go go install github.com/steveyegge/beads/cmd/bd@latest
```

**From source**:
```bash
git clone https://github.com/gastownhall/beads
cd beads
make build
sudo mv bd /usr/local/bin/
```

### Linux

**Via Homebrew** (works on Linux too):
```bash
brew install beads
```

**Arch Linux** (AUR):
```bash
# Install from AUR
yay -S beads-git
# or
paru -S beads-git
```

Thanks to [@v4rgas](https://github.com/v4rgas) for maintaining the AUR package!

**Via go install** (server-mode only):
```bash
CGO_ENABLED=0 go install github.com/steveyegge/beads/cmd/bd@latest
```

**Via go install** (embedded-capable, needs gcc):
```bash
CGO_ENABLED=1 GOFLAGS=-tags=gms_pure_go go install github.com/steveyegge/beads/cmd/bd@latest
```

### FreeBSD

**Via quick install script**:
```bash
curl -fsSL https://raw.githubusercontent.com/gastownhall/beads/main/scripts/install.sh | bash
```

**Via go install** (server-mode only):
```bash
CGO_ENABLED=0 go install github.com/steveyegge/beads/cmd/bd@latest
```

### Android (Termux)

Beads runs natively in Termux (Android 13+ on aarch64) with embedded Dolt
support — no `dolt sql-server` needed. Install `git` first:

```bash
pkg install git
```

**Via npm** (downloads the same `android_arm64` release asset):
```bash
npm install -g @beads/bd
```

**Via the release tarball**: download
`beads_<version>_android_arm64.tar.gz` from the
[GitHub releases](https://github.com/gastownhall/beads/releases), extract it,
and put `bd` on your PATH:

```bash
tar -xzf beads_<version>_android_arm64.tar.gz
install -m 755 bd $PREFIX/bin/bd
```

Do **not** use `scripts/install.sh` on Termux: it maps `uname -s` = `Linux`
to the glibc linux tarball, which will not run against Android's Bionic
libc. Building from source in Termux also works — its clang builds the cgo
half natively:
`CGO_ENABLED=1 GOFLAGS=-tags=gms_pure_go go install github.com/steveyegge/beads/cmd/bd@latest`.

### Windows 11

For the prebuilt Windows release, use PowerShell. Install Git for Windows
if you plan to sync through Git. Only Go builds need [Go 1.27.4+](https://go.dev/dl/)
and `%USERPROFILE%\go\bin` on your `PATH`.

**Via PowerShell script**:
```pwsh
irm https://raw.githubusercontent.com/gastownhall/beads/main/install.ps1 | iex
```

The script installs a prebuilt Windows release if available and verifies the downloaded ZIP checksum against release `checksums.txt`. Go is only required for `go install` or building from source.

**Via go install** (server-mode only):
```pwsh
$env:CGO_ENABLED="0"; go install github.com/steveyegge/beads/cmd/bd@latest
```

This build requires a separate Dolt SQL server. Use `bd init --server`.

**Via go install** (embedded-capable, needs a Windows CGO toolchain):
```pwsh
$env:CGO_ENABLED="1"; $env:GOFLAGS="-tags=gms_pure_go"; go install github.com/steveyegge/beads/cmd/bd@latest
```

Requires a GCC-compatible Windows CGO compiler on your PATH, such as
MinGW-w64/MSYS2 `gcc` or MSYS2 LLVM `clang` targeting `windows-gnu`
(`clang64`/`clangarm64`). ICU is **not** required — `gms_pure_go` selects
Go's stdlib `regexp`. Visual Studio `cl.exe` by itself is not enough because
Go passes GCC-style CGO flags; use a MinGW/MSYS2 toolchain, set `CC`, or set
`WINDOWS_CGO_BINS` when building from source.

**From source**:
```pwsh
git clone https://github.com/gastownhall/beads
cd beads
make build
Move-Item bd.exe $env:USERPROFILE\AppData\Local\Microsoft\WindowsApps\
```

**Windows notes:**
- The Dolt server listens on a loopback TCP endpoint
- Allow `bd.exe` loopback traffic through any host firewall
- Installed from npm, `bd` is a `bd.cmd` shim — Node's `execFile`/`spawn`
  need `shell: true` to run it ([details](/reference/troubleshooting#platform-specific-issues))

## IDE and Editor Integrations

### CLI + Hooks (Recommended)

Run `bd init` once in a new project. By default it creates or updates
`AGENTS.md` and installs project integrations for Claude Code, Codex and
Cursor. Use `--skip-agents` to skip that step.

To add another tool, run `bd setup --list` and choose one recipe. For
example, to install and check the Copilot CLI integration, run

```bash
bd setup copilot
bd setup copilot --check
```

Use `bd onboard` for instructions you can paste into a custom file.
See [Agent and IDE setup](/getting-started/ide-setup) for hooks and
per-editor settings.

### Claude Code Plugin (Optional)

For enhanced UX with slash commands:

```bash
# In Claude Code
/plugin marketplace add gastownhall/beads
/plugin install beads
# Restart Claude Code
```

The plugin adds:
- Slash commands: `/beads:ready`, `/beads:create`, `/beads:show`, `/beads:update`, `/beads:close`, etc.
- Task agent for autonomous execution

See [Claude Code Plugin](/integrations/claude-code-plugin) for complete plugin documentation.

### GitHub Copilot

For **VS Code with GitHub Copilot**, install the MCP server (`uv tool install beads-mcp`) and create `.vscode/mcp.json` in your project — or add it to the VS Code user-level MCP config to enable it for all projects. See [GitHub Copilot](/integrations/github-copilot) for the complete setup guide, including the user-level config paths per platform.

For the **GitHub Copilot CLI** terminal integration:

```bash
bd setup copilot         # Install project Copilot plugin + repository instructions
bd setup copilot --check # Verify the project integration files exist
```

This setup is currently project-scoped only. It writes `.copilot-plugin/plugin.json` and `.github/copilot-instructions.md`; there is no separate `--global` or `--project` mode for Copilot today, and it does not manage `~/.copilot/...` paths. See [Copilot CLI](/integrations/copilot-cli) for the full guide.

### MCP Server (Alternative)

For clients without shell access, install `beads-mcp` alongside `bd`.

```bash
# Using uv (recommended)
uv tool install beads-mcp

# Or using pip
pip install beads-mcp
```

**Configuration for Claude Desktop** (macOS):

Add to `~/Library/Application Support/Claude/claude_desktop_config.json`:

```json
{
  "mcpServers": {
    "beads": {
      "command": "beads-mcp"
    }
  }
}
```

For Sourcegraph Amp configuration and detailed MCP server documentation, see [MCP Server](/integrations/mcp-server).

## Verifying Installation

```bash
bd version
```

```text
bd version 1.4.0 (98652e20e: HEAD@98652e20e06d)
```

Look for `1.4.0`. The build details in parentheses can vary.
Run `bd help` to browse commands, [try Beads](/getting-started/quickstart#initialize)
or [join an existing project](/getting-started/sync-setup#cloning-to-a-new-computer).

## Troubleshooting

For additional troubleshooting, see [Troubleshooting](/reference/troubleshooting).

### `bd: command not found`

bd is not in your PATH:

```bash
# Check if installed
go list -f {{.Target}} github.com/steveyegge/beads/cmd/bd

# Add Go bin to PATH (add to ~/.bashrc or ~/.zshrc)
export PATH="$PATH:$(go env GOPATH)/bin"

# Or reinstall with the recommended installer
curl -fsSL https://raw.githubusercontent.com/gastownhall/beads/main/scripts/install.sh | bash
```

### `zsh: killed bd` or crashes on macOS

Check the [macOS troubleshooting steps](/reference/troubleshooting#installation-issues)
before reinstalling. If a verified binary still crashes, please
[file an issue](https://github.com/gastownhall/beads/issues).

### MCP server fails to start (standalone beads-mcp)

The Claude Code plugin itself does not bundle an MCP server. If you configured the standalone `beads-mcp` server (see [MCP Server](/integrations/mcp-server)) and it fails immediately, `uv` is likely not installed or not in your PATH.

**Symptoms:**
- Plugin slash commands work, but MCP tools are unavailable
- Error logs show `command not found: uv`
- Server fails silently on startup

**Solution:**
```bash
# Install uv
curl -LsSf https://astral.sh/uv/install.sh | sh

# Restart your shell or update PATH
source ~/.local/bin/env

# Verify uv is available
which uv

# Restart Claude Code
```

See [Claude Code Plugin](/integrations/claude-code-plugin) for alternative installation methods.

## Updating bd

Follow [Upgrading](/getting-started/upgrading) for the commands for each
installation method. Back up first with your current binary. If several
clones sync through a Dolt remote, only one migrates. The others need
their old binary to pull the result.

Release candidates are available from
[GitHub prereleases](https://github.com/gastownhall/beads/releases).
The stable Homebrew, npm and PyPI channels skip them.

## Uninstalling

To completely remove Beads from a repository, see [Uninstalling](/recovery/uninstalling).

## Next Steps

- [Try Beads in a new project](/getting-started/quickstart).
- [Get the issues for an existing project](/getting-started/sync-setup).
- [Connect an agent or editor](/getting-started/ide-setup).
- [Explore examples](https://github.com/gastownhall/beads/tree/v1.4.0/examples).
