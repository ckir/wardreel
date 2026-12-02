# wardreel

A source-available network video recorder for Windows, Linux and macOS, under
the PolyForm Noncommercial License 1.0.0.

wardreel is at an early stage. Today it records one RTSP camera (H.264 or
H.265) to fragmented MP4 files. A database, motion detection, a web interface
and live view are planned; see `docs/superpowers/specs/`.

## Record a camera

```bash
go run ./cmd/wardreel record --url rtsp://user:password@camera/stream --out ./recordings --camera front
```

Files are written to `./recordings/front/YYYY/MM/DD/HH/`, one per minute. Stop
with Ctrl+C.

## Develop

Go 1.26 or newer. The tests need `ffmpeg` and `ffprobe` on `PATH`; without
them the tests that record video are skipped.

```bash
go test ./...
```

## Licence

PolyForm Noncommercial License 1.0.0: free for any noncommercial purpose;
commercial use is not licensed. See `LICENSE`. Dependencies are listed in
`go.mod`; only permissive licences are accepted, and their own licences still
apply to them.
