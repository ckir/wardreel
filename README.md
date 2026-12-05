# wardreel

A source-available network video recorder for Windows, Linux and macOS, under
the PolyForm Noncommercial License 1.0.0.

wardreel records RTSP cameras (H.264 or H.265) to fragmented MP4 files indexed in
SQLite, with motion-triggered recording, retention management, WebRTC live view,
timeline playback, and an embedded web interface. See `docs/superpowers/specs/`.

## Install

Download prebuilt releases from GitHub Releases:

- **Archives (Linux, macOS, Windows):** `.tar.gz` (Linux/macOS) and `.zip` (Windows) archives for `amd64` and `arm64`, containing the self-contained `wardreel` binary, `LICENSE`, and `README.md`.
- **Linux packages (`.deb` / `.rpm`):** Available for `amd64` and `arm64`, installing `/usr/bin/wardreel`.
- **Windows installers (`.msi`):** Available for `amd64` and `arm64`, installing `wardreel.exe` into `C:\Program Files\wardreel\` and adding it to the system `PATH`.

> **FFmpeg (optional):** `FFmpeg` is optional and is never bundled or downloaded by `wardreel`. Install it separately on Windows, Linux, or macOS if you want motion detection, snapshots, or RTSP testing. Linux `.deb` and `.rpm` packages declare `Recommends: ffmpeg` so package managers can install it alongside `wardreel` if desired.
>
> **Unsigned builds:** Windows and macOS binaries and installers are currently unsigned and may trigger Windows SmartScreen or macOS Gatekeeper prompts on first run.

Verify downloads against `checksums.txt` from the same release before running:

```bash
sha256sum -c checksums.txt --ignore-missing
```

On Windows PowerShell:

```powershell
Get-FileHash -Algorithm SHA256 .\wardreel_<version>_windows_amd64.msi
```

## Run

Start wardreel in the foreground:

```bash
go run ./cmd/wardreel --data ./data
```

Or explicitly using the `serve` subcommand:

```bash
go run ./cmd/wardreel serve --data ./data --listen 0.0.0.0:8710
```

Print the installed build version:

```bash
wardreel version
```

Options:

- `--data <folder>`: data folder for `wardreel.db` and the instance lock file (required)
- `--listen <addr>`: HTTP listen address (default `0.0.0.0:8710`)
- `--ffmpeg <path>`: path to the `ffmpeg` executable (optional; defaults to `ffmpeg` on `PATH`)
- `--log-format text|json`: console log format (default `text`)
- `--log-level debug|info|warn|error`: log level at startup; overrides the level saved from the web UI (default: the saved level, else `info`)

Logs go to the console and to `<data>/logs/wardreel.log` (JSON lines, rotated
at 10 MiB, five files kept). The web UI's Logs page shows recent lines, and
System > Logging changes the level without a restart.

Upgrading from v0.1.0 migrates the database to schema 2; v0.1.0 cannot open a
data folder after that.

On first run, wardreel prints a one-time setup code to the console. Open the
web UI at the listen address and enter that setup code to create the
administrator password. Stop with Ctrl+C or `SIGTERM`.

## Maintenance commands

Rebuild the segment index from recordings on disc (or rebuild a fresh database
from an existing recordings folder):

```bash
go run ./cmd/wardreel reindex --data ./data
go run ./cmd/wardreel reindex --data ./data --new-database --storage ./recordings
```

Clear the administrator password and all active sessions so the next start
prints a new one-time setup code:

```bash
go run ./cmd/wardreel reset-admin --data ./data
```

## Develop

Go 1.26 or newer. `ffmpeg` and `ffprobe` on `PATH` are recommended; without
them tests that require FFmpeg are skipped.

```bash
go build ./cmd/wardreel
go test ./...
CGO_ENABLED=1 go test -race ./...
```

## Licence

PolyForm Noncommercial License 1.0.0: free for any noncommercial purpose;
commercial use is not licensed. See `LICENSE`. Dependencies are listed in
`go.mod`; only permissive licences are accepted, and their own licences still
apply to them.
