# wardreel Plan 3: Motion Detection, Fallback Recording, and Retention — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add FFmpeg-backed greyscale frame decoding with OS-enforced child cleanup (`internal/framesource`), polygon-zone motion detection (`internal/motion`), the per-camera motion/fallback recording state machine (`internal/recorder`), the 6-step retention engine (`internal/retention`), motion event persistence (`internal/store`), and full integration into `internal/manager`.

**Architecture:** `ringbuf` remains the single source of compressed video per stream (main and optional sub-stream). `framesource` feeds compressed video from `ringbuf` through a 1-second bounded queue into a supervised FFmpeg child (or a test stand-in) behind a `Source` interface, parsing `y4m` greyscale frames with a monotonic watchdog and OS-level parent-death guarantees. `motion` applies per-zone background differencing and debounce rules, emitting start/stop events that `store` indexes and `recorder` consumes to drive keyframe-aligned pre/post-trigger recording—or bounded fallback recording when FFmpeg/motion is unavailable. `retention` enforces per-camera age/size/fallback caps and the 6-step free-space floor (pausing and deleting fallback footage before any normal segment is touched), while triggering `finalise.Queue` retries after each periodic run.

**Tech Stack:** Go 1.26+, existing `internal/store`, `internal/ringbuf`, `internal/segment`, `internal/finalise`, `internal/storage`, `internal/manager`, `golang.org/x/sys` v0.50.0 (Windows Job Objects / Linux `Pdeathsig`), external FFmpeg binary (never linked or downloaded; probed at start-up). No new Go dependencies.

**Spec:** `docs/superpowers/specs/2026-11-29-wardreel-core-engine-design.md`, sections 5, 6.1, 6.2, 6.4, 6.6, 7.1–7.5, 9, and 10. Follows Plan 2c (`8b000f7`).

---

## Prerequisites & Rules

Check before Task 1:

```bash
go version
ffmpeg -version
git status --short
go test ./... -count=1
```

**Disciplines:**
- **TDD:** Write failing tests first, verify failure, implement minimal clean code, verify pass under `-race`, commit.
- **No new Go dependencies:** Everything in Plan 3 uses stdlib + `golang.org/x/sys` (already in `go.mod`).
- **One commit per task** on `main`. Do not push without owner confirmation.

---

## Spec Coverage Table (Section 10)

Every rule of sections 6.1, 6.2, 6.4, 6.6, 7.1–7.4, and 9 covered by Plan 3 maps to named tests:

| Spec rule | Test(s) | Task |
|---|---|---|
| Motion event persistence (`events` table) and age pruning | `TestEventCRUDRangeAndAgePruning` | 1 |
| Retention segment queries (oldest first, fallback filter, total bytes) | `TestSegmentRetentionQueries` | 1 |
| `ringbuf` non-blocking unit subscriber, newest keyframe, keyframe interval, buffer-span invariant | `TestRingbufUnitSubscribeAndSlowConsumerDrop`, `TestRingbufLatestKeyframeAndInterval`, `TestValidateBufferSpan` | 2 |
| `y4m` greyscale parser (`Cmono` and `C420` luma extraction) | `TestParseY4MMonoAnd420` | 3 |
| Annex-B writer emits parameter sets before first keyframe and after every drop | `TestAnnexBWriterEmitsParamsOnStartAndAfterDrop` | 3 |
| FFmpeg lookup order (explicit path -> `PATH`), version & H.264/H.265 decoder probe | `TestProbeFFmpeg` | 3 |
| Children never outlive parent (Windows Job Object / Linux `Pdeathsig` / macOS PID cleanup); 2s normal kill | `TestChildKilledWhenParentDies`, `TestStopKillsHungChildWithinTwoSeconds` | 4 |
| `FFmpegSource`: 1s bounded queue drops to next keyframe; slow child never blocks `ringbuf`; watchdog kills hung reader/writer; 30s continuous return rule; codec/resolution restart | `TestFFmpegSourceBoundedQueueAndIsolation`, `TestFFmpegSourceWatchdogHungReaderAndWriter`, `TestFFmpegSourceThirtySecondReturnRule`, `TestFFmpegSourceRealFFmpegDecode` | 5 |
| Snapshot: one-shot JPEG decode from `ringbuf`, at most 1 per camera, 5s timeout, 5s cache reuse | `TestSnapshotSingleFlightAndCache` | 5 |
| Zone polygon masks (include minus exclude; empty = whole frame) | `TestZoneMaskIncludeExcludeAndEmpty` | 6 |
| Motion detection: running average background, pixel & zone-share thresholds, 0.5s start delay / 5s stop quiet, event start = first exceeding frame, >80% global-change reset, keyframe-only immediate trigger | `TestDetectorDebounceAndStartTimestamp`, `TestDetectorGlobalChangeReset`, `TestDetectorKeyframeOnlyImmediateStart`, `TestDetectorMultiZone` | 6 |
| Recorder state machine: continuous vs motion, overlapping events, keyframe-aligned start/end, reach-back with no duplicate GOPs | `TestRecorderMotionReachBackAndOverlap`, `TestRecorderContinuousMode` | 7 |
| Fallback mode: continuous (`-fb.mp4`) vs pause; return closes fallback segment at next keyframe; paused fallback returns at once | `TestRecorderFallbackContinuousAndReturn`, `TestRecorderFallbackPauseAndReturn` | 7 |
| Retention 6-step order: (1) fallback cap (24h & 25% of size limit), (2) max age, (3) max size, (4) floor deletes closed/waiting/rewriting fallback, (5) floor pauses all continuous fallback & closes+deletes open fallback, (6) floor deletes normal only to just above floor (never to resume margin) | `TestRetentionSixStepOrder`, `TestRetentionFallbackWaitingOrRewritingAtFloor`, `TestRetentionResumeMarginPreventsCycling` | 8 |
| Retention details: active rewrite `.tmp` counted as free, in-use file skipped, file deleted before row, old events pruned, removed camera purged, retries triggered after periodic run | `TestRetentionCountsTempAsFreeAndPrunesEvents`, `TestRetentionSkipsInUseFile` | 8 |
| Manager integration: sub-stream for motion + main stream for recording; motion-lag test (event within lag bound, MP4 contains pre-trigger); fallback & floor end-to-end | `TestManagerMotionTriggeredRecordingEndToEnd`, `TestManagerFallbackAndFloorEndToEnd` | 9 |

---

## File Structure

| File | Responsibility |
|---|---|
| `internal/store/events.go` | Motion event CRUD, time-range query, age-based pruning |
| `internal/store/segments.go` | Retention helper queries (`ListOldestSegments`, `TotalSegmentBytes`) |
| `internal/ringbuf/ringbuf.go` | `SubscribeUnits`, `LatestKeyframe`, `KeyframeInterval`, `ValidateBufferSpan` |
| `internal/framesource/source.go`, `y4m.go`, `annexb.go`, `probe.go` | `Frame`/`Source` interface, y4m parser, Annex-B feeder, FFmpeg probe |
| `internal/framesource/proc_windows.go`, `proc_linux.go`, `proc_other.go` | OS child-process lifetime guarantees |
| `internal/framesource/ffmpeg.go`, `snapshot.go` | Supervised FFmpeg child (1s queue, watchdog, 30s return) & JPEG snapshotter |
| `internal/motion/zone.go`, `detector.go` | Polygon rasterizer and background-differencing motion detector |
| `internal/recorder/machine.go` | Per-camera recording state machine (continuous, motion reach-back, fallback) |
| `internal/retention/retention.go` | 6-step retention engine, periodic + 10s floor checks, resume margin |
| `internal/manager/manager.go` | Wires sub-stream, `framesource`, `motion`, `recorder`, `retention`, and `Snapshot` |

---

### Task 1: Motion event persistence & retention segment queries (`internal/store`)

Adds `events` table CRUD/pruning and segment retention queries to `internal/store`.

**Files:**
- Create: `internal/store/events.go`
- Create: `internal/store/events_test.go`
- Modify: `internal/store/segments.go`
- Modify: `internal/store/segments_test.go`

- [ ] **Step 1: Write failing tests** (`TestEventCRUDRangeAndAgePruning`, `TestSegmentRetentionQueries`).
- [ ] **Step 2: Run tests to verify failure:** `go test ./internal/store -run 'TestEvent|TestSegmentRetention' -v`
- [ ] **Step 3: Implement**
  - `events.go`: `Event` struct (`ID`, `CameraID`, `ZoneName`, `Start`, `End`, `HasEnd`, `PeakScore`), `InsertEvent`, `FinishEvent(id, end, peakScore)`, `ListEventsForRange(cameraID, from, to)`, `DeleteEventsBefore(cameraID, cutoff)`.
  - `segments.go`: `TotalSegmentBytes(cameraID string, fallbackOnly bool) (int64, error)`, `ListOldestSegments(cameraID string, fallbackOnly bool) ([]Segment, error)` (ordered `start_utc ASC, id ASC`; empty `cameraID` = across all cameras).
- [ ] **Step 4: Verify:** `CGO_ENABLED=1 go test -race ./internal/store -v -count=1 && go vet ./internal/store`
- [ ] **Step 5: Commit:** `git commit -m "Add motion event persistence and retention segment queries"`

---

### Task 2: `ringbuf` unit subscription, newest keyframe & keyframe interval

Extends `internal/ringbuf` so `framesource` can consume live units without waiting for GOP close, `Snapshot` can grab the newest keyframe, and keyframe-only mode can measure the camera's keyframe interval and validate buffer span (spec sections 6.1, 7.1, 7.4).

**Files:**
- Modify: `internal/ringbuf/ringbuf.go`
- Modify: `internal/ringbuf/ringbuf_test.go`

- [ ] **Step 1: Write failing tests** (`TestRingbufUnitSubscribeAndSlowConsumerDrop`, `TestRingbufLatestKeyframeAndInterval`, `TestValidateBufferSpan`).
- [ ] **Step 2: Run tests to verify failure:** `go test ./internal/ringbuf -v`
- [ ] **Step 3: Implement**
  - `UnitEvent struct { Params media.Params; Unit media.Unit }`
  - `SubscribeUnits(depth int) (<-chan UnitEvent, func())`: non-blocking send on `Push`; increments `Stats.UnitDropped` on overflow so a slow consumer never blocks `Push`.
  - `LatestKeyframe() (media.Params, media.Unit, bool)`: returns the most recently pushed keyframe and its parameter sets.
  - `KeyframeInterval() (time.Duration, bool)`: tracks the moving/latest arrival-clock interval between consecutive keyframes.
  - `ValidateBufferSpan(span, preTrigger, startDelay, lagBound time.Duration) error`: enforces `span >= preTrigger + startDelay + lagBound`.
- [ ] **Step 4: Verify:** `CGO_ENABLED=1 go test -race ./internal/ringbuf -v -count=1 && go vet ./internal/ringbuf`
- [ ] **Step 5: Commit:** `git commit -m "Add unit subscriptions, latest keyframe, and interval tracking to ringbuf"`

---

### Task 3: `framesource` interface, y4m parser, Annex-B writer & FFmpeg probe

Creates `internal/framesource` with the `Source` interface, pure-Go `y4m` parser, Annex-B bitstream writer, and start-up FFmpeg binary/decoder probe (spec sections 7.1 & 7.4).

**Files:**
- Create: `internal/framesource/source.go`
- Create: `internal/framesource/y4m.go`
- Create: `internal/framesource/annexb.go`
- Create: `internal/framesource/probe.go`
- Create: `internal/framesource/y4m_test.go`

- [ ] **Step 1: Write failing tests** (`TestParseY4MMonoAnd420`, `TestAnnexBWriterEmitsParamsOnStartAndAfterDrop`, `TestProbeFFmpeg`).
- [ ] **Step 2: Run tests to verify failure:** `go test ./internal/framesource -v`
- [ ] **Step 3: Implement**
  - `source.go`: `Frame { Width, Height int; Gray []byte; Arrival time.Time }`, `Status { Available bool; Reason string; Restarts int64; FramesFed, FramesReturned, FramesDropped uint64 }`, `Source interface { Frames() <-chan Frame; Status() Status; Close() error }`.
  - `y4m.go`: `ParseY4M(r io.Reader, wantW, wantH int, emit func(gray []byte) error) error` handling `YUV4MPEG2` header (`W`, `H`, `Cmono`/`C420`/`C420jpeg`/`C420mpeg2`/`C422`/`C444`), reading Y plane (`W*H`) and discarding chroma planes if present.
  - `annexb.go`: `AnnexBWriter` prefixing NALUs with `0x00 0x00 0x00 0x01`, writing VPS/SPS/PPS before the first keyframe and again after `Reset()` (called after every drop or restart).
  - `probe.go`: `FFmpegInfo { Path, Version string; HasH264, HasH265 bool }`, `ProbeFFmpeg(ctx, explicitPath string)` checking explicit path first then `exec.LookPath("ffmpeg")`, running `-version` and `-decoders` with no shell.
- [ ] **Step 4: Verify:** `CGO_ENABLED=1 go test -race ./internal/framesource -v -count=1 && go vet ./internal/framesource`
- [ ] **Step 5: Commit:** `git commit -m "Add framesource interface, y4m parser, Annex-B writer, and FFmpeg probe"`

---

### Task 4: Cross-platform child process death guarantee (`internal/framesource`)

Ensures FFmpeg children never outlive wardreel—including hung children and wardreel crashes—on Windows, Linux, and macOS, and kills children within 2s on normal shutdown (spec section 7.4).

**Files:**
- Create: `internal/framesource/proc.go`
- Create: `internal/framesource/proc_windows.go`
- Create: `internal/framesource/proc_linux.go`
- Create: `internal/framesource/proc_other.go`
- Create: `internal/framesource/proc_test.go`

- [ ] **Step 1: Write failing tests** (`TestChildKilledWhenParentDies`, `TestStopKillsHungChildWithinTwoSeconds`) using test-helper subprocesses.
- [ ] **Step 2: Run tests to verify failure:** `go test ./internal/framesource -run 'TestChild|TestStopKills' -v`
- [ ] **Step 3: Implement**
  - `proc_windows.go`: Job Object (`windows.CreateJobObject` + `SetInformationJobObject` with `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`), `AssignProcessToJobObject` on started child.
  - `proc_linux.go`: `SysProcAttr{Pdeathsig: syscall.SIGKILL}`.
  - `proc_other.go`: PID tracking file in `dataDir` + `CleanupOrphanedChildren(dataDir)` at start-up.
  - `StopProcess(cmd, stdin, 2*time.Second)`: closes stdin, waits up to 2s, then kills process and waits.
- [ ] **Step 4: Verify:** `CGO_ENABLED=1 go test -race ./internal/framesource -v -count=1`, `GOOS=linux GOARCH=amd64 go vet ./internal/framesource`, `GOOS=darwin GOARCH=amd64 go vet ./internal/framesource`
- [ ] **Step 5: Commit:** `git commit -m "Add cross-platform child process lifetime guarantees for framesource"`

---

### Task 5: Supervised `FFmpegSource` & JPEG `Snapshot` (`internal/framesource`)

Implements the supervised FFmpeg child (`FFmpegSource`) with 1-second bounded queue, dedicated stdin writer, rate-limited stderr draining, Go-clock analysis-rate decimation (default 5 fps), monotonic watchdog, codec/resolution restart, 30-second return rule, and one-shot `Snapshot` (spec sections 6.6, 7.1, 7.4).

**Files:**
- Create: `internal/framesource/ffmpeg.go`
- Create: `internal/framesource/snapshot.go`
- Create: `internal/framesource/ffmpeg_test.go`

- [ ] **Step 1: Write failing tests** (`TestFFmpegSourceBoundedQueueAndIsolation`, `TestFFmpegSourceWatchdogHungReaderAndWriter`, `TestFFmpegSourceThirtySecondReturnRule`, `TestFFmpegSourceRealFFmpegDecode`, `TestSnapshotSingleFlightAndCache`).
- [ ] **Step 2: Run tests to verify failure:** `go test ./internal/framesource -run 'TestFFmpegSource|TestSnapshot' -v`
- [ ] **Step 3: Implement**
  - `ffmpeg.go`:
    - Configurable `CommandBuilder` hook (default builds `ffmpeg -hide_banner -loglevel error -f h264|hevc -i pipe:0 -vf scale=320:180,format=gray -fps_mode passthrough -f yuv4mpegpipe pipe:1`; tests inject stand-in hung-reader / hung-writer / flaky helper processes).
    - 1-second duration-bounded queue: on overflow drops everything up to next keyframe and calls `AnnexBWriter.Reset()`.
    - Dedicated stdin writer goroutine + continuous stderr drainer.
    - Keyframe-only mode feeds only keyframe units to FFmpeg.
    - Monotonic watchdog: 10s in full-decode, `max(10s, 3*keyframeInterval)` in keyframe-only; kills and restarts child with exponential backoff.
    - Availability state machine: unavailable on missing/failed probe or watchdog timeout; returns only after 30s of continuous frame delivery (configurable in tests).
  - `snapshot.go`: `Snapshotter` decoding `ringbuf.LatestKeyframe()` via one-shot FFmpeg to JPEG, single-flight per camera, 5s timeout, 5s cache reuse.
- [ ] **Step 4: Verify:** `CGO_ENABLED=1 go test -race ./internal/framesource -v -count=1 && go vet ./internal/framesource`
- [ ] **Step 5: Commit:** `git commit -m "Add supervised FFmpeg frame source with watchdog and JPEG snapshotter"`

---

### Task 6: Zone masks & motion detection engine (`internal/motion`)

Implements polygon zone masks and background-differencing motion detection with debounce, global-change reset, and keyframe-only mode (spec sections 7.2 & 7.3).

**Files:**
- Create: `internal/motion/zone.go`
- Create: `internal/motion/detector.go`
- Create: `internal/motion/motion_test.go`

- [ ] **Step 1: Write failing tests** (`TestZoneMaskIncludeExcludeAndEmpty`, `TestDetectorDebounceAndStartTimestamp`, `TestDetectorGlobalChangeReset`, `TestDetectorKeyframeOnlyImmediateStart`, `TestDetectorMultiZone`).
- [ ] **Step 2: Run tests to verify failure:** `go test ./internal/motion -v`
- [ ] **Step 3: Implement**
  - `zone.go`: point-in-polygon rasterizer over normalized `[0..1]` polygon vertices (`store.Zone.PointsJSON`); computes per-zone pixel index lists (include minus all exclude zones; whole frame if no include zones).
  - `detector.go`: `Config` (defaults: `PixelThreshold=25`, `ZonePercent=1.0`, `BGWeight=0.05`, `GlobalResetPercent=80.0`, `StartDelay=500ms`, `StopQuiet=5s`, `KeyframeOnly=false`), `Event { Kind (Start|Stop), CameraID, ZoneName, Time, PeakScore }`, `Detector.Process(frame framesource.Frame) []Event`.
- [ ] **Step 4: Verify:** `CGO_ENABLED=1 go test -race ./internal/motion -v -count=1 && go vet ./internal/motion`
- [ ] **Step 5: Commit:** `git commit -m "Add polygon zone masks and background-differencing motion detector"`

---

### Task 7: Per-camera motion & fallback recording state machine (`internal/recorder`)

Implements the single per-camera state machine handling continuous mode, motion-triggered reach-back & post-trigger recording, and bounded fallback recording (spec sections 6.2 & 6.6).

**Files:**
- Create: `internal/recorder/machine.go`
- Create: `internal/recorder/machine_test.go`

- [ ] **Step 1: Write failing tests** (`TestRecorderMotionReachBackAndOverlap`, `TestRecorderContinuousMode`, `TestRecorderFallbackContinuousAndReturn`, `TestRecorderFallbackPauseAndReturn`).
- [ ] **Step 2: Run tests to verify failure:** `go test ./internal/recorder -v`
- [ ] **Step 3: Implement**
  - `Machine`: tracks mode (`continuous` | `motion`), fallback setting (`continuous` | `pause`), motion availability, floor-paused flag, active motion zones (`map[string]bool`), post-trigger deadline, last written GOP arrival time (to prevent duplicate writes on reach-back), and current `segment.Writer` fallback flag.
  - On `OnMotionStart(zone, eventStart, buf)`: computes target `eventStart - preTrigger - lagBound`, reads `buf.Since(target)`, writes GOPs strictly after `lastWrittenArrival` (never writing twice, always starting on a keyframe).
  - On `OnGOP(g)`: writes if continuous, active motion/post-trigger, or unpaused continuous fallback; closes segment cleanly when post-trigger expires at GOP boundary or when motion returns from continuous fallback.
  - `PauseFallbackAtFloor()` closes any open fallback segment immediately and returns its path for step-5 deletion without finalising.
- [ ] **Step 4: Verify:** `CGO_ENABLED=1 go test -race ./internal/recorder -v -count=1 && go vet ./internal/recorder`
- [ ] **Step 5: Commit:** `git commit -m "Add per-camera motion and fallback recording state machine"`

---

### Task 8: 6-step retention engine (`internal/retention`)

Implements periodic retention (60s), fast free-space floor checks (10s + pre-create), the exact 6-step deletion/pause ordering, resume margin (1 GiB), active `.tmp` space credit, event pruning, camera purging, and post-run finalise retries (spec sections 6.4, 6.6, 6.8).

**Files:**
- Create: `internal/retention/retention.go`
- Create: `internal/retention/retention_test.go`

- [ ] **Step 1: Write failing tests** (`TestRetentionSixStepOrder`, `TestRetentionFallbackWaitingOrRewritingAtFloor`, `TestRetentionResumeMarginPreventsCycling`, `TestRetentionCountsTempAsFreeAndPrunesEvents`, `TestRetentionSkipsInUseFile`).
- [ ] **Step 2: Run tests to verify failure:** `go test ./internal/retention -v`
- [ ] **Step 3: Implement**
  - `Runner` with `RunOnce(ctx)` (all 6 steps + event pruning + `PurgeRemovedCameras` + `queue.TriggerRetries(now)`), `CheckFloor(ctx)` (fast floor check triggering `RunOnce` when at floor, or unpausing fallback cameras when free space >= `floor + resumeMargin`).
  - Helper `effectiveFreeSpace()` = `DiskFree(storageDir)` + bytes of any active rewrite `.tmp` file.
  - Strictly follows steps 1–6: never deletes open writing segment (except step 5 fallback close+delete); skips waiting/finalising normal segments; cancels/waits and deletes waiting/finalising fallback segments in steps 4–5; deletes file before DB row; skips in-use files on `os.Remove` error.
- [ ] **Step 4: Verify:** `CGO_ENABLED=1 go test -race ./internal/retention -v -count=1 && go vet ./internal/retention`
- [ ] **Step 5: Commit:** `git commit -m "Add 6-step retention engine with fallback caps and floor supervision"`

---

### Task 9: Wire motion, fallback, sub-stream & retention into `internal/manager`

Connects `framesource`, `motion`, `recorder`, and `retention` into `internal/manager`, adding sub-stream ingest, start-up FFmpeg probe, per-camera status/warnings, `Snapshot`, and end-to-end motion/fallback/floor tests.

**Files:**
- Modify: `internal/manager/manager.go`
- Modify: `internal/manager/manager_test.go`

- [ ] **Step 1: Write failing tests** (`TestManagerMotionTriggeredRecordingEndToEnd`, `TestManagerFallbackAndFloorEndToEnd`).
- [ ] **Step 2: Run tests to verify failure:** `go test ./internal/manager -run 'TestManagerMotion|TestManagerFallback' -v`
- [ ] **Step 3: Implement**
  - Add `FFmpegPath`, `RetentionInterval`, `FloorCheckInterval`, `ResumeMargin` to `manager.Options`.
  - Probe FFmpeg once at `Start`; expose `FFmpegInfo` and per-camera `CameraStatus` (connection, recording, motion, fallback, warnings, counters) in `Manager.Status()`.
  - Start optional `"sub"` stream `ingest` + `ringbuf` when configured; wire `framesource` (from sub-stream or main stream) -> `motion.Detector` -> `store.InsertEvent`/`FinishEvent` + `recorder.Machine`.
  - Start `retention.Runner` (periodic 60s + 10s floor loop + pre-create floor check in `BeforeCreate`).
  - Expose `Manager.Snapshot(ctx, cameraID)`.
- [ ] **Step 4: Verify:** `CGO_ENABLED=1 go test -race ./internal/manager -v -count=1 && go vet ./internal/manager`
- [ ] **Step 5: Commit:** `git commit -m "Wire motion detection, fallback recording, and retention into manager"`

---

### Task 10: Final verification

- [ ] **Step 1:** Run full verification suite across all packages:
  ```bash
  gofmt -l .
  go vet ./...
  go test ./... -count=1
  CGO_ENABLED=1 go test -race ./... -count=1
  ```
- [ ] **Step 2:** Verify 0 failures, 0 skipped tests, 0 data races, and clean `git status`.
