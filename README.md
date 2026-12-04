# wardreel

A source-available network video recorder for Windows, Linux and macOS, under
the PolyForm Noncommercial License 1.0.0.

wardreel records RTSP cameras (H.264 or H.265) to fragmented MP4 files indexed in
SQLite, with motion-triggered recording, retention management, WebRTC live view,
timeline playback, and an embedded web interface. See `docs/superpowers/specs/`.

## Run

Start wardreel in the foreground:

```bash
go run ./cmd/wardreel --data ./data
```

Or explicitly using the `serve` subcommand:

```bash
go run ./cmd/wardreel serve --data ./data --listen 0.0.0.0:8710
```

Options:

- `--data <folder>`: data folder for `wardreel.db` and the instance lock file (required)
- `--listen <addr>`: HTTP listen address (default `0.0.0.0:8710`)
- `--ffmpeg <path>`: path to the `ffmpeg` executable (optional; defaults to `ffmpeg` on `PATH`)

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
