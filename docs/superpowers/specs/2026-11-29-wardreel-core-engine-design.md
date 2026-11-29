# wardreel sub-project 1: core engine, minimal web UI and motion detection

Date: 2026-11-29
Status: design approved section by section; awaiting review of this written spec

## 1. Purpose

wardreel is an open network video recorder (NVR), MIT licensed, that runs natively on Windows, Linux and
macOS. It is for anyone who wants an open NVR with the feature breadth of commercial desktop NVRs, and it
aims to go beyond existing open NVRs.

wardreel is written independently. No vendor code, assets or branding are used. A commercial NVR installer is
kept locally, outside version control, only as a reference for how such products behave to a user.

This spec covers sub-project 1 only.

## 2. The whole project and where this fits

| # | Sub-project | In this spec |
|---|---|---|
| 1 | Core engine, minimal web UI, motion detection with pre-trigger recording | Yes |
| 2 | (folded into 1) | - |
| 3 | AI object detection | No |
| 4 | Alerts and actions | No |
| 5 | ONVIF: discovery, stream lookup, PTZ, camera events | No |
| 6 | Users and permissions, TLS, remote access | No |
| 7 | Schedules and profiles | No |
| 8 | Polished UI, mobile clients, installers and service registration | No |

Each later sub-project gets its own spec, written when the code it builds on exists.

## 3. Decisions already made

| Decision | Choice | Reason |
|---|---|---|
| Starting point | New single binary embedding MIT media libraries in-process; no external relay process | No helper processes to supervise on three operating systems; direct access to every keyframe |
| Language | Go | `gortsplib`, `mediacommon` and `pion/webrtc` are MIT and mature; simple cross-compilation |
| Recording path | No FFmpeg, no re-encoding | Keeps the binary MIT and recording cheap |
| Motion decode | FFmpeg as a separate child process, fed by Go, behind a `FrameSource` interface | No mature permissive pure-Go H.264/H.265 decoder exists; the interface allows replacement later |
| ONVIF | Not in sub-project 1 | Owner decision; cameras are added by RTSP address |
| Web UI | Static pages embedded in the binary, no front-end build step | The polished UI is sub-project 8 |
| SQLite driver | Pure Go | Cross-compiles without a C toolchain |

## 4. Scope

In scope:

- Add, edit and remove cameras by RTSP address (main stream, optional sub-stream).
- Continuous recording and motion-triggered recording with pre-trigger and post-trigger periods.
- Retention by age, by size and by a free-space floor.
- Live view in a browser over WebRTC.
- Timeline and playback of recordings in a browser.
- Motion detection with user-drawn zones and sensitivity settings.
- One administrator account.
- HTTP JSON API used by the web UI.

Out of scope (later sub-projects): ONVIF, PTZ, AI detection, alerts, multiple users, TLS, schedules, mobile
clients, installers, running as an operating-system service, transcoding.

Accepted limitations:

- H.265 live view and playback work only in browsers that play H.265 natively. H.265 cameras record correctly
  regardless.
- The release is for a trusted local network: plain HTTP only.
- Motion detection requires FFmpeg to be installed by the user. Recording and live view do not.

## 5. Architecture

One Go program. All components run in-process except the FFmpeg children used for motion decoding.

| Component | Responsibility | Depends on |
|---|---|---|
| `config` | Cameras and settings in SQLite, edited through the API | SQLite |
| `ingest` | One RTSP client per camera stream, with reconnect and backoff | `gortsplib` |
| `ringbuf` | Per-camera in-memory buffer of recent compressed video, grouped by keyframe | `ingest` |
| `recorder` | Writes fMP4 segments without re-encoding, in continuous or motion mode | `ringbuf`, `mediacommon` |
| `index` | SQLite record of segments and motion events | SQLite |
| `retention` | Deletes the oldest segments by age, size and free-space floor | `index` |
| `framesource` | Interface yielding small greyscale frames; first implementation supervises FFmpeg | `ringbuf` |
| `motion` | Background differencing with zones and sensitivity; emits start and stop events | `framesource` |
| `live` | WebRTC live view | `ringbuf`, `pion/webrtc` |
| `api` | HTTP JSON API, recording file serving, session handling | all of the above |
| `webui` | Static pages embedded in the binary | `api` |

Rules that every component obeys:

1. **Single source.** `ringbuf` is the only place video enters the rest of the system. There is one RTSP
   connection per configured stream (so two for a camera with a sub-stream) and no consumer opens its own.
   All streams are stamped by the same server clock.
2. **Degradation.** If FFmpeg is missing or a child dies, motion is reported unavailable and cameras in motion
   mode record continuously until it returns. Recording and live view never depend on FFmpeg.
3. **Isolation.** A slow consumer drops its own data. It never blocks `ingest` or `recorder`.
4. **API only.** The web UI talks to the server only through the HTTP API.

## 6. Data flow and storage

### 6.1 Flow for one camera

1. `ingest` connects over RTSP and receives compressed video. Each frame is stamped with the server's
   monotonic clock on arrival. The camera's clock is not trusted.
2. Frames enter `ringbuf`, which keeps the most recent 15 seconds by default, grouped by keyframe. The length
   is configurable per camera. Two invariants hold:
   - It always retains at least two complete keyframe groups, growing past the configured length if the
     camera's keyframe interval is long, up to a byte cap (default 64 MiB per stream). At the cap the oldest
     group is dropped and the camera's status reports that the pre-trigger period cannot be met.
   - Configured length is at least pre-trigger period + motion start delay + motion lag bound (section 7.1).
     The API rejects settings that break this.
3. `recorder`, `live` and `framesource` each read from `ringbuf` independently.
4. RTSP transport is TCP (interleaved) by default, configurable per stream.

### 6.2 Recording

- Format: fragmented MP4, one fragment per keyframe group, video copied without re-encoding.
- A new segment file starts on the first keyframe after 60 seconds. Every segment file is self-contained
  (carries its own initialisation data) and playable on its own.
- Path: `<storage>/<camera-id>/YYYY/MM/DD/HH/<start-time-UTC>.mp4`.
- Continuous mode writes everything. Motion events are still indexed.
- Motion mode: on motion start the recorder writes from the keyframe at or before (event start minus
  pre-trigger minus motion lag bound), taken from `ringbuf`, and continues until motion stop plus the
  post-trigger period. Defaults: pre-trigger 5 seconds, post-trigger 10 seconds. Motion is detected on the
  sub-stream but the main stream is what is recorded; the two are related only through server arrival time.
- Audio is recorded when the camera's audio codec can be stored in fMP4 unmodified. Otherwise it is dropped
  and the camera's status says so.
- A codec or resolution change closes the current segment and starts a new one.

### 6.3 Database

One SQLite file in WAL mode, with a schema version and forward-only migrations. All writes go through a single
writer.

| Table | Contents |
|---|---|
| `settings` | Global settings, administrator credential hash, schema version |
| `cameras` | Name, enabled flag, recording mode, retention limits, motion settings |
| `streams` | Per camera: role (main or sub), RTSP address, credentials |
| `zones` | Per camera: polygon points as fractions of picture size, include or exclude |
| `segments` | Camera, file path, start time (UTC), duration (monotonic), size, state (open, closed, damaged) |
| `events` | Camera, zone, start, end, peak score |

A segment row is written when its file opens and completed when it closes. At start-up, rows still marked open
are repaired from the file's actual contents.

At start-up the index is also reconciled with the disc: a row whose file is missing is removed, and a file
with no row is added.

The files on disc are the source of truth for recordings. `wardreel reindex` rebuilds the `segments` table from
them. Motion events cannot be rebuilt. The data folder holds a lock file while wardreel is serving; `reindex`
and a second server instance refuse to run while it is held.

### 6.4 Retention

Per camera: maximum age and maximum total size. Per storage folder: minimum free space. A periodic task
(default every 60 seconds) deletes the oldest segments first, file before row. It runs immediately when free
space reaches the floor.

- The segment currently being written is never deleted.
- A file that cannot be deleted because it is in use is skipped and retried on the next run. On Windows,
  segment files are opened for reading with delete sharing so playback does not block retention.
- Motion events older than the camera's maximum age are deleted in the same task, so the database does not
  grow without bound.

### 6.5 Playback

The API returns segments and events for a camera and time range and serves segment files with HTTP range
requests. Files are addressed by segment identifier, never by path. The browser plays the files directly, one
after another; a brief pause between consecutive files is accepted in this release. The segment currently
being written is not offered for playback until it closes.

## 7. Motion detection

### 7.1 Frames

- Source: the sub-stream if configured, otherwise the main stream.
- Go copies compressed video from `ringbuf` into a bounded queue and from there into the FFmpeg child's
  standard input (Annex-B). Go is the only RTSP client; FFmpeg never connects to the camera.
- The queue is bounded by duration: it never holds more than 1 second of video (the "motion lag bound").
  When it is full, everything up to the next keyframe is dropped.
- FFmpeg scales to greyscale, default 320 pixels wide at 5 frames per second, and writes y4m to standard
  output. Each frame is self-delimited, so a resolution change cannot desynchronise the pipe.
- y4m carries no timestamps, so a decoded frame is stamped with the server clock when it is read from the
  pipe. Because the queue is bounded, that stamp is late by at most the motion lag bound plus decode time.
  The recorder compensates by reaching back the extra motion lag bound (section 6.2). Exact frame-to-source
  matching is not attempted.
- Per-camera mode: full decode (default) or keyframe-only (low power; detection delay then follows the
  camera's keyframe interval).

### 7.2 Detection

- Each frame is compared with a slowly updating background picture. Pixels differing by more than the pixel
  threshold are counted as changed.
- Zones are polygons stored as fractions of the picture size. Only included areas, minus excluded areas, are
  counted. A camera with no zones uses the whole picture.
- Two sensitivity settings per camera: pixel threshold, and the share of the zone that must change.
- Motion starts when the threshold has held for 0.5 seconds and stops after 5 seconds of quiet. Both are
  configurable.
- If nearly the whole picture changes at once, the background is reset and no event is raised.

Defaults, all configurable per camera:

| Setting | Default |
|---|---|
| Pixel threshold | 25 of 255 grey levels |
| Share of zone that must change | 1% |
| Background update | Running average, weight 0.05 per frame |
| Global-change reset | More than 80% of the whole picture changed in one frame |
| Start delay / stop quiet time | 0.5 s / 5 s |

These are starting values to be tuned against real footage during implementation.

### 7.3 Output

`motion` emits start and stop events carrying camera, zone, time and peak score. `recorder` and `index` consume
them. No other component knows how motion was detected, so later event sources (AI detection, camera-side
events) can be added as further producers of the same events.

### 7.4 FFmpeg handling

- Lookup order: configured path, then the system `PATH`. wardreel never downloads FFmpeg.
- The system page shows the version found, or that motion detection is unavailable and how to install FFmpeg.
- One child per camera with motion enabled, restarted with increasing delay if it exits.
- Children must not outlive wardreel: a job object on Windows; closure of standard input elsewhere.

### 7.5 To be measured

CPU cost per camera in both decode modes on each operating system. No target is set until real figures exist.
Measurements follow the project's timing discipline: run at top level, twice, quoting the warm figure and the
spread, with uncontrolled background load stated.

## 8. API and web UI

### 8.1 Running

`wardreel` starts in the foreground with a data folder and a listen address (default `0.0.0.0:8710`).
Sub-commands: `wardreel` (serve) and `wardreel reindex`.

### 8.2 Access control

- On first run wardreel prints a one-time setup code to its console. Creating the administrator password
  requires that code.
- The password is stored as an argon2id hash.
- Login returns a session cookie (`HttpOnly`, `SameSite=Strict`, 30-day lifetime, revoked on logout). Every
  route except setup and login requires a valid session.
- Requests that change state must also carry an `Origin` header matching the server's own address; others
  are rejected. This blocks cross-site request forgery.
- Failed logins are rate limited: after 5 failures from one address, further attempts from it are refused
  for 1 minute.
- Camera credentials are stored in the database, are never returned by the API and are removed from logs.
  They are not encrypted at rest; the data folder's file permissions protect them.
- Plain HTTP only.

### 8.3 HTTP API (JSON, under `/api/v1`)

| Area | Operations |
|---|---|
| Setup and login | First-run setup, login, logout |
| Cameras | Add, edit, remove, list; test an RTSP address before saving |
| Camera status | Connection state, codec, resolution, bitrate, last error, motion availability |
| Zones and motion settings | Read and replace per camera |
| Timeline | Segments and motion events for a camera and time range |
| Recordings | Segment files with range requests |
| Live view | WebRTC offer and answer exchange per camera |
| Snapshot | A current still picture per camera, for the zone editor (requires FFmpeg) |
| System | Storage use, free space, FFmpeg status, version |
| Status stream | Server-sent events for camera and motion state changes |

Conventions and limits:

- Times are UTC in RFC 3339 format.
- A timeline request covers at most 24 hours per call.
- Live view: at most 4 simultaneous viewers per camera by default (configurable); further requests are refused
  with a clear error.
- Live view connects on the local network only: no STUN or TURN servers are used.
- Live view carries video only when the camera's audio codec is not one WebRTC supports in browsers.
- Live view of H.264 streams that use B-frames is not supported by browsers; the camera's status reports it.

### 8.4 Web UI

- Cameras: list with status; add or edit form with a "test connection" button.
- Live: grid of all cameras; click to enlarge one.
- Camera view: live picture, a timeline for the chosen day with motion marked, click-to-play recordings.
- Zone editor: draw include and exclude polygons over a snapshot; sensitivity sliders; live motion-level meter.
- System: storage, retention settings, FFmpeg status.

## 9. Error handling

Recording survives everything it can. Every failure appears in the camera's or system's status, not only in a
log.

| Failure | Behaviour |
|---|---|
| Camera unreachable or drops | Segment closed cleanly. Reconnect with delay growing from 1 to 60 seconds. Gap visible on the timeline. |
| Codec or resolution change | Segment closed, new one started. |
| Free space at the floor | Retention runs at once. If it cannot free enough, recording pauses with a status error and resumes automatically when space returns. |
| Segment write error | Segment closed and marked damaged; a new one is attempted. |
| Storage folder missing or unwritable (unplugged drive, lost network share) | At start-up wardreel still starts, with recording paused and a system status error. Mid-run it is treated as repeated write errors: recording pauses and retries every 10 seconds. Live view continues. |
| FFmpeg missing or child dies | Restart with increasing delay. Motion reported unavailable; motion-mode cameras record continuously meanwhile. |
| Slow browser or decoder | That consumer drops its own data. |
| System clock jump | Durations use the monotonic clock. The timeline tolerates overlapping or out-of-order wall-clock times. |
| Crash or power loss | Open segments repaired at start-up from file contents. |
| Database damaged | wardreel refuses to start and says why. Nothing is deleted automatically. `wardreel reindex` rebuilds segments. |
| Normal shutdown | Segments closed and FFmpeg children stopped before exit. |

Logs are structured, tagged per camera, with credentials removed.

## 10. Testing

- **Unit:** ring buffer, segment splitting, retention selection, zone masks, motion maths on synthetic frames,
  debounce timing, y4m parsing.
- **Pipeline:** an in-process RTSP test server plays a sample clip into the real pipeline writing to a
  temporary folder. Checks: segments are valid, index rows match files, a motion-triggered recording contains
  the pre-trigger period.
- **Fault:** camera dropped mid-stream, FFmpeg child killed, free-space floor reached, wardreel killed
  mid-segment and restarted. Each maps to a row in section 9.
- **API:** every route, including rejection of requests without a session.
- **UI:** one automated browser test: setup, login, add a camera, see live video.
- **Sample clips:** generated from synthetic test patterns in H.264 and H.265. No third-party footage.
- **Continuous integration:** GitHub Actions on Windows, Linux and macOS with FFmpeg installed. Without
  FFmpeg, tests that need it are skipped with a message.

## 11. Licensing

- wardreel's own code is MIT.
- Embedded libraries confirmed MIT on 2026-11-29: `bluenviron/gortsplib`, `bluenviron/mediacommon`,
  `pion/webrtc`. Every further dependency's licence is checked before it is added and recorded in the
  repository.
- FFmpeg is a separate program the user installs. wardreel does not link, bundle or download it.
- The name "wardreel" was checked against GitHub accounts, repository names and a web search on 2026-11-29.
  Trademark registers, domain names and package registries were not checked and should be before the first
  public release.

## 12. Open items carried forward

- Motion detection CPU cost (section 7.5).
- Which camera audio codecs can be stored in fMP4 unmodified by the chosen library; to be established against
  the library when implementation starts.
- Name clearance beyond GitHub and web search (section 11).
