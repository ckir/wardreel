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
   mode follow their fallback setting (section 6.6) until it returns: by default they record continuously,
   within a cap. Recording and live view never depend on FFmpeg.
3. **Isolation.** A slow consumer drops its own data. It never blocks `ingest` or `recorder`.
4. **API only.** The web UI talks to the server only through the HTTP API.

## 6. Data flow and storage

### 6.1 Flow for one camera

1. `ingest` connects over RTSP and receives compressed video. Each frame is stamped with the server's
   monotonic clock on arrival. The camera's wall clock is not trusted. Two kinds of time are kept apart:
   - **Arrival time** (server clock) places video on the timeline, in the index and against motion events.
   - **Media time** inside a segment file (frame durations, and the decode/presentation offset of B-frames)
     comes from the RTP timestamps, anchored to arrival time when the RTSP session starts. If the two drift
     apart by more than 1 second, the segment is closed at the next keyframe and the new one re-anchored.
2. Frames enter `ringbuf`, which keeps the most recent 15 seconds by default, grouped by keyframe. The length
   is configurable per camera. Two invariants hold:
   - It always retains at least two complete keyframe groups, growing past the configured length if the
     camera's keyframe interval is long, up to a byte cap (default 64 MiB per stream). At the cap the oldest
     group is dropped and the camera's status reports that the pre-trigger period cannot be met.
   - Configured length is at least pre-trigger period + motion start delay + motion lag bound (section 7.1).
     The API rejects settings that break this for full-decode mode, where the bound is a constant. In
     keyframe-only mode the bound depends on the camera's keyframe interval, which is known only once the
     stream is running; there the check is made at run time and a shortfall is reported as the "pre-trigger
     cannot be met" warning.
3. `recorder`, `live` and `framesource` each read from `ringbuf` independently.
4. RTSP transport is TCP (interleaved) by default, configurable per stream.

### 6.2 Recording

- Format: fragmented MP4, one fragment per keyframe group, video copied without re-encoding.
- A new segment file starts on the first keyframe after 60 seconds. Every segment file is self-contained
  (carries its own initialisation data) and playable on its own.
- Path: `<storage>/<camera-id>/YYYY/MM/DD/HH/<YYYYMMDD>T<HHMMSS>Z-<suffix>.mp4`, where the time is the
  segment's UTC start and `<suffix>` is a short random token. A fallback segment (section 6.6) has `-fb`
  before `.mp4`, so the flag survives a `reindex`. The name contains no characters that are illegal on
  Windows. Files are created exclusively (creation fails if the name exists), so a clock that
  jumps backwards can never overwrite earlier footage.
- Per camera the recorder is a single state machine. It is recording while any motion event is active or the
  post-trigger period is running. Overlapping events from several zones extend the same recording.
- A motion recording always ends at the end of a keyframe group (the post-trigger period is extended to the
  next keyframe), and always begins on a keyframe. A reach-back starts at the later of: the keyframe at or
  before its target time, and the first keyframe after the last frame already written. Nothing is written
  twice and no recording starts mid-group.
- Continuous mode writes everything. Motion events are still indexed.
- An event's start time is the stamp of the first frame that exceeded the threshold, not the moment the start
  delay elapsed.
- Motion mode: on motion start the recorder writes from the keyframe at or before (event start minus
  pre-trigger minus motion lag bound), taken from `ringbuf`, and continues until motion stop plus the
  post-trigger period. Defaults: pre-trigger 5 seconds, post-trigger 10 seconds. Motion is detected on the
  sub-stream but the main stream is what is recorded; the two are related only through server arrival time.
- Audio is recorded when the camera's audio codec can be stored in fMP4 unmodified. Otherwise it is dropped
  and the camera's status says so.
- A codec or resolution change closes the current segment and starts a new one.

### 6.3 Database

One SQLite file in WAL mode, with a schema version and forward-only migrations. All writes go through a single
writer. The database lives in the data folder, which must be on a local disc; the storage folder for
recordings is configured separately and may be a network share.

| Table | Contents |
|---|---|
| `settings` | Global settings, administrator credential hash, schema version |
| `sessions` | Session token hash, created, expires (sessions survive a restart) |
| `cameras` | Name, enabled flag, removed flag, recording mode, retention limits, motion settings |
| `streams` | Per camera: role (main or sub), RTSP address without credentials, user name, password, transport |
| `zones` | Per camera: name, polygon points as fractions of picture size, include or exclude |
| `segments` | Camera, file path, start time (UTC), duration, size, state (open, closed, damaged), fallback flag |
| `events` | Camera, zone name (copied, so deleting a zone keeps its history), start, end, peak score |

Segment identifiers are not stable across a `reindex`; nothing stored refers to a segment by identifier.
Events relate to recordings by camera and time only.

A segment row is written when its file opens and completed when it closes. At start-up, rows still marked open
are repaired: the file is scanned and truncated after its last complete fragment.

**Storage marker.** When a storage folder is first configured, wardreel writes a marker file in it holding a
random identifier that is also stored in the database. If the marker is absent or different (an unmounted
drive leaving an empty mount point, a wrong folder), the storage is treated as missing (section 9): nothing is
written there and no reconciliation runs. The marker is checked at start-up, before every new segment file is
created, and by every retention run, so a drive that disappears mid-run leaving a writable empty folder is
caught within one segment.

With the marker present, the index is reconciled with the disc: a row whose file is missing is removed, and a
file with no row is added. This runs at start-up and again whenever missing storage returns, together with
the repair of open segments.

The files on disc are the source of truth for recordings. `wardreel reindex` rebuilds the `segments` table from
them. If the database is unusable, `wardreel reindex --new-database --storage <folder>` sets it aside and
creates a fresh one. It adopts the marker already in that storage folder and recreates each camera found
there as a disabled placeholder named after its folder. Motion events and camera settings cannot be rebuilt.

Every sub-command (serve, `reindex`, `reset-admin`) takes the same exclusive operating-system file lock in the
data folder for as long as it runs, and refuses to start if another holds it. The system releases the lock if
the process dies.

**Camera changes.** Editing a camera's streams restarts that camera's pipeline, closing its current segment.
Removing a camera stops its pipeline and marks it removed: its recordings stay visible and age out through
retention under its last settings, and the camera row is purged when none remain. The remove request can
instead ask for the recordings to be deleted at once.

### 6.4 Retention

Per camera: maximum age and maximum total size. Per storage folder: minimum free space. A periodic task
(default every 60 seconds) deletes segments, file before row. Free space is also checked every 10 seconds and
before each new segment file is created; reaching the floor runs retention at once.

Each run applies its rules in this order, oldest first within each:

1. Per camera, fallback segments beyond the fallback cap (section 6.6).
2. Per camera, segments older than the maximum age.
3. Per camera, segments beyond the maximum total size.
4. If free space is at the floor: closed fallback segments across all cameras.
5. If free space is still at the floor: every camera currently writing fallback footage is paused
   (section 6.6) and its open fallback segment is closed. Step 4 is then applied again, so those
   just-closed fallback segments are deleted too. This happens before any normal segment is considered, so
   no fallback footage outlives a normal segment deleted at the floor, and fallback writing can never be
   what consumes space freed in step 6.
6. If free space is still at the floor and some camera is recording normally (continuous mode, or motion
   mode with motion detection available): normal segments across all cameras, only until free space is just
   above the floor. This step never frees as far as the resume margin, so cameras paused in step 5 stay
   paused while the recorder is running at its floor.

- The segment currently being written is never deleted.
- A file that cannot be deleted because it is in use is skipped and retried on the next run. On Windows,
  segment files are opened for reading with delete sharing so playback does not block retention. Space held
  by a deleted file that is still being played is counted as freed only once it is actually released.
- Motion events older than the camera's maximum age are deleted in the same task, so the database does not
  grow without bound.

### 6.5 Playback

The API returns segments and events for a camera and time range and serves segment files with HTTP range
requests. Files are addressed by segment identifier, never by path. The browser plays the files directly, one
after another; a brief pause between consecutive files is accepted in this release. The segment currently
being written is not offered for playback until it closes.

### 6.6 Fallback recording while motion detection is unavailable

Applies to cameras in motion mode when motion detection is unavailable for any reason.

- Per-camera setting: record continuously (default) or pause recording.
- Segments written in this state carry the fallback flag.
- Cap per camera: fallback footage is limited to the most recent 24 hours (configurable) and, if the camera
  has a size limit, to 25% of that limit. Beyond the cap, retention deletes that camera's oldest fallback
  segments, so fallback footage replaces itself and not normal recordings.
- At the free-space floor, retention deletes closed fallback segments first, oldest first across all cameras,
  before any normal segment. If none remain and writing would breach the floor, fallback recording pauses for
  that camera; normal recordings are not deleted to make room for fallback footage. A fallback paused at the
  floor resumes only when free space exceeds the floor by a resume margin (default 1 GiB), so it cannot cycle
  between writing and deleting its own last segment.
- Motion detection counts as unavailable when FFmpeg is missing or fails its start-up probe, or when the
  camera's child has returned no frame for the watchdog period. It counts as returned only after the child
  has delivered frames continuously for 30 seconds. A child that restarts and hangs again therefore never
  ends the fallback.
- When motion detection returns: a camera that is writing fallback footage closes that segment at the next
  keyframe and returns to motion mode; a camera whose fallback is paused (by setting or at the floor) returns
  to motion mode at once. Existing fallback segments stay until the cap or normal retention removes them.
- Status shows, per affected camera, that motion is unavailable and why, and either "continuous fallback"
  with its start time and usage against the cap, or "paused". The cameras and system pages show a warning.

Known gaps, accepted for this release: a recorder already at the free-space floor whose cameras have no size
limits pauses fallback at once, so the outage is not recorded; and an outage unnoticed for longer than the cap
loses its earliest footage. There are no alerts until sub-project 4. The 24 hours and 25% are unmeasured
starting values.

### 6.7 Seeking

Seeking inside a segment must work in current Chrome, Firefox and Safari. Whether browsers seek correctly in
the fragmented files as written is unverified (section 12). If they do not, closed segments are finalised
with the index data browsers need, or the UI plays them through Media Source Extensions; the choice is made
by experiment at the start of implementation.

## 7. Motion detection

### 7.1 Frames

- Source: the sub-stream if configured, otherwise the main stream.
- Go copies compressed video from `ringbuf` into a bounded queue and from there into the FFmpeg child's
  standard input (Annex-B). Go is the only RTSP client; FFmpeg never connects to the camera. The stream's
  parameter sets (SPS and PPS, plus VPS for H.265), which cameras may send only in the RTSP session
  description, are written before the first keyframe and again after every drop.
- The queue is bounded by duration: it never holds more than 1 second of video. When it is full, everything
  up to the next keyframe is dropped. A dedicated writer moves data from the queue to the pipe, so a child
  that stops reading blocks only that writer.
- The "motion lag bound" is 2 seconds by default: the 1 second queue plus 1 second allowed for the operating
  system's pipe buffer and FFmpeg's own buffering and decode time. It is a design target, not a quantity
  wardreel can measure exactly at run time: the queue limit and the watchdog (section 7.4) guard it, and the
  motion-lag test in section 10 checks it on each operating system. If that test shows the target is not
  met, the default bound is raised to the measured figure. The difference between frames fed and frames
  returned is published as a status counter for diagnosis only; it triggers nothing, because a decoder may
  legitimately hold or discard frames.
- FFmpeg scales every decoded frame to a fixed greyscale size (default 320x180, both dimensions fixed when the
  child starts) and writes y4m to standard output with frame-rate conversion disabled. A y4m frame's size
  comes from the stream header, not the frame, so the fixed size is what keeps the pipe in step. Any change
  in the source's codec or resolution restarts the child.
- Go reduces the decoded frames to the analysis rate (default 5 per second) using its own clock. FFmpeg's
  frame-rate filter is not used: raw video on standard input carries no reliable timing, so that filter
  would act on a guessed rate.
- y4m carries no timestamps, so a decoded frame is stamped with the server clock when it is read from the
  pipe. Because the queue is bounded, that stamp is late by at most the motion lag bound, which is defined to
  include an allowance for decode time. The recorder compensates by reaching back that much (section 6.2).
  Exact frame-to-source matching is not attempted.
- Per-camera mode: full decode (default) or keyframe-only (low power). In keyframe-only mode the motion lag
  bound is the camera's measured keyframe interval plus 1 second, motion starts on a single frame over the
  threshold (the start delay does not apply), and the ring-buffer invariant in section 6.1 uses that larger
  bound.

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

- Lookup order: a path given on the command line at start-up, then the system `PATH`. The path cannot be
  changed through the API, so a stolen session cannot make wardreel run another program. wardreel never
  downloads FFmpeg.
- At start-up wardreel runs the found FFmpeg once to read its version and confirm it has H.264 and H.265
  decoders. The system page shows the result, or that motion detection is unavailable and how to install
  FFmpeg. A missing H.265 decoder disables motion only for H.265 cameras.
- Arguments are passed as a list, never through a shell, and contain no user-supplied text.
- One child per camera with motion enabled, restarted with increasing delay if it exits.
- The child's error output is always drained (and kept, rate limited, in the log) so a full pipe cannot
  stall it.
- Watchdog: while the camera's stream is connected, if no frame has come back for the watchdog period, the
  child is killed and restarted. The period is elapsed time on the monotonic clock since the last returned
  frame, not a count of successful writes, so a child that stops reading its input is still caught and a
  system clock change has no effect. It is 10 seconds in full
  decode mode, and the larger of 10 seconds and three keyframe intervals in keyframe-only mode.
- Snapshots for the zone editor use a separate one-shot FFmpeg run that decodes the newest keyframe from
  `ringbuf` to a JPEG. At most one runs per camera at a time, with a 5 second timeout, and the result is
  reused for 5 seconds. It works whether or not motion detection is enabled for that camera.
- Children must not outlive wardreel, including a hung child and a wardreel that crashes:
  - Windows: a job object that kills its processes when wardreel's handle closes.
  - Linux: the parent-death signal.
  - macOS, which has neither: closure of standard input ends a healthy child; in addition wardreel records
    each child's process identifier in the data folder and, at start-up, terminates any recorded process that
    is still an FFmpeg it started.
  - On normal shutdown every child, including a snapshot run, is killed if it has not exited within 2 seconds.

### 7.5 To be measured

CPU cost per camera in both decode modes on each operating system. No target is set until real figures exist.
Measurements follow the project's timing discipline: run at top level, twice, quoting the warm figure and the
spread, with uncontrolled background load stated.

## 8. API and web UI

### 8.1 Running

`wardreel` starts in the foreground with a data folder and a listen address (default `0.0.0.0:8710`).
Sub-commands: `wardreel` (serve), `wardreel reindex` and `wardreel reset-admin`. `reset-admin` clears the
administrator password and every session, so the next start prints a new setup code; it needs access to the
data folder, not the network.

### 8.2 Access control

- On first run wardreel prints a one-time setup code to its console. Creating the administrator password
  requires that code. The code is random with at least 128 bits of entropy, works once, and setup attempts
  are rate limited like logins. Once an administrator exists the setup route is disabled until `reset-admin`
  is run.
- The password is stored as an argon2id hash.
- Login returns a session cookie (`HttpOnly`, `SameSite=Strict`, 30-day lifetime, revoked on logout). Every
  route except setup and login requires a valid session.
- A state-changing request that carries an `Origin` header is rejected unless that origin's host and port
  equal the request's own `Host` header. A request with no `Origin` header (a non-browser client) is allowed
  on its session alone. This blocks cross-site request forgery whatever address the server is reached by.
- Failed logins are rate limited: after 5 failures from one address, further attempts from it are refused
  for 1 minute. The address is the connection's own; forwarded-address headers are ignored because running
  behind a reverse proxy is not supported in this release. IPv6 addresses are grouped by their /64 prefix.
  The table of addresses is bounded; when full, its oldest entry is evicted and a global limit of 10 failed
  logins per minute applies as a backstop. At most 2 password hashes are computed at once so login attempts
  cannot exhaust the processor.
- An RTSP address entered with a user name and password embedded has them moved into the separate credential
  fields before it is stored. The connection test accepts only `rtsp` and `rtsps` addresses, times out after
  10 seconds, and runs one test at a time.
- Camera credentials are stored in the database, are never returned by the API and are removed from logs.
  They are not encrypted at rest; the data folder's file permissions protect them.
- Plain HTTP only.

### 8.3 HTTP API (JSON, under `/api/v1`)

| Area | Operations |
|---|---|
| Setup and login | First-run setup, login, logout |
| Cameras | Add, edit, remove, list; test an RTSP address before saving |
| Camera status | Connection state, codec, resolution, bitrate, last error; recording state (recording, idle, paused for storage, continuous fallback with start time and usage against the cap, fallback paused by setting, fallback paused at the floor); motion state (disabled, active, quiet, unavailable and why); warnings (pre-trigger cannot be met, audio not recorded, live view unsupported, fallback in effect); counters (reconnects, motion frames dropped, FFmpeg restarts) |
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
- Live view connects on the local network only: no STUN or TURN servers are used. The server offers its
  addresses on every network interface.
- Live view of H.265 needs a browser that accepts H.265 over WebRTC, which is rarer than H.265 file playback.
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
| FFmpeg missing, child dies or hangs | Restart with increasing delay (a hung child is killed by the watchdog first). Motion reported unavailable; motion-mode cameras follow their fallback setting within its cap (section 6.6). |
| Slow browser or decoder | That consumer drops its own data. |
| System clock jump | Durations use the monotonic clock. The timeline tolerates overlapping or out-of-order wall-clock times. |
| Crash or power loss | Open segments repaired at start-up from file contents. |
| Database damaged | wardreel refuses to start and says why. Nothing is deleted automatically. `wardreel reindex` rebuilds segments. |
| Normal shutdown | Segments closed and FFmpeg children stopped before exit. |

Logs are structured, tagged per camera, with credentials removed.

## 10. Testing

**Coverage rule.** Every rule in sections 5 to 8.2 and every row of section 9 has at least one named test
that fails if the rule is not implemented. The implementation plan carries a table mapping each rule to its
test, and the work is not complete while any row is empty. The groups below say where each kind of test
lives; the table is what proves coverage.

- **Unit:** ring buffer (including the two-group invariant, byte cap and length validation), segment
  splitting and naming, the recorder state machine (overlapping events, keyframe-aligned start and end,
  reach-back), retention ordering (all six steps and the fallback cap, including a fallback camera and a
  normally recording camera at the floor together), zone masks, motion maths on
  synthetic frames, debounce timing, keyframe-only mode, y4m parsing, media-time anchoring and drift.
- **Pipeline:** an in-process RTSP test server plays a sample clip into the real pipeline writing to a
  temporary folder. Checks: segments are valid, index rows match files, a motion-triggered recording contains
  the pre-trigger period.
- **Fault:** one test per row of section 9. This includes: camera dropped mid-stream; codec or resolution
  change; free-space floor reached; segment write error; storage missing at start-up, removed mid-run leaving
  a writable empty folder, and returning; FFmpeg missing, failing its probe, killed, and hung (a stand-in
  child that stops reading input, and one that stops writing output); a slow live viewer and a slow decoder
  not delaying ingest or recording; a system clock jump; wardreel killed mid-segment and restarted; a damaged
  database; normal shutdown leaving no child process.
- **Fallback:** each rule of section 6.6, using a stand-in for FFmpeg availability: both settings, the cap,
  deletion order at the floor, the resume margin, the 30-second return rule, and the flag surviving `reindex`.
- **Motion lag:** a clip with a sudden change at a known time, checking the event start is within the motion
  lag bound and the recording contains the pre-trigger period.
- **Commands:** `reindex`, `reindex --new-database`, `reset-admin`, and the lock refusing a second instance.
- **API:** every route, including rejection of requests without a session.
- **Access control:** setup code (wrong, reused, rate limited, route disabled afterwards); cookie flags and
  logout; the `Origin` rule; login rate limits including IPv6 grouping; forwarded headers ignored; the
  concurrent-hash limit; credentials absent from API responses and logs; credentials moved out of an RTSP
  address; the connection test's scheme, timeout and concurrency limits; the FFmpeg path not settable by API.
- **Playback:** range requests, the open segment not being offered, and deletion of a file while it is being
  read on Windows.
- **UI:** automated browser tests: setup, login, add a camera, see live video; and play a recording and seek
  within it. Run in Chrome in continuous integration; Firefox and Safari are checked by hand before release.
- **Sample clips:** generated from synthetic test patterns in H.264 and H.265. No third-party footage.
- **Continuous integration:** GitHub Actions on Windows, Linux and macOS with FFmpeg installed. Without
  FFmpeg, tests that need it are skipped with a message.

## 11. Licensing

- wardreel's own code is MIT.
- Embedded libraries confirmed MIT on 2026-11-29: `bluenviron/gortsplib`, `bluenviron/mediacommon`,
  `pion/webrtc`. Every further dependency's licence is checked before it is added and recorded in the
  repository. Permissive licences (MIT, BSD, Apache-2.0, ISC) are acceptable; copyleft licences are not.
- FFmpeg is a separate program the user installs. wardreel does not link, bundle or download it.
- The name "wardreel" was checked against GitHub accounts, repository names and a web search on 2026-11-29.
  Trademark registers, domain names and package registries were not checked and should be before the first
  public release.

## 12. Open items carried forward

- Motion detection CPU cost (section 7.5).
- Which camera audio codecs can be stored in fMP4 unmodified by the chosen library; to be established against
  the library when implementation starts.
- Whether browsers seek correctly inside the fragmented segment files as written (section 6.7).
- Live view on a server with several network interfaces, and H.265 live view per browser.
- Name clearance beyond GitHub and web search (section 11).

## 13. Review record

Panel round 1 (2026-11-29): a solo pass and an independent agy pass. Findings were folded into the sections
above, except as listed here.

### Stand-downs

- REJECTED: "a mid-stream resolution change desynchronises the y4m pipe". Measured with FFmpeg 8.0.1: 50
  frames at 320x180 followed by 10 at 640x360, piped as raw H.264, produced exactly 60 output frames of the
  header's size (3,456,417 bytes). The spec's original reason was still wrong and is corrected in section 7.1.
- DISCARDED-BELOW-FLOOR (round 6): a closed fallback segment that is being played when the floor is reached
  is skipped, so one normal segment can be deleted while it still exists. This follows from the rule in
  section 6.4, "A file that cannot be deleted because it is in use is skipped and retried on the next run";
  the fallback segment is deleted on the next run once playback releases it. Accepted as is.

Panel round 2 (2026-11-29): agy, with seats auditing the round 1 fixes, test coverage and rules that could be
satisfied without effect. All 23 findings were folded. Three refined section 6.6 without changing what the
owner approved: the order of retention steps, a resume margin after a pause at the floor, and carrying the
fallback flag in the file name.

Panel round 3 (2026-11-29): agy, under a stricter severity floor, with an end-to-end walkthrough. 4 findings,
all folded: normal segments are never deleted on behalf of a camera in fallback; a paused camera returns to
motion mode at once; the motion lag bound is a tested design target, not a run-time count; the watchdog uses
the monotonic clock.

Panel round 4 (2026-11-29): agy. The end-to-end walkthrough reached its last step and the day-one
implementer seat found nothing blocking. 1 finding, folded: at the floor, cameras in fallback are paused
before any normal segment is deleted, and normal deletion never frees as far as the resume margin.

Panel round 5 (2026-11-29): agy, sections 6.4 and 6.6 only, tracing three disc-full scenarios with literal
values. Two scenarios ended cleanly. 1 finding, folded: a camera paused at the floor has its open fallback
segment closed and deleted before any normal segment is considered.

Panel round 6 (2026-11-29): agy, run at the round cap by the owner's choice, sections 6.4 and 6.6 only, asked
to break three stated invariants. No findings; one below-floor observation, recorded under Stand-downs. The
review closed clean.

### Decided by the owner

- Unbounded continuous recording during an FFmpeg outage could make retention delete older motion recordings.
  The driver and agy negotiated the bounded fallback in section 6.6 (per-camera setting, tagged segments,
  cap, fallback deleted first at the floor); the owner approved it on 2026-11-29.
