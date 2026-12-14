<p align="center">
  <img src="docs/images/tidymymac.png" width="700" alt="TidyMyMac"/>
</p>

<h1 align="center">🧹 TidyMyMac</h1>

<p align="center">
  An open-source macOS storage cleanup utility for developers.<br/>
  Scan, review, and reclaim disk space — safely, transparently, and from the terminal.
</p>

<p align="center">
  <a href="https://github.com/viniciussouzao/tidymymac/releases"><img src="https://img.shields.io/github/v/release/viniciussouzao/tidymymac?style=flat-square" alt="Release"/></a>
  <a href="https://go.dev/"><img src="https://img.shields.io/github/go-mod/go-version/viniciussouzao/tidymymac?style=flat-square" alt="Go version"/></a>
  <a href="https://github.com/viniciussouzao/tidymymac/actions/workflows/go-test.yml"><img src="https://img.shields.io/github/actions/workflow/status/viniciussouzao/tidymymac/go-test.yml?branch=main&style=flat-square&label=tests" alt="Tests"/></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/viniciussouzao/tidymymac?style=flat-square" alt="License"/></a>
  <a href="https://github.com/viniciussouzao/tidymymac/stargazers"><img src="https://img.shields.io/github/stars/viniciussouzao/tidymymac?style=flat-square" alt="Stars"/></a>
</p>

<p align="center">
  <a href="https://notacent.app/en/app/tidymymac"><img src="https://notacent.app/api/badge/tidymymac.svg?style=card&lang=en" alt="41 active days, verified by Not a Cent"/></a>
</p>

## Features

- Interactive TUI to browse and select what to clean
- Per-item selection in the review screen — deselect a single Download, Docker image/container/volume, iOS backup, or Time Machine snapshot for just that run, plus a `/` filter and select/deselect-all
- Dry-run by default — nothing is deleted without your explicit confirmation
- Protected paths that no cleaner can ever touch, whatever flags you pass
- Modular cleaners for different categories of junk
- Named profiles bundling the categories and project directories you clean together
- Progress reporting and summary of reclaimed space
- Export scan results as JSON or CSV
- Generate shell cleanup scripts from scan results
- Target specific categories in any command

## Why TidyMyMac?

macOS can accumulate large amounts of storage in places that are hard to inspect, especially caches, developer artifacts, logs, and vague categories like “System Data”.

TidyMyMac was built to make cleanup transparent and safe:
- inspect first
- review before deleting
- dry-run by default
- stay fully terminal-native

### Cleaners

| Category | What it targets |
|---|---|
| Temporary Files | `/tmp`, `/var/tmp`, user temp directories |
| Application Caches | `~/Library/Caches` |
| System Logs | `~/Library/Logs`, `/Library/Logs`, `/var/log` |
| Homebrew Cache | Packages cached by `brew` |
| Docker Artifacts | Stopped containers, untagged images, orphaned volumes |
| iOS Backups | iPhone/iPad backups in `~/Library/Application Support/MobileSync/Backup` |
| macOS Updates | Old macOS update residues and installers |
| Downloads | Installer files (`.dmg`, `.pkg`) and large items in `~/Downloads` |
| App Orphans | Leftovers from apps no longer installed (extensions and helpers of installed apps count as installed; only items no installed app can own are pre-selected) |
| Xcode | DerivedData, archives, simulators |
| Development Artifacts | Go build cache and downloaded module cache |
| Project Artifacts | `node_modules`, `dist`, `target`, `.venv` … and files over 500MB, in the project paths a [profile](docs/CONFIGURATION.md#profiles--named-cleanup-bundles) points at |
| Time Machine Snapshots | Local Time Machine snapshots stored on disk |
| Trash | Files in the Trash waiting to be permanently removed |

## 🚀 Installation

### curl

```bash
curl -fsSL https://raw.githubusercontent.com/viniciussouzao/tidymymac/main/install.sh | sh
```

Downloads and installs the latest release to `/usr/local/bin` (falling back to
`$HOME/.local/bin` if that isn't writable, prompting for `sudo` otherwise).

```bash
# Install a specific version
curl -fsSL https://raw.githubusercontent.com/viniciussouzao/tidymymac/main/install.sh | TIDYMYMAC_VERSION=v1.1 sh

# Install to a custom directory
curl -fsSL https://raw.githubusercontent.com/viniciussouzao/tidymymac/main/install.sh | TIDYMYMAC_INSTALL_DIR=$HOME/bin sh
```

### Homebrew

```bash
brew install viniciussouzao/tap/tidymymac
```

### go install

```bash
go install github.com/viniciussouzao/tidymymac/cmd/tidymymac@latest
```

Make sure `$(go env GOPATH)/bin` is in your `PATH`.

### Build from source

```bash
git clone https://github.com/viniciussouzao/tidymymac
cd tidymymac
make build
./bin/tidymymac
```

> Requires Go 1.26+

## 🛠️ Usage

```bash
# Launch interactive TUI (dry-run, nothing is deleted)
tidymymac

# Launch the same TUI ready to actually delete the selected files
tidymymac execute

# Deprecated: still works, but prefer 'tidymymac execute' above
tidymymac --execute
```

### TUI Demo

<p align="center">
  <a href="https://viniciussouzao.github.io/tidymymac/">
    <img src="docs/images/tui-demo.gif" width="900" alt="TidyMyMac interactive TUI demo: dashboard scan, select all, review files, and dry-run summary"/>
  </a>
</p>

### CLI Demo

<p align="center">
  <a href="https://viniciussouzao.github.io/tidymymac/">
    <img src="docs/images/cli-demo.gif" width="900" alt="TidyMyMac CLI demo: targeted scan table, all-time stats, and explain system-data with safety badges"/>
  </a>
</p>

### 📋 Commands

#### `scan` — identify junk without deleting

```bash
# Interactive table (default)
tidymymac scan

# Scan specific categories only
tidymymac scan docker app-caches xcode

# Scan everything a profile bundles (categories + project paths)
tidymymac scan --profile dev

# Output as JSON or CSV
tidymymac scan --output json
tidymymac scan --output csv

# Include individual file paths in output
tidymymac scan --output json --detailed

# Concise human-readable report: totals + top 10 largest items per category
# (Docker is broken down by resource type: images, containers, volumes)
tidymymac scan --output table --detailed

# List every item instead of capping at 10 per category/group
tidymymac scan --output table --detailed --print-all

# Save output to a timestamped file
tidymymac scan --output csv --save

# Generate a shell cleanup script from scan results
tidymymac scan --generate-script

# Suppress progress output (useful in scripts)
tidymymac scan --output json --quiet
```

#### `clean` — delete junk files

```bash
# Preview what would be deleted (dry-run, default)
tidymymac clean

# Actually delete files
tidymymac clean --execute

# Clean specific categories
tidymymac clean docker app-caches --execute

# Clean everything a profile bundles
tidymymac clean --profile dev --execute

# Also delete the >500MB files found in a profile's project paths
# (reported by default, but never deleted without this flag)
tidymymac clean --profile dev --include-large-files --execute

# Use a previously saved detailed scan instead of re-scanning
tidymymac clean --from-file scan.json --execute

# Output cleanup result as JSON
tidymymac clean --output json

# Actually delete via JSON output, allowing genuinely privileged entries to prompt
# (requires a controlling terminal and terminal stderr; stdin may still carry
# --from-file -. Without them, the whole run fails before anything is deleted.)
tidymymac clean --execute --output json --prompt-sudo
```

#### `uninstall` — Smart Uninstall (remove one app + its leftovers)

Removes an application's `.app` bundle plus the support files, caches and preferences it
scattered under `~/Library`, scored by how confident TidyMyMac is that each item actually
belongs to it. Dry-run by default; destructive only with `--execute`, same as `clean`.
Without `--output`, it opens an interactive app picker and review screen. Use
`--output json` for machine-readable output.

```bash
# List every third-party application TidyMyMac can discover
tidymymac uninstall --list

# Preview removing an app by name (dry-run, machine-readable)
tidymymac uninstall Caffeine --output json

# Actually remove it, but only the entries TidyMyMac is fully confident about
tidymymac uninstall Caffeine --execute --output json

# Widen the removal to entries that need a human look too (still excludes data
# shared with other applications, e.g. Group Containers)
tidymymac uninstall Caffeine --execute --output json --min-confidence review

# Remove an App Store app (its bundle belongs to root): asks for your
# administrator password, and only the .app bundle is removed with it
tidymymac uninstall Caffeine --execute --output json --prompt-sudo

# Match by bundle identifier instead of display name
tidymymac uninstall net.domzilla.caffeine --output json

# If the same bundle identifier is installed in more than one location,
# choose the exact installation path shown by --list. Its shared Library
# leftovers stay in place while another copy remains.
tidymymac uninstall /Applications/Caffeine.app --output json
```

Other installations are checked during scanning and again before deleting
leftovers. If another copy exists or discovery fails, those files are preserved.
The TUI shows the reason during scanning; JSON includes `scan_warnings` and
sets `result.has_errors` to `true` for an incomplete scan, with a nonzero exit
status. The selected app bundle can still be removed if its safety checks pass.

An app installed from the App Store belongs to root. The interactive uninstall
asks for your administrator password (sudo's own prompt) to remove just that
`.app` bundle, then removes the leftovers in `~/Library` as you; with
`--output json`, pass `--prompt-sudo` to allow the prompt. If you decline, the
bundle and its leftovers are kept, and the summary offers a script with the
exact commands instead.

#### `profile` — bundle categories and project paths

A profile groups the categories you clean together with project directories to sweep for
regenerable junk (`node_modules`, `dist`, `target`, …) and oversized files.

```bash
# Build a profile
tidymymac profile create dev
tidymymac profile add-category dev development-artifacts
tidymymac profile add-path dev ~/projects/my-app

# Use it
tidymymac scan --profile dev
tidymymac clean --profile dev --execute

# Inspect and edit
tidymymac list profiles
tidymymac profile remove-path dev ~/projects/my-app
tidymymac profile delete dev
```

#### `protect` — paths no cleaner may ever delete

```bash
# Never delete anything under this path, whatever flags are passed
tidymymac protect --path ~/Documents/Work

tidymymac unprotect --path ~/Documents/Work
tidymymac list protected
```

See [docs/CONFIGURATION.md](docs/CONFIGURATION.md) for the full `~/.tidymymac/config.yaml`
reference — path matching rules, disabling categories by default, and profile behavior.

#### Other commands

```bash
tidymymac version          # Print version, commit, build date, platform, and Go version
tidymymac explain <topic>  # Explain a macOS storage topic (e.g. system-data)
tidymymac list categories  # List every category that can be scanned or cleaned
tidymymac history          # Show past cleanup runs
```

## 🏗️ Development

```bash
make build   # Compile binary to bin/tidymymac
make test    # Run tests with race detection
make run     # Build and run
make clean   # Remove build artifacts
```

## 🔒 Safety

TidyMyMac is designed with safety as the primary concern:

- ✅ **Dry-run by default**: scanning and reviewing never touches your files
- ✅ **Explicit confirmation required**: deletion only happens with `--execute`
- ✅ **Protected paths are a hard block**: anything in `protected_paths` is never deleted, and no CLI flag overrides it
- ✅ **AI model stores protected by default**: `~/.ollama/models` and `~/.cache/huggingface` are built-in protected paths, even with no config file
- ✅ **No silent operations**: every file is shown before removal
- ✅ **Errors are non-fatal**: a failure on one file won't stop the rest

## ⚙️ Configuration

Protected paths, categories disabled by default, and cleanup profiles all live in `~/.tidymymac/config.yaml`. The file is optional — see [docs/CONFIGURATION.md](docs/CONFIGURATION.md) for the full reference.

## 🩺 Troubleshooting

Running into empty scan results, permission issues, or other surprises? Check [docs/TROUBLESHOOTING.md](docs/TROUBLESHOOTING.md) — the most common one is a terminal missing **Full Disk Access** on macOS, which makes Trash and a few other categories report `0 B` even when they aren't empty.

## 📄 License

This project is licensed under the MIT License - see the LICENSE file for details.
