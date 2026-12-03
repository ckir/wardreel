# wardreel sub-project 1: core engine, minimal web UI and motion detection

Date: 2026-11-29
Status: design approved section by section; awaiting review of this written spec

## 1. Purpose

wardreel is a source-available network video recorder (NVR), under the PolyForm Noncommercial License
1.0.0, that runs natively on Windows, Linux and macOS. It is for anyone who wants an open NVR with the feature breadth of commercial desktop NVRs, and it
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
| Recording path | No FFmpeg, no re-encoding | Keeps FFmpeg's licence out of the binary, and recording cheap |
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
- An H.264 camera that never sends an IDR picture (one that refreshes its picture gradually instead) is
  not recorded: for H.264 only an IDR picture counts as a keyframe (section 6.8).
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

- Format: MP4, video copied without re-encoding. A segment is fragmented while it is being written, one
  fragment per keyframe group, and becomes an ordinary MP4 when it closes (section 6.8).
- A new segment file starts on the first keyframe after 60 seconds. Every segment file is self-contained
  (carries its own initialisation data) and playable on its own.
- Path: `<storage>/<camera-id>/YYYY/MM/DD/HH/<YYYYMMDD>T<HHMMSS>Z-<suffix>.mp4`, where the time is the
  segment's UTC start and `<suffix>` is a random token of exactly 8 lowercase hexadecimal digits. A fallback segment (section 6.6) has `-fb`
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
| `segments` | Camera, file path, start time (UTC), duration, size, state (open, closed, unfinalised, damaged), fallback flag |
| `events` | Camera, zone name (copied, so deleting a zone keeps its history), start, end, peak score |

Segment identifiers are not stable across a `reindex`; nothing stored refers to a segment by identifier.
Events relate to recordings by camera and time only.

A segment row is written before its file is created and completed when it closes, so a file being written
always has a row. At start-up, rows still marked open
or unfinalised are repaired from the contents of their files, as section 6.8 describes. That section also
says what a row holds between the end of writing and the end of finalising.

**Storage marker.** When a storage folder is first configured, wardreel writes a marker file in it holding a
random identifier that is also stored in the database. If the marker is absent or different (an unmounted
drive leaving an empty mount point, a wrong folder), the storage is treated as missing (section 9): nothing is
written there and no reconciliation runs. The marker is checked at start-up, before every new segment file is
created, before every try at finalising a segment (section 6.8), and by every retention run, so a drive that disappears mid-run leaving a writable empty folder is
caught within one segment.

With the marker present, the index is reconciled with the disc: a row whose file is missing is removed, and a
file with no row is classified as section 6.8 describes and added. This runs at start-up and again whenever missing storage returns, together with
the repair of open and unfinalised segments; the rows of missing files are removed when the list of files to
classify is made (section 6.8), before recording to that storage starts or resumes.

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
4. If free space is at the floor: fallback segments across all cameras that are closed or have stopped being
   written (including those waiting to be finalised, as the note below says).
5. If free space is still at the floor: every camera in continuous fallback (section 6.6) is paused, whether
   or not it is writing a segment at that moment (it may be between segments, reconnecting, or waiting for
   its first keyframe), and its open fallback segment, if any, is closed. Step 4 is then applied again, so those
   just-closed fallback segments are deleted too. This happens before any normal segment is considered, so
   no fallback footage outlives a normal segment deleted at the floor, and fallback writing can never be
   what consumes space freed in step 6.
6. If free space is still at the floor and some camera is recording normally (continuous mode, or motion
   mode with motion detection available): normal segments across all cameras, only until free space is just
   above the floor. This step never frees as far as the resume margin, so cameras paused in step 5 stay
   paused while the recorder is running at its floor.

- The segment currently being written is never deleted.
- In the rules above an unfinalised or damaged segment (section 6.8) is treated as a closed one. A segment
  that is waiting to be finalised or being finalised is skipped and retried on the next run, except in
  steps 4 and 5. There a fallback segment that is waiting is taken out of the queue and deleted; for one
  whose try is running, a rewrite is abandoned and its temporary file deleted, a try in place is allowed
  to end, and the segment is then deleted before the step goes on; and the fallback segment that step 5
  closes is deleted without being finalised. No fallback footage is left behind for step 6 to pass over.
- Space taken by the temporary file of a running rewrite (section 6.8) is counted as free by the checks
  above: it comes back when the rewrite ends, whichever way it ends.
- A file that cannot be deleted because it is in use is skipped and retried on the next run. On Windows,
  segment files are opened for reading with delete sharing so playback does not block retention. Space held
  by a deleted file that is still being played is counted as freed only once it is actually released.
- Motion events older than the camera's maximum age are deleted in the same task, so the database does not
  grow without bound.

### 6.5 Playback

The API returns segments and events for a camera and time range and serves segment files with HTTP range
requests. Files are addressed by segment identifier, never by path. The browser plays the files directly, one
after another; a brief pause between consecutive files is accepted in this release. The segment currently
being written is not offered for playback until it closes. Unfinalised and damaged segments (section 6.8) are listed with their state. A damaged segment is not served
(status 409). An unfinalised segment is served if no try at finalising it is running, it is not on a recovery list, and
it is not marked as not yet classified (section 6.8) (otherwise status 503
with `Retry-After`) and the beginning of its file, read at that moment, is still the open layout up to and including
the 16-byte `free` box (otherwise status 409); it may then not seek in every browser. Every response for a segment file carries a validator
that changes whenever the file changes (finalised, rewritten or cut) (not the modification time alone, which may not move
within one second), and `If-Range` is honoured, so that a browser part-way
through a file that changes underneath it starts again and does not mix the two.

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

Seeking inside a segment must work in current Chrome, Firefox and Safari. Fragmented files as first written
did not meet this: they seek in Chrome and Edge and not in Firefox (`docs/decisions/0001-segment-seeking.md`).
A closed segment is therefore an ordinary MP4, made as section 6.8 describes. That layout has been measured
in Chrome, Edge and Firefox. Safari has not been tested (section 12).

### 6.8 Segment file format

A segment is fragmented while it is being written, so that a crash loses at most the fragment in progress,
and is turned into an ordinary MP4 when it closes, without rewriting its video. Below, `F` is the size of
`ftyp`, `S` the size of the slot box and `M` the size of the final `moov`.

**While open.** The file is `ftyp | free (S, the slot) | free (16 bytes) | moov with mvex | (moof mdat)*`,
one fragment per keyframe group. The `ftyp` has major brand `mp42` and compatible brands `mp41`, `mp42`,
`isom`, `hlsf`. The slot's payload is written as real zero bytes when the file is created. `S` is the larger
of 64 KiB and 2 KiB for each second of the configured segment length (60 seconds by default, section 6.2),
rounded up to 4 KiB, plus 0 to 12 bytes so that `F + S` is a multiple of 16. The size before those last
bytes is a configurable default, accepted only from 64 KiB to 16 MiB, and has been checked against a real
720p H.264 camera and 1080p 10 fps B-frame/AAC segments (section 12 and decision 0001). A segment that runs
longer than the configured length, or needs a larger index for any other reason, is covered by the rewrite
below.

**The final index.** When the segment closes, the recorder builds an ordinary `moov` from its own record of
what it wrote, never by reading the file back.

- One chunk for each track in each fragment that holds samples of that track. `stco`, or `co64` if any
  offset is above 0xFFFFFFFF.
- `stss` from the recorder's own keyframe flags. For a video track it is always written, even when every
  picture is a keyframe, and is never empty. The recorder sets a keyframe flag by the same test on the
  picture itself that recovery uses below.
- `ctts` version 0 with offsets that are not negative. If any were negative, all are shifted up by the same
  amount. An `elst` is written whenever the earliest display time of any picture is not media time 0, and
  starts at that time.
- Every sample keeps the decode time it has in the fragments. A track that starts later than the segment
  does is placed by its edit list, and a gap inside a track is carried by the duration of the sample before
  it.
- Creation and modification times in the `moov` are 0, so that the same segment always gives the same index.

**Finalising** is three writes, each followed by a sync. It requires `M == S` or `M <= S - 8`.

1. At `F + 8`: `moov[8:M]`, then, if `M < S`, the 8-byte header `[S - M, 'free']`. The slot's own header is
   untouched, so the file is still in the open layout.
2. At `F + S`: `[1, 'mdat', uint64(EOF - (F + S))]` over the 16-byte box.
3. At 0, as one write of `F + 8` bytes: an `ftyp` of the same length, then `[M, 'moov']`. The `ftyp` has
   major brand `isom`, minor version 1 (as the open file's `ftyp` has, so that only the brands change), and
   compatible brands taken in order from `isom`, `iso2`, `mp41`, `mp42`, repeated
   from the start of that list if there is room for more than four.

The result is `ftyp | moov (M) | free (S - M, absent when M == S) | mdat (64-bit size)`. Its `mdat` holds,
byte for byte as written, the first `moov` and every `moof` and `mdat`.

Because the same segment always gives the same index, the three writes can be repeated on a file where some
of them have already been done: each puts back the bytes that are there or completes them.

**When the index does not fit the slot**, the segment is rewritten into a new file with the same layout as
a file finalised in place and no unused box: `ftyp | moov (M) | mdat (64-bit size)`, where the `mdat` holds
everything from the first `moov` to the end of the old file, copied byte for byte. The index is built by
the same rules as above, with its offsets moved to suit. The rewrite does not use the `pmp4` writer of
`mediacommon`: at v2.10.0 that writer has no 64-bit offsets or sizes, writes `ctts` version 1, and leaves
out `stss` when every picture is a keyframe. The new file is a temporary file in the same folder, named as
the segment with `.tmp` added, written and synced; the original is closed before the rename; the folder is
synced where the system allows it; the temporary file is deleted on any error. A rewrite is not started
unless free space is at least the size the new file will have. A rewrite put off for that reason, or one that
runs out of space because cameras went on writing meanwhile, is treated as a try that failed.

**Every segment whose state is `closed` is an ordinary MP4** of that one layout, with or without the unused
box: a `moov` with no `mvex` near the start and no `moof` at the top level.

**How finalising is run.**

- It is done off the recording path: the next segment starts, and ingest continues, without waiting. One
  segment is handled at a time, newly closed segments before retries. If more segments are waiting than
  twice the number of cameras, further ones become `unfinalised` at once and are left to the retries.
- From the moment a segment stops being written until it is finalised, its row stays `open`. Duration and
  size are recorded when writing stops and again whenever the state or the file changes. Such a segment is
  not offered for playback. The row becomes `closed` only after the third write has been synced, or after
  the rename of a rewrite.
- The first try uses the recorder's own record. Every later try, in the same run or after a restart, works
  from the file, by the classification below.
- Before every try the storage marker is checked (section 6.3). If the storage is missing, nothing is
  attempted and no state changes.
- A try at finalising a segment never overlaps with serving that segment or with deleting it, whether the
  deletion comes from retention or from removing a camera with its recordings (section 6.3): a try does
  not start while the file is being served or deleted, the file is not served once a try has started, and
  the file is not deleted while a try is running, except as section 6.4 says for fallback segments. Removing a camera with its recordings does the same as
  that exception: a waiting segment is taken out of the queue, a running rewrite is abandoned, and a try in
  place is allowed to end, before the file is deleted.
  Deleting a file that is being served stays as section 6.4 describes.
- A normal shutdown finalises the segments it closes and those already waiting, for up to 10 seconds. What
  is not finished by then is left as it is and is recovered at the next start-up.
- After a write error (section 9) the recorder takes out the fragment it was writing. When that succeeds the
  file still ends on a whole fragment: it is closed and finalised like any other segment (finalising in place
  needs no new space). When it does not, the segment is not finalised. Its file is closed as it stands and its
  state is `damaged`, which it keeps while wardreel runs; its row keeps the duration and size the recorder
  had written when it closed the file. `reindex` classifies its file like any other, so a
  file whose fragments are intact may come back as `closed`.

**When finalising or rewriting cannot complete** (no space, I/O error), the file is kept as it is and the
segment's state is `unfinalised`. Nothing recorded has been lost, which is what separates this state from
`damaged`. Finalising is tried again at start-up, on `reindex`, when missing storage returns, and after each
periodic retention run; a segment whose try has failed waits twice as many runs before each further try, up
to one try an hour. A file is never made `damaged` for failing to finalise, only for what it contains. The
numbers of unfinalised and damaged segments are shown in the system status, and each change of state is
logged with its reason.

**Recovery and `reindex`** act only on files inside a storage folder whose marker matches (section 6.3) and
whose path has exactly the form section 6.2 gives. `reindex` classifies every such file. Start-up, and the
return of missing storage, classify only files whose row is `open` or `unfinalised` and files with no row.
The list of those files is made before recording to that storage starts or resumes, so it can never
contain a file of the present run. Every file on it has its size read from the file and recorded then; one that has no row is also given
one then (state `open`, with that size, its fallback flag and start time taken from its name and its duration unknown), so that
retention sees it. Until it has been classified, a file on the list counts, for serving and for retention
alike, as a segment waiting to be finalised (sections 6.4 and 6.5); and a file that
is gone by the time its turn comes has its row removed and nothing more. The files on the list are then handled after recording has started, through
the same one-at-a-time queue, without delaying ingest, live view or retention. Temporary files of that form with `.tmp` added, left by an interrupted rewrite, are
deleted first, when no rewrite is running. Whenever a file is deleted, its row is deleted with it. When the index cannot be built from a file's
contents (a check of the index rules fails, not a lack of space or an I/O error), the file is `damaged` and is
not modified. A row that recovery makes or changes takes its duration from the rebuilt index and its size
from the file after any cut; a file found `closed` takes its duration from its own index; a `damaged`
file's duration, and that of a file recovery could not read, is recorded as unknown; any row whose duration
is unknown is found by its start time alone when segments are listed for a time range (section 6.5). A file
that should be finalised and cannot be, for lack of space or an I/O error, is recorded as `unfinalised` and
the work goes on with the next file. A file whose classification is stopped by a read error, at whatever point
the reading had reached (its first bytes, a fragment, or a picture read while the index is rebuilt), is left
as it is and recorded as `unfinalised` too, marked as not yet classified: it leaves the list, is not served
until a later try has classified it, and is otherwise treated as any unfinalised segment. A segment of the
present run that became `unfinalised` without being read back is not so marked. In the rules below "finalised" means in place, or by the rewrite when
the rebuilt index does not fit the slot.

Each file is classified by what it contains. The first rule that fits applies.

1. Finished, `closed`: an `ftyp` whose major brand is `isom` and whose compatible brands are all among
   `isom`, `iso2`, `mp41`, `mp42`; then a `moov` with no `mvex` and no unused box inside it, with at least
   one video track holding at least one picture, in which every video track has a keyframe table
   that is not empty, and every chunk of every track lies wholly inside the payload of the `mdat`; then an optional `free`; then an `mdat` whose stated size ends it
   exactly at the end of the file (a size field of 0, meaning "to the end", is not accepted).
2. Left by a crash during creation: an empty file, or one that is, from its first byte to its last, the
   beginning of the head the recorder writes in one piece when it creates a file: the open `ftyp`, a slot
   header of a size the recorder can write (any `S` that "While open" allows, not only the one now
   configured), zero bytes, the 16-byte `free` box, and the beginning of a first
   `moov` that follows the grammar below as far as its bytes go and whose stated end lies beyond the end of
   the file. Deleted. A file with any other byte in that head, or in which the first `moov` or one of its
   boxes ends where the grammar allows nothing to end, has a damaged size field and not a missing end; it
   falls to the rules below. (This replaces a length limit of 64 KiB after the slot, which would have
   deleted a short low-bit-rate recording whose first `moov` size field was changed.)
3. The open layout, complete up to and including a first `moov` that follows the grammar below. What
   follows must be complete fragments and then one of: nothing; one fragment cut short by the end of the
   file, which is removed; or bytes that are all zero, which are removed (after a power cut a file can be
   longer than what reached the disc, the rest reading as zeros). Fragments are walked first and zeros
   are looked for only where a fragment would begin: the last bytes of an `mdat` may be zero. A fragment is complete when its `moof`
   follows the grammar below and is followed by an `mdat` with an 8-byte header and the size the `moof`
   calls for (the sum of its sample sizes). What follows the first `moov` or the last complete fragment
   counts as a fragment cut short only if it is the beginning of a fragment the recorder writes in one
   piece: fewer than 8 bytes that begin a `moof` header of a size within the grammar's limit; a `moof` whose
   stated end is beyond the end of the file and whose bytes follow the grammar as far as they go, including
   the check of the data offset in the first `traf` once those bytes are present; a complete `moof` followed by
   fewer than 8 bytes that begin the `mdat` header it calls for; or a complete `moof` followed by an `mdat`
   that has the size the `moof` calls for and whose stated end is beyond the end of the file. If no complete
   fragment remains, the file is deleted. Otherwise the index is rebuilt and the file finalised; the index
   is built before anything is cut, so a file whose index cannot be built is not modified. If anything else
   follows the first `moov` or a complete fragment, the file is `damaged` and is not modified: that is damage
   inside the file, not a crash while writing. (This replaces a limit of 1 MiB on a cut-short `moof`, which
   would have cut, or deleted, a short recording whose `moof` size field was changed.)
4. Finalising was interrupted. The file begins with an `ftyp` of the size the recorder writes, in which
   every byte is the one that either the open file's `ftyp` or the finished file's `ftyp` has in that
   place (an interrupted third write can leave a mixture of the two, and nothing else); it fits none of
   the rules above; and the first `moov` can still be found. It is looked for first at `F + X + 16`, if the box at `F` is a
   `free` of size `X`; it is accepted there only if the 8 bytes at `F + 8` are the start of the final index,
   the size and type of the first `moov`'s `mvhd` (the first write, which puts them there, is synced before the
   second starts), and each of the 16 bytes at
   `F + X` is the byte that either the open layout or the second write puts there; if it is not there, directly after the 16 bytes `[1, 'mdat', EOF - offset]`, looked
   for at every offset that is a multiple of 16 from 64 KiB to 16 MiB + 4 KiB. The place found must be
   at least 64 KiB beyond `F`. That `moov` must have an `mvex`, and complete fragments must follow
   it to exactly the end of the file. Then the index is rebuilt and the file finalised again, all
   three writes being repeated, when the index fits, with `S` taken from where the `moov` was found. A file finalised in place whose index area alone was damaged
   (for instance one size field in the final index or the box after it) also fits this rule, and finalising
   it again restores exactly the finished file. (A rewritten file damaged in the same way fits this rule too
   when its index ends at a multiple of 16 within the range looked through, and is restored the same way;
   otherwise it is `damaged` under rule 5, kept and not modified.) If the contents are not as expected, the file is `damaged`
   and is not modified.
5. Anything else: `damaged`. Kept, never deleted by recovery. This includes a plain fragmented file with no
   slot, as the `record` command wrote before this format existed.

**The boxes recovery reads.** In the first `moov` and in each fragment's `moof` and `mdat`, rules 2 to 4
accept only boxes as the recorder writes them, with 8-byte headers (a 64-bit size, or a size of 0, is not
accepted there). A first `moov` holds, in this order, an `mvhd`, one or more `trak`, and an `mvex`, which
ends it; it is at most 256 KiB. A `trak` holds a `tkhd` and an `mdia`; the `mdia` holds an `mdhd`, an `hdlr`
and a `minf`; the `minf` holds a `vmhd` or `smhd`, a `dinf` and an `stbl`, whose `stsd` holds one sample
description and whose other tables hold no entries; the `mvex` holds one `trex` for each track. A `moof`
holds, in this order, an `mfhd` and one or more `traf`, each holding, in this order, a `tfhd`
whose only flag is "data relative to the moof", a `tfdt` of version 1 and a `trun` of version 1 that
carries a data offset and every sample's duration and size, and may carry sample flags and display
offsets; a `moof` is at most 16 MiB. The data offset of the `trun` in the first `traf` is always the size of
the `moof` plus 8: it places that track's first sample just after the `mdat` header. Because that offset lies near the start
of every `moof`, it shows a changed `moof` size field even in a small file. Where the bytes of a box end before the box does, a
box inside it whose own header is cut short is accepted only if the bytes present are the beginning of a
header the grammar allows at that place: a size of at least 8 that fits in the room left in the box around it, then
(as far as the bytes go) a type the grammar allows there. A file that departs from this grammar where it
is checked is `damaged`. Every file recovery deletes, and every file it cuts, is logged with the rule
that applied and, for a cut, how many bytes were removed.

Rebuilding an index reads the keyframe flags from the fragments with the recorder's own reader and checks
them against the pictures themselves: an H.264 picture is a keyframe if it is an IDR picture, an H.265
picture if it is an IDR, CRA or BLA picture. Where the two disagree the picture decides, and the
disagreement is logged with the segment and the picture's number and counted in the system status. A file
in which no picture is a keyframe is `damaged` and is not modified. Bytes found in the slot are never
trusted. A rebuilt index must equal, byte for byte, the one a normal close would have written.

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
| Segment write error | The fragment being written is taken out and the file is closed and finalised as usual. If it cannot be taken out, the file is closed as it stands, without being finalised, and the segment marked damaged. Either way a new one is attempted. |
| Storage folder missing or unwritable (unplugged drive, lost network share) | At start-up wardreel still starts, with recording paused and a system status error. Mid-run it is treated as repeated write errors: recording pauses and retries every 10 seconds. Live view continues. |
| FFmpeg missing, child dies or hangs | Restart with increasing delay (a hung child is killed by the watchdog first). Motion reported unavailable; motion-mode cameras follow their fallback setting within its cap (section 6.6). |
| Slow browser or decoder | That consumer drops its own data. |
| System clock jump | Durations use the monotonic clock. The timeline tolerates overlapping or out-of-order wall-clock times. |
| Segment cannot be finalised (no space, I/O error) | File kept as written and marked unfinalised; recording continues. Retried at start-up, on `reindex`, when missing storage returns, and after retention runs, less often after each failure (section 6.8). |
| Crash or power loss | Open and partly finalised segments are classified and repaired at start-up from file contents (section 6.8). A file that cannot be understood is kept and marked damaged. |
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
- **Segment format:** each rule of section 6.8. This includes: a file cut off at each stage of creation; a
  crash before, during and after each of the three finalising writes, and during a rewrite; an index that
  does not fit the slot; finalising that fails for lack of space and succeeds on a later try; every
  classification rule, with a file that must be left unmodified, including one damaged in the middle that
  must not be cut or deleted; a repaired file having the same index, byte for byte, as one closed normally;
  a keyframe flag that disagrees with its picture; a rewritten file, also one in which every picture is a keyframe, classified
  afterwards as closed; a fallback segment waiting to be finalised when the floor is reached; a
  file finalised or rewritten between two range requests of one playback; storage that disappears while
  segments wait to be finalised; a file with one size field changed in each of the first boxes (the 16-byte box included, and the first
  `moov`'s changed to reach exactly the end of the file), in a file short enough that a length limit would not
  have protected it, and in a
  fragment, which must end up neither deleted nor cut; an index built from pictures with negative display
  offsets, from an audio track that starts late and has a gap, and from offsets above 4 GiB (given to the
  index builder directly, with no file of that size); a file ending in zero bytes after its last complete
  fragment, and one with zero bytes in place of a fragment that another fragment follows; and B-frames carried from the camera through to
  the finished file. Seeking in a finished file of the default length is tested in Chrome and Firefox, on a
  file too large for the browser to hold whole, checking which picture is shown after each seek and how
  long the seek took.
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

- wardreel's own code is under the PolyForm Noncommercial License 1.0.0 (`LICENSE`, with its
  `Required Notice:` line). The permissive licences of its dependencies still apply to their code.
- Embedded libraries confirmed MIT on 2026-11-29: `bluenviron/gortsplib`, `bluenviron/mediacommon`,
  `pion/webrtc`. Every further dependency's licence is checked before it is added and recorded in the
  repository. Permissive licences (MIT, BSD, Apache-2.0, ISC) are acceptable; copyleft licences are not.
- `abema/go-mp4` v1.7.4: MIT, checked on 2026-12-02. Used by tests only, as a second MP4 parser.
- `golang.org/x/crypto` v0.59.0: BSD-3-Clause, checked on 2026-12-03. Used for `argon2id` password hashing.
- `golang.org/x/sys` v0.50.0: BSD-3-Clause, checked on 2026-12-02. Used to read free disc space and open files with Windows delete sharing.
- `github.com/pion/webrtc/v4` v4.2.29: MIT, checked on 2026-12-03. Used for WebRTC live view.
- `modernc.org/sqlite` v1.64.0: BSD-3-Clause, checked on 2026-12-02. Pure-Go SQLite driver.
- FFmpeg is a separate program the user installs. wardreel does not link, bundle or download it.
- The name "wardreel" was checked against GitHub accounts, repository names and a web search on 2026-11-29.
  Trademark registers, domain names and package registries were not checked and should be before the first
  public release.

## 12. Open items carried forward

- Motion detection CPU cost (section 7.5).
- Which camera audio codecs can be stored in fMP4 unmodified by the chosen library; to be established against
  the library when implementation starts.
- Seeking in Safari, and seeking in H.265 files in any browser (section 6.7). Neither has been measured.
- The recorder now builds, finalises in place, and rewrites section 6.8 segment files, two-track H.264+AAC
  seeking passes in Chrome, Edge and Firefox, and the default slot size has been checked against a real
  720p H.264 camera and 1080p 10 fps B-frame/AAC segments. Still not established: a crash at each write on
  real storage; an Opus audio track; a file above 4 GiB; negative display offsets; and network and
  copy-on-write file systems. The full list is in decision 0001.
- Live view on a server with several network interfaces, and H.265 live view per browser.
- What a power cut leaves in a segment file depends on the file system, its settings and, for a network
  share, the server. Recovery handles a file cut short and a file lengthened with zero bytes; other patterns
  (for example zeros in place of a fragment that is followed by intact ones) leave the file `damaged`,
  kept and not served. Not measured on any file system.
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

Segment format amendment (2026-11-30). Sections 6.2 to 6.5, 6.7, 9, 10 and 12 were changed and section 6.8
added, from the "Chosen" section of decision 0001, and reviewed in a panel of its own: a solo pass, then four
agy rounds. The solo pass folded 12 points. Round 1 (seven seats) raised 24 findings, round 2 (auditing the
round 1 changes, files left in the storage folder, and tests that could pass without proving anything)
raised 12, and round 3 (auditing the round 2 changes, and what the text assumed of `mediacommon`) raised 5.
All were folded except those listed below. Round 4 audited the round 3 changes and traced the rewrite with
concrete figures: no findings, and four remarks below the floor, which were folded as wording. The review
closed clean. Two things changed from what decision 0001 records, and the owner accepted both on 2026-11-30: a
failed finalise no longer makes a file `damaged`, however often it fails; and the rewrite no longer uses
`mediacommon`'s `pmp4` writer, which at v2.10.0 has no 64-bit offsets, writes `ctts` version 1 and leaves out
`stss` when every picture is a keyframe (`pkg/formats/pmp4/track.go`), and produces the layout of a file
finalised in place.

Not adopted from that panel:

- REJECTED: "a torn third write can corrupt the size of `ftyp`". Bytes 0 to 7 are the same before and after
  the third write: the measured open and finished files differ only from offset 8 on.
- REJECTED: "the open layout needs `trun` version 1 for negative offsets, and may not have it".
  `mediacommon` v2.10.0 always writes version 1 (`pkg/formats/fmp4/part_track.go`, lines 43 and 67).
- REJECTED: "a synced step is needed before write 1 is repeated on a file whose third write was torn". The
  index is the same every time it is built, so repeating a write puts back the bytes already there.
- REJECTED: "the free-space check before a rewrite does not stop the rewrite running out of space". It is
  not meant to. A rewrite that runs out of space deletes its temporary file and is tried again later.

Recovery rules amendment (2026-11-30 to 2026-12-01). A prototype of section 6.8 showed that the recovery
rules as first written could delete or cut a short recording whose size fields were damaged, and agy's
consult (`.clavity/scratch/recovery-rules/analysis.md`, verified by measurement in the prototype) found that
a first `moov` whose size was changed to reach the end of the file made the whole recording look empty and
deleted it, that a changed size of the 16-byte box made recovery modify the file, and that a tail of zeros
after a power cut made an intact recording `damaged`. Rules 2 to 4 were rewritten from length limits to
checks of content against the grammar of "The boxes recovery reads", and sections 4, 6.3, 6.4, 6.5, 10 and 12
were changed to match. The amendment was reviewed in a panel of its own: a solo pass (6 findings), then
eight agy rounds (5, 2, 5, 2, 4, 2, 2 findings, then clean), all folded except as listed below. Several
later findings concerned a rule changed in one section and not in another that reads the same state; round 6
and round 7 checked every sentence that reads or writes a segment's state, its row's size and duration, the
recovery list and the fallback flag. Round 8, on the last edit only, was clean. While this was reviewed,
step 5 of section 6.4 was corrected: it now pauses every camera in continuous fallback, not only those
writing a segment at that instant, which is what its own last sentence already required.

Not adopted from that panel:

- REJECTED: "a finished file with one changed size field in its index area is modified instead of kept
  `damaged`". Measured in the prototype: rule 4 finalises it again, and the result is byte for byte the
  finished file as it was before the damage; nothing is deleted or cut. A sentence in rule 4 now says so.

### Decided by the owner

- The recovery rules of section 6.8 decide by content, not by length limits (2026-11-30), as the driver and
  agy recommended; the finished `ftyp` keeps minor version 1; for H.264 only an IDR picture is a keyframe, and
  a camera that never sends one is an accepted limitation (section 4).

- The segment file format of section 6.8, chosen on 2026-11-30 after the experiment section 6.7 called for
  and two rounds of negotiation between the driver and agy. On three points where they differed (finding the
  contents when the slot's header is torn, checking keyframe flags against the pictures, shifting negative
  display offsets) the owner chose agy's wording. Record: `docs/decisions/0001-segment-seeking.md`.
- Unbounded continuous recording during an FFmpeg outage could make retention delete older motion recordings.
  The driver and agy negotiated the bounded fallback in section 6.6 (per-camera setting, tagged segments,
  cap, fallback deleted first at the floor); the owner approved it on 2026-11-29.
- A segment write error once made the segment `damaged` even when the fragment being written had been taken
  out, leaving a whole file. The plan 2a review (agy) found the code finalising such files; agy recommended
  following the text, the driver recommended changing it so the footage stays playable. The owner chose to
  change it on 2026-12-02: only a file whose partial fragment could not be taken out is `damaged`.
- wardreel's own code changed from MIT to the PolyForm Noncommercial License 1.0.0 on 2026-12-02 (owner's
  decision). Dependencies are still accepted only under permissive licences.
