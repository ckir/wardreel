# wardreel Plan 2c: Persistence — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Persist wardreel's configuration, credentials, and segment index in SQLite; guard the data folder with an exclusive OS lock and the storage folder with a marker; run start-up/storage-return reconciliation and the persistent one-at-a-time finalising queue with leases and retries; support multiple cameras; and provide `wardreel reindex` and `wardreel reset-admin`.

**Architecture:** One pure-Go SQLite database (`modernc.org/sqlite`, WAL mode, single serialized writer, forward-only migrations) lives in the local data folder behind an exclusive OS file lock (`internal/lock`). A storage marker (`internal/storage`) guards the separate recording folder at start-up, before every new segment file creation, and before every finalising try. A unified one-at-a-time finaliser (`internal/finalise`) coordinates newly closed segments, start-up recovery (`internal/recovery`), and exponential-backoff retries through per-segment leases so finalising never overlaps with serving or deletion. A multi-camera manager (`internal/manager`) supervises N camera pipelines and missing-storage pauses/resumes, while `cmd/wardreel` adds `reindex` and `reset-admin` alongside the existing `record` command.

**Tech Stack:** Go 1.26+, `modernc.org/sqlite` v1.64.0 (BSD-3-Clause, pure Go, no CGO required), `golang.org/x/sys` v0.50.0 (BSD-3-Clause, OS file locking & free disc space), existing `internal/segment`, `internal/ingest`, `internal/ringbuf`, `internal/rtsptest`. wardreel's own code is under the PolyForm Noncommercial License 1.0.0.

**Spec:** `docs/superpowers/specs/2026-11-29-wardreel-core-engine-design.md`, sections 6.2, 6.3, 6.5 (state/validator hooks), 6.8, 8.1, 8.2 (credential hygiene & `reset-admin`), 9, 10, and 11. Follows Plan 2a (`docs/superpowers/plans/2026-12-02-wardreel-p2a-segment-format.md`) and Plan 2b (commits `ff25aed`, `bf4759b`, `7d7bb80`).

---

## Prerequisites & Rules

Check before Task 1:

```bash
go version
git status --short
go test ./... -count=1
```

Note: `go.mod` and `go.sum` already contain `modernc.org/sqlite v1.64.0` as an indirect dependency; Task 2 imports it and runs `go mod tidy` to promote it to a direct dependency and records its BSD-3-Clause licence in spec section 11.

**Disciplines:**
- **TDD:** Write the failing test first, run it to verify failure, implement the minimal code to pass, run tests again, then commit.
- **No skipped tests:** Every new test in Plan 2c must run and pass on Windows, Linux, and macOS (use `internal/rtsptest` and synthetic clips/temp dirs; no real camera required).
- **One commit per task** on `main` with clear commit messages. Do not push without owner confirmation.
- **Keep `wardreel record` working** untouched (removed only in Plan 4).

---

## Spec Coverage Table (Section 10)

Every rule of sections 6.3, 6.8, 8.1, 8.2, and 9 covered by this plan maps to named tests that fail if the rule is removed:

| Spec rule | Test(s) | Task |
|---|---|---|
| Exclusive OS file lock in data folder; refuses second instance; OS releases on crash | `TestLockExclusiveAndRelease`, `TestLockRefusesSecondProcessAndReleasesOnKill` | 1 |
| One SQLite file in WAL mode, foreign keys on, single writer, forward-only migrations | `TestStoreOpensInWALModeAndMigrates`, `TestStoreRefusesFutureSchemaVersion` | 2 |
| Damaged database: refuses to start with reason; nothing deleted automatically | `TestStoreRefusesDamagedDatabaseWithoutDeleting` | 2 |
| Credentials moved out of RTSP URL before storage; only `rtsp`/`rtsps` accepted | `TestSplitRTSPCredentials`, `TestSplitRTSPCredentialsRejectsOtherSchemes` | 3 |
| Camera credentials removed from logs | `TestRedactHandlerRemovesCredentialsFromLogs` | 3 |
| Camera/stream/zone CRUD; soft-remove keeps recordings until purged; `reset-admin` clears password & sessions | `TestCameraCRUDAndSoftRemovePurge`, `TestResetAdminClearsPasswordAndSessions` | 3 |
| Segment row written before file created; updated on close/state change; version bumps on change; unknown-duration rows found by start time alone | `TestSegmentRowLifecycleAndVersionBump`, `TestListSegmentsForRangeIncludesUnknownDuration` | 4 |
| Storage marker created on first configure; absent/mismatched marker treated as missing storage | `TestInitAndCheckMarker`, `TestCheckMarkerRejectsMissingOrMismatched` | 5 |
| Exact segment path grammar (normal, `-fb`, `.tmp`), UTC date/hour match | `TestParseSegmentPathValidAndInvalid` | 6 |
| `Classification` extracts duration from closed `mvhd` and rebuilt index; unknown for damaged | `TestClassifyReportsDuration` | 6 |
| `Writer.BeforeCreate` runs before file creation; aborted create cleans up row | `TestWriterBeforeCreateRunsBeforeFileCreation` | 6 |
| Finalising queue: one at a time, newly closed before recovery/retries, `2*cameras` cap overflow -> `unfinalised` (not `not_classified`), 10s shutdown limit | `TestQueuePriorityAndOverflow`, `TestQueueShutdownLimitLeavesOpen` | 7 |
| Storage marker checked before every finalising try; missing marker changes no state | `TestQueueSkipsTryWhenStorageMarkerMissing` | 7 |
| Exponential backoff on failed finalising tries (doubles wait, capped at 1 hour) | `TestRetryBackoffDoublesUpToOneHour` | 7 |
| Per-segment leases: finalising never overlaps serving or deletion; delete cancels rewrite and waits for in-place try | `TestLeasePreventsOverlapWithServe`, `TestLeaseDeleteCancelsRewriteAndWaitsForInPlace` | 7 |
| Start-up / storage-return reconciliation: deletes `.tmp` first, removes missing-file rows, builds recovery list before recording starts (untracked files added as `open`), processes through queue | `TestReconcileDeletesTmpAndReconcilesDisc`, `TestReconcileReadErrorMarksNotClassified`, `TestReconcileRepairsOpenAndInterrupted`, `TestReconcileLeavesDamagedUntouched` | 8 |
| `Reindex` re-classifies every file including previously `damaged` and preserves `-fb` flag | `TestReindexReclassifiesDamagedAndPreservesFallback` | 8 |
| Multi-camera concurrent recording into SQLite + disc; rows match files | `TestManagerRecordsMultipleCameras` | 9 |
| Missing storage at start-up starts paused; mid-run empty writable folder pauses within one segment; returning storage reconciles and resumes | `TestManagerStartsPausedWhenStorageMissing`, `TestManagerPausesOnMidRunStorageLossAndResumes` | 9 |
| Edit camera streams restarts pipeline cleanly; remove camera (keep vs delete recordings) | `TestManagerEditRestartsCamera`, `TestManagerRemoveCameraKeepOrDelete` | 9 |
| CLI: `reindex`, `reindex --new-database --storage`, `reset-admin`, lock refuses second instance | `TestCLIReindex`, `TestCLIReindexNewDatabase`, `TestCLIResetAdmin`, `TestCLILockRefusesSecondInstance` | 10 |

**Left to later plans:**
- **Plan 3 (motion, fallback, retention):** `retention` periodic runner & 6-step floor logic, `framesource`/FFmpeg supervision, `motion` detection & events, fallback mode state machine. (Plan 2c creates the `zones` and `events` tables and the `fallback` flag plumbing so Plan 3 builds directly on `internal/store`.)
- **Plan 4 (live view, HTTP API, web UI):** `serve` sub-command, WebRTC live view, HTTP JSON API, range-request playback using `LeaseManager.AcquireServe` and `segments.version` ETag, setup code & argon2id login, removal of temporary `record` command.

---

## File Structure

| File | Responsibility |
|---|---|
| `internal/lock/lock.go`, `lock_unix.go`, `lock_windows.go` | Exclusive non-blocking OS file lock in the data folder |
| `internal/store/store.go`, `migrate.go` | SQLite open (WAL, single writer, integrity check) and forward-only migrations |
| `internal/store/config.go`, `redact.go` | Settings, `ResetAdmin`, RTSP credential splitting, `slog` redaction, camera/stream/zone CRUD |
| `internal/store/segments.go` | Segment row CRUD, state transitions, version validator, time-range query, retry scheduling |
| `internal/storage/marker.go` | `.wardreel-storage-id` creation, adoption, and verification |
| `internal/segment/path.go` | Exact segment & `.tmp` path parser (spec section 6.2) |
| `internal/segment/classify.go`, `recover.go`, `writer.go` | `Classification.Duration`, `Writer.BeforeCreate` & `Writer.OnCreateAborted` hooks |
| `internal/finalise/lease.go`, `queue.go` | Per-segment leases and unified one-at-a-time finalising/recovery/retry worker |
| `internal/recovery/reconcile.go` | Start-up / storage-return reconciliation and full `Reindex` |
| `internal/manager/manager.go` | Multi-camera supervisor, missing-storage polling & resume, camera edit/remove |
| `cmd/wardreel/main.go` | `reindex` (including `--new-database --storage`), `reset-admin`, keeping `record` |

---

### Task 1: Data-folder exclusive OS file lock

Every sub-command takes the same exclusive OS file lock (`<data>/wardreel.lock`) for as long as it runs and refuses to start if another holds it. The OS releases the lock automatically if the process dies (spec section 6.3).

**Files:**
- Create: `internal/lock/lock.go`
- Create: `internal/lock/lock_unix.go`
- Create: `internal/lock/lock_windows.go`
- Create: `internal/lock/lock_test.go`

- [ ] **Step 1: Write the failing tests**

Create `internal/lock/lock_test.go`:
- `TestLockExclusiveAndRelease`: acquires a lock in `t.TempDir()`, verifies a second `Acquire` returns `ErrLocked`, calls `Release()`, verifies a subsequent `Acquire` succeeds.
- `TestLockRefusesSecondProcessAndReleasesOnKill`: uses a test-helper subprocess pattern (`os.Args[0] -test.run=TestLockHelperProcess` with an env var):
  1. Subprocess acquires lock and prints `"LOCKED\n"`, then sleeps.
  2. Parent verifies `Acquire` fails with `ErrLocked`.
  3. Parent kills subprocess (`cmd.Process.Kill()`), waits for exit, and verifies `Acquire` now succeeds immediately (proving the OS releases the lock on crash).

- [ ] **Step 2: Run tests to verify they fail**

```bash
go test ./internal/lock -v
```

Expected: compilation fails (`package github.com/ckir/wardreel/internal/lock` has no non-test files / `Acquire` undefined).

- [ ] **Step 3: Implement `internal/lock`**

Create `internal/lock/lock.go`:
```go
// Package lock holds an exclusive OS file lock in the wardreel data folder so
// two instances (serve, reindex, reset-admin) never run against the same
// database at once (spec section 6.3).
package lock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrLocked is returned when another wardreel process already holds the lock.
var ErrLocked = errors.New("lock: data folder is already in use by another wardreel process")

// Lock represents a held exclusive lock on <data>/wardreel.lock.
type Lock struct {
	f    *os.File
	path string
}

// Acquire opens or creates <dir>/wardreel.lock and takes a non-blocking
// exclusive OS lock on it.
func Acquire(dir string) (*Lock, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("lock: create data folder: %w", err)
	}
	path := filepath.Join(dir, "wardreel.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("lock: open %s: %w", path, err)
	}
	if err := lockFile(f); err != nil {
		f.Close()
		return nil, err
	}
	return &Lock{f: f, path: path}, nil
}

// Release unlocks and closes the lock file.
func (l *Lock) Release() error {
	if l == nil || l.f == nil {
		return nil
	}
	f := l.f
	l.f = nil
	uerr := unlockFile(f)
	cerr := f.Close()
	return errors.Join(uerr, cerr)
}
```

Create `internal/lock/lock_windows.go` (`//go:build windows`):
- Uses `golang.org/x/sys/windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{})`.
- Maps `windows.ERROR_LOCK_VIOLATION` to `ErrLocked`.
- `unlockFile` calls `windows.UnlockFileEx`.

Create `internal/lock/lock_unix.go` (`//go:build !windows`):
- Uses `golang.org/x/sys/unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)`.
- Maps `unix.EWOULDBLOCK` / `unix.EAGAIN` to `ErrLocked`.
- `unlockFile` calls `unix.Flock(int(f.Fd()), unix.LOCK_UN)`.

- [ ] **Step 4: Run tests and verify they pass**

```bash
go test ./internal/lock -v -count=1
```

Expected: `PASS` for both `TestLockExclusiveAndRelease` and `TestLockRefusesSecondProcessAndReleasesOnKill`.

- [ ] **Step 5: Commit**

```bash
git add internal/lock
git commit -m "Add exclusive OS file lock for the data folder"
```

---

### Task 2: SQLite store, WAL mode, integrity check & forward-only migrations

Opens `<data>/wardreel.db` using `modernc.org/sqlite` in WAL mode with a single writer, checks database integrity on open (refusing damaged databases without deleting anything), and applies forward-only migrations creating all 7 tables from spec section 6.3.

**Files:**
- Create: `internal/store/store.go`
- Create: `internal/store/migrate.go`
- Create: `internal/store/store_test.go`
- Modify: `go.mod`, `go.sum` (`go mod tidy` promotes `modernc.org/sqlite` to direct)
- Modify: `docs/superpowers/specs/2026-11-29-wardreel-core-engine-design.md` (section 11: record `modernc.org/sqlite` v1.64.0 BSD-3-Clause)

- [ ] **Step 1: Write the failing tests**

Create `internal/store/store_test.go`:
- `TestStoreOpensInWALModeAndMigrates`: opens a new DB in `t.TempDir()`, checks `PRAGMA journal_mode` is `wal`, `PRAGMA foreign_keys` is `1`, `schema_version` in `settings` equals `CurrentSchemaVersion`, and all 7 tables (`settings`, `sessions`, `cameras`, `streams`, `zones`, `segments`, `events`) exist. Closes and reopens to verify idempotency.
- `TestStoreRefusesDamagedDatabaseWithoutDeleting`: writes garbage bytes (`"not a sqlite database"`) to `wardreel.db`, verifies `store.Open` returns an error mentioning corruption/damaged database, and verifies `wardreel.db` still exists with its exact original bytes untouched. Also tests a valid SQLite file with corrupted payload pages so `PRAGMA quick_check` catches mid-file corruption.
- `TestStoreRefusesFutureSchemaVersion`: opens a DB, updates `settings.schema_version` to `CurrentSchemaVersion + 1`, closes, and verifies reopening returns an error refusing a newer schema version.

- [ ] **Step 2: Run tests to verify they fail**

```bash
go test ./internal/store -v
```

Expected: compilation fails (`store.Open` undefined).

- [ ] **Step 3: Implement `internal/store/store.go` and `internal/store/migrate.go`**

Design details for `store.go`:
- Register driver via `_ "modernc.org/sqlite"`.
- `Open(path string) (*Store, error)`:
  - Opens `sql.Open("sqlite", path)` and sets `db.SetMaxOpenConns(1)` and `db.SetMaxIdleConns(1)` so all writes go through a single writer with zero internal lock contention.
  - Runs `PRAGMA busy_timeout = 5000`, `PRAGMA foreign_keys = ON`.
  - Runs `PRAGMA quick_check(1)`: if error or result != `"ok"`, closes DB and returns `fmt.Errorf("store: database %s is damaged (%s); run 'wardreel reindex --new-database --storage <folder>' to rebuild from recordings: %w", path, res, ErrDamaged)`. Never deletes or truncates the file.
  - Sets `PRAGMA journal_mode = WAL` and `PRAGMA synchronous = NORMAL`.
  - Runs `migrate(db)`.

Design details for `migrate.go`:
- `const CurrentSchemaVersion = 1`
- Migration 1 (atomic transaction) creates:
  - `settings`: single row (`id INTEGER PRIMARY KEY CHECK (id = 1)`), columns: `schema_version INTEGER NOT NULL`, `storage_dir TEXT NOT NULL DEFAULT ''`, `storage_marker TEXT NOT NULL DEFAULT ''`, `min_free_bytes INTEGER NOT NULL DEFAULT 0`, `segment_len_sec INTEGER NOT NULL DEFAULT 60`, `slot_bytes INTEGER NOT NULL DEFAULT 0`, `admin_hash TEXT NOT NULL DEFAULT ''`.
  - `sessions`: `token_hash TEXT PRIMARY KEY`, `created_at TEXT NOT NULL`, `expires_at TEXT NOT NULL`.
  - `cameras`: `id TEXT PRIMARY KEY`, `name TEXT NOT NULL`, `enabled INTEGER NOT NULL DEFAULT 1`, `removed INTEGER NOT NULL DEFAULT 0`, `record_mode TEXT NOT NULL DEFAULT 'continuous'`, `retention_max_age_sec INTEGER NOT NULL DEFAULT 0`, `retention_max_bytes INTEGER NOT NULL DEFAULT 0`, `fallback_mode TEXT NOT NULL DEFAULT 'continuous'`, `fallback_max_age_sec INTEGER NOT NULL DEFAULT 86400`, `motion_mode TEXT NOT NULL DEFAULT 'full'`, `motion_pixel_threshold INTEGER NOT NULL DEFAULT 25`, `motion_zone_percent REAL NOT NULL DEFAULT 1.0`, `motion_start_delay_ms INTEGER NOT NULL DEFAULT 500`, `motion_stop_quiet_ms INTEGER NOT NULL DEFAULT 5000`, `pre_trigger_sec INTEGER NOT NULL DEFAULT 5`, `post_trigger_sec INTEGER NOT NULL DEFAULT 10`, `buffer_span_sec INTEGER NOT NULL DEFAULT 15`, `buffer_bytes INTEGER NOT NULL DEFAULT 67108864`, `created_at TEXT NOT NULL`, `updated_at TEXT NOT NULL`.
  - `streams`: `camera_id TEXT NOT NULL REFERENCES cameras(id) ON DELETE CASCADE`, `role TEXT NOT NULL CHECK (role IN ('main','sub'))`, `rtsp_url TEXT NOT NULL`, `username TEXT NOT NULL DEFAULT ''`, `password TEXT NOT NULL DEFAULT ''`, `transport TEXT NOT NULL DEFAULT 'tcp' CHECK (transport IN ('tcp','udp'))`, `PRIMARY KEY (camera_id, role)`.
  - `zones`: `id INTEGER PRIMARY KEY AUTOINCREMENT`, `camera_id TEXT NOT NULL REFERENCES cameras(id) ON DELETE CASCADE`, `name TEXT NOT NULL`, `points_json TEXT NOT NULL`, `mode TEXT NOT NULL CHECK (mode IN ('include','exclude'))`.
  - `segments`: `id INTEGER PRIMARY KEY AUTOINCREMENT`, `camera_id TEXT NOT NULL REFERENCES cameras(id)`, `path TEXT NOT NULL UNIQUE`, `start_utc TEXT NOT NULL`, `duration_ns INTEGER`, `bytes INTEGER NOT NULL DEFAULT 0`, `state TEXT NOT NULL CHECK (state IN ('open','closed','unfinalised','damaged'))`, `fallback INTEGER NOT NULL DEFAULT 0`, `not_classified INTEGER NOT NULL DEFAULT 0`, `retry_count INTEGER NOT NULL DEFAULT 0`, `next_retry_at TEXT`, `version INTEGER NOT NULL DEFAULT 1`.
  - `events`: `id INTEGER PRIMARY KEY AUTOINCREMENT`, `camera_id TEXT NOT NULL`, `zone_name TEXT NOT NULL`, `start_utc TEXT NOT NULL`, `end_utc TEXT`, `peak_score REAL NOT NULL DEFAULT 0`.
  - Indexes: `idx_segments_camera_start ON segments(camera_id, start_utc)`, `idx_segments_state ON segments(state)`, `idx_events_camera_start ON events(camera_id, start_utc)`.

Run `go mod tidy` and add `modernc.org/sqlite v1.64.0` (BSD-3-Clause, checked on 2026-12-02) to spec section 11.

- [ ] **Step 4: Run tests and verify they pass**

```bash
go mod tidy
go test ./internal/store -v -count=1
```

Expected: all tests in `internal/store` pass.

- [ ] **Step 5: Commit**

```bash
git add go.mod go.sum internal/store docs/superpowers/specs/2026-11-29-wardreel-core-engine-design.md
git commit -m "Add SQLite store with WAL mode, integrity check, and schema migrations"
```

---

### Task 3: Settings, credential hygiene, log redaction, and camera/stream/zone CRUD

Implements configuration persistence, moves credentials out of RTSP URLs before storing, strips credentials from structured logs, supports camera soft-remove and purge, and implements `ResetAdmin`.

**Files:**
- Create: `internal/store/config.go`
- Create: `internal/store/redact.go`
- Create: `internal/store/config_test.go`

- [ ] **Step 1: Write the failing tests**

Create `internal/store/config_test.go`:
- `TestSplitRTSPCredentials`: splits `rtsp://admin:s3cr3t@192.168.1.10:554/stream1` into `cleanURL="rtsp://192.168.1.10:554/stream1"`, `user="admin"`, `pass="s3cr3t"`; handles URL-encoded special characters in password; preserves URLs without credentials; round-trips via `BuildRTSPURL`.
- `TestSplitRTSPCredentialsRejectsOtherSchemes`: rejects `http://`, `file://`, `ftp://`, empty host, or invalid URL.
- `TestRedactHandlerRemovesCredentialsFromLogs`: wraps a `slog.TextHandler` writing to a buffer with `RedactHandler`, registers secret `"my-camera-pass"`, logs both an embedded URL `"rtsp://u:p@host/path"` and an attribute carrying `"my-camera-pass"`, and asserts neither `"p"` nor `"my-camera-pass"` appears in the output.
- `TestCameraCRUDAndSoftRemovePurge`: creates a camera with main & sub streams (embedding credentials in the input URL and verifying the stored `streams.rtsp_url` has no credentials while `username`/`password` are populated), adds a zone, updates stream URL, lists cameras, marks camera removed (`removed=1`), verifies `PurgeRemovedCameras` keeps the camera while a segment row exists and purges it once the segment row is deleted. Also rejects invalid camera IDs (spaces, `../`, Windows reserved names like `CON` or `nul`).
- `TestResetAdminClearsPasswordAndSessions`: sets `admin_hash` and inserts two rows into `sessions`, calls `ResetAdmin()`, and verifies `admin_hash == ""` and `sessions` count is `0`.

- [ ] **Step 2: Run tests to verify they fail**

```bash
go test ./internal/store -run 'TestSplit|TestRedact|TestCamera|TestResetAdmin' -v
```

Expected: compilation fails (undefined symbols).

- [ ] **Step 3: Implement `config.go` and `redact.go`**

- `config.go`:
  - Types: `Settings`, `Camera`, `Stream`, `Zone`.
  - `ValidCameraID(id string) error` (reusing the same `[A-Za-z0-9_-]{1,64}` + Windows device-name rule as `internal/record`).
  - `SplitRTSPCredentials(raw string) (cleanURL, username, password string, err error)` and `BuildRTSPURL(cleanURL, username, password string) string`.
  - `GetSettings`, `UpdateSettings`, `SetStorage(dir, marker string)`, `ResetAdmin()`.
  - `SaveCamera(ctx, Camera, []Stream)` / `CreateCamera` / `UpdateCamera` (automatically calls `SplitRTSPCredentials` if URL carries userinfo), `GetCamera`, `ListCameras(includeRemoved bool)`, `MarkCameraRemoved(id string)`, `DeleteCamera(id string)`, `PurgeRemovedCameras() (int, error)`, `ReplaceZones(cameraID string, zones []Zone)`, `ListZones(cameraID string)`.
  - `CreatePlaceholderCamera(id string)` (for `reindex --new-database`: `enabled = 0`, `name = id`, no streams).
- `redact.go`:
  - `SecretRegistry`: thread-safe set of known credential strings (updated when cameras are loaded/edited).
  - `RedactHandler`: `slog.Handler` wrapper that scrubs `rtsp(s)://[^@\s]+@` -> `rtsp(s)://***@` and replaces any registered non-empty password with `***` in both `r.Message` and string/error attributes.

- [ ] **Step 4: Run tests and verify they pass**

```bash
go test ./internal/store -v -count=1
```

Expected: all tests in `internal/store` pass.

- [ ] **Step 5: Commit**

```bash
git add internal/store/config.go internal/store/redact.go internal/store/config_test.go
git commit -m "Add config store, RTSP credential splitting, log redaction, and reset-admin"
```

---

### Task 4: Segment rows, state transitions, version validator & retry scheduling

Implements all `segments` table operations in `internal/store`: pre-create insertion, close/state updates with monotonic `version` bumps, unknown-duration time-range queries, and exponential backoff retry scheduling.

**Files:**
- Create: `internal/store/segments.go`
- Create: `internal/store/segments_test.go`

- [ ] **Step 1: Write the failing tests**

Create `internal/store/segments_test.go`:
- `TestSegmentRowLifecycleAndVersionBump`:
  1. `InsertSegment` inserts an `open` row with `DurationKnown: false` (`duration_ns IS NULL`), `Version == 1`.
  2. `UpdateSegment` transitions to `closed` with duration & bytes -> `Version == 2`, `DurationKnown == true`.
  3. Subsequent update (e.g. rewrite changing size) bumps `Version == 3`.
  4. `SegmentCounts` accurately reports `Unfinalised` and `Damaged` counts.
- `TestListSegmentsForRangeIncludesUnknownDuration`: inserts three segments:
  - A: `10:00:00`, duration 60s (`closed`)
  - B: `10:00:30`, unknown duration (`damaged`)
  - C: `10:02:00`, duration 60s (`closed`)
  Queries range `[10:00:20, 10:01:00)` and verifies A (overlaps via duration) and B (included by `start_utc` alone because duration is unknown) are returned, while C is excluded.
- `TestRetryBackoffDoublesUpToOneHour`: verifies `NextRetryDelay(retryCount, baseInterval)` with `baseInterval = 60s`:
  - `retryCount=1` -> `1m`, `2` -> `2m`, `3` -> `4m`, `4` -> `8m`, `5` -> `16m`, `6` -> `32m`, `7` -> `1h`, `8` -> `1h` (capped at 1 hour, spec section 6.8).
  - Verifies `RecordFinaliseFailure` increments `retry_count` and sets `next_retry_at`, and `ListDueRetries(now)` returns only `unfinalised` rows whose `next_retry_at <= now` (or NULL).

- [ ] **Step 2: Run tests to verify they fail**

```bash
go test ./internal/store -run 'TestSegment|TestListSegments|TestRetry' -v
```

Expected: compilation fails (undefined symbols).

- [ ] **Step 3: Implement `internal/store/segments.go`**

- Type `Segment`: `ID int64`, `CameraID string`, `Path string`, `Start time.Time`, `Duration time.Duration`, `DurationKnown bool`, `Bytes int64`, `State segment.State`, `Fallback bool`, `NotClassified bool`, `RetryCount int`, `NextRetryAt time.Time`, `HasNextRetry bool`, `Version int64`.
- `InsertSegment(s Segment) (int64, error)` (stores `start_utc` in RFC3339Nano UTC, `duration_ns` as `sql.NullInt64`).
- `GetSegmentByPath(path string) (Segment, error)` (`ErrNotFound` if absent).
- `UpdateSegment(path string, state segment.State, duration time.Duration, durationKnown bool, bytes int64, notClassified bool) error` (bumps `version = version + 1`; resets `retry_count = 0, next_retry_at = NULL` when `state == segment.Closed`).
- `RecordFinaliseFailure(path string, bytes int64, notClassified bool, now time.Time, baseInterval time.Duration) error` (sets `state = 'unfinalised'`, bumps `version`, increments `retry_count`, computes `next_retry_at = now + NextRetryDelay(retry_count, baseInterval)`).
- `UpdateSegmentBytes(path string, bytes int64) error` (used when building the recovery list before recording starts).
- `DeleteSegmentByPath(path string) error`, `ListSegmentsByCamera(cameraID string) ([]Segment, error)`, `ListAllSegments() ([]Segment, error)`, `ListSegmentsByStates(states ...segment.State) ([]Segment, error)`, `ListDueRetries(now time.Time) ([]Segment, error)`, `ListSegmentsForRange(cameraID string, from, to time.Time) ([]Segment, error)`, `SegmentCounts() (unfinalised, damaged int, err error)`.

- [ ] **Step 4: Run tests and verify they pass**

```bash
go test ./internal/store -v -count=1
```

Expected: all tests in `internal/store` pass.

- [ ] **Step 5: Commit**

```bash
git add internal/store/segments.go internal/store/segments_test.go
git commit -m "Add segment persistence, unknown-duration queries, and retry backoff"
```

---

### Task 5: Storage marker

Implements `.wardreel-storage-id` creation, adoption (for `reindex --new-database`), and verification (spec section 6.3).

**Files:**
- Create: `internal/storage/marker.go`
- Create: `internal/storage/marker_test.go`

- [ ] **Step 1: Write the failing tests**

Create `internal/storage/marker_test.go`:
- `TestInitAndCheckMarker`: `InitMarker(dir)` creates `<dir>/.wardreel-storage-id` with 32 lowercase hex chars (128 bits of entropy); `CheckMarker(dir, id)` returns `nil`; `ReadMarker(dir)` returns the same `id`.
- `TestCheckMarkerRejectsMissingOrMismatched`:
  - Non-existent directory -> `errors.Is(err, ErrMissing)`
  - Existing empty directory (unmounted drive leaving an empty mount point) -> `errors.Is(err, ErrMissing)`
  - Marker file with different token -> `errors.Is(err, ErrMissing)`
  - Empty expected token -> error

- [ ] **Step 2: Run tests to verify they fail**

```bash
go test ./internal/storage -v
```

Expected: compilation fails.

- [ ] **Step 3: Implement `internal/storage/marker.go`**

```go
package storage

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const MarkerFile = ".wardreel-storage-id"

var ErrMissing = errors.New("storage: storage folder or marker is missing or does not match")

func InitMarker(dir string) (string, error) { ... }   // 16 random bytes -> 32 hex chars, write+sync
func ReadMarker(dir string) (string, error) { ... }   // reads & trims MarkerFile; returns ErrMissing if absent/empty
func CheckMarker(dir, expected string) error { ... }  // compares ReadMarker(dir) == expected
```

- [ ] **Step 4: Run tests and verify they pass**

```bash
go test ./internal/storage -v -count=1
```

Expected: all tests in `internal/storage` pass.

- [ ] **Step 5: Commit**

```bash
git add internal/storage
git commit -m "Add storage folder marker creation and verification"
```

---

### Task 6: Segment path parser, `Classification.Duration`, and `Writer.BeforeCreate`

Adds the exact path grammar parser (`segment.ParsePath`), populates `Classification.Duration` & `DurationKnown` for closed/open/interrupted files, and adds `Writer.BeforeCreate` / `Writer.OnCreateAborted` hooks so callers check the storage marker and insert the `open` segment row *before* `os.OpenFile` creates the file on disc.

**Files:**
- Create: `internal/segment/path.go`
- Create: `internal/segment/path_test.go`
- Modify: `internal/segment/classify.go` (add `Duration time.Duration`, `DurationKnown bool` to `Classification`; populate in `finished()` via `moovDuration`)
- Modify: `internal/segment/recover.go` (populate `Duration`, `DurationKnown` in `rebuild()` from `BuildIndex`'s `moov`)
- Modify: `internal/segment/writer.go` (add `BeforeCreate` and `OnCreateAborted` callbacks to `Writer`)
- Modify: `internal/segment/classify_test.go`, `internal/segment/writer_test.go`

- [ ] **Step 1: Write the failing tests**

Create `internal/segment/path_test.go`:
- `TestParseSegmentPathValidAndInvalid`:
  - Accepts `<storage>/cam1/2026/12/02/15/20261202T150405Z-0123abcd.mp4` (`Fallback: false, IsTemp: false`)
  - Accepts `<storage>/cam1/2026/12/02/15/20261202T150405Z-0123abcd-fb.mp4` (`Fallback: true, IsTemp: false`)
  - Accepts `<storage>/cam1/2026/12/02/15/20261202T150405Z-0123abcd.mp4.tmp` (`Fallback: false, IsTemp: true`)
  - Accepts `<storage>/cam1/2026/12/02/15/20261202T150405Z-0123abcd-fb.mp4.tmp` (`Fallback: true, IsTemp: true`)
  - Rejects: uppercase hex suffix, 7-char or 9-char hex suffix, directory `YYYY/MM/DD/HH` not matching filename timestamp, wrong depth, non-mp4 extension, path outside `storageDir`, invalid camera ID.

Add to `internal/segment/classify_test.go`:
- `TestClassifyReportsDuration`: classifies a normal closed segment, an open segment, and a damaged file; asserts closed and open both have `DurationKnown == true` with equal non-zero `Duration`, and damaged has `DurationKnown == false`.

Add to `internal/segment/writer_test.go`:
- `TestWriterBeforeCreateRunsBeforeFileCreation`: sets `BeforeCreate`, asserts the file does NOT yet exist on disc when `BeforeCreate` is called; verifies returning an error from `BeforeCreate` prevents the file from being created; verifies if `OpenFile` fails after `BeforeCreate` succeeded, `OnCreateAborted` is called with the exact path.

- [ ] **Step 2: Run tests to verify they fail**

```bash
go test ./internal/segment -run 'TestParseSegmentPath|TestClassifyReportsDuration|TestWriterBeforeCreate' -v
```

Expected: compilation fails (`ParsePath`, `DurationKnown`, `BeforeCreate` undefined).

- [ ] **Step 3: Implement changes in `internal/segment`**

1. `internal/segment/path.go`:
   - `type PathInfo struct { Camera string; Start time.Time; Fallback bool; IsTemp bool }`
   - `func ParsePath(storageDir, fullPath string) (PathInfo, bool)` — uses `filepath.Rel(storageDir, fullPath)` + `filepath.ToSlash`, splits into exactly 6 components `[camera, YYYY, MM, DD, HH, filename]`, validates camera ID (`[A-Za-z0-9_-]{1,64}`), validates filename regex `^(\d{8}T\d{6}Z)-([0-9a-f]{8})(-fb)?\.mp4(\.tmp)?$`, parses UTC time `20060102T150405Z`, and confirms `YYYY/MM/DD/HH` matches `start.Format(...)`.
2. `internal/segment/classify.go` & `recover.go`:
   - Add `Duration time.Duration` and `DurationKnown bool` to `Classification`.
   - Add helper `moovDuration(moov []byte) (time.Duration, bool)` reading `mvhd` timescale and duration (v0 or v1) with overflow-safe conversion to `time.Duration`.
   - Set `c.Duration, c.DurationKnown = moovDuration(moov)` in `finished()` and in `rebuild()` (using the `moov` returned by `BuildIndex(rec, 0)`).
3. `internal/segment/writer.go`:
   - Add `BeforeCreate func(path string, start time.Time, fallback bool) error` and `OnCreateAborted func(path string)` to `Writer`.
   - In `open()`: call `w.BeforeCreate(path, start, w.Fallback)` right after generating `path` (and before `OpenFile`). If `OpenFile` fails, or if `head`/write fails and `remove(path)` succeeds, call `w.OnCreateAborted(path)`.

- [ ] **Step 4: Run all `internal/segment` tests**

```bash
go test ./internal/segment -v -count=1
```

Expected: all existing + new `internal/segment` tests pass.

- [ ] **Step 5: Commit**

```bash
git add internal/segment
git commit -m "Add segment path parser, Classification duration, and Writer.BeforeCreate hook"
```

---

### Task 7: Per-segment leases and persistent one-at-a-time finaliser

Implements the per-segment `LeaseManager` (spec sections 6.5 & 6.8) and the persistent `Queue` (spec section 6.8) that handles newly closed segments (priority), recovery items, and exponential-backoff retries, updating SQLite and logging every state change, cut, deletion, and keyframe mismatch.

**Files:**
- Create: `internal/finalise/lease.go`
- Create: `internal/finalise/queue.go`
- Create: `internal/finalise/finalise_test.go`

- [ ] **Step 1: Write the failing tests**

Create `internal/finalise/finalise_test.go`:
- `TestQueuePriorityAndOverflow`:
  - Blocks the worker on item 0, enqueues a recovery item and a newly closed item, unblocks worker, verifies newly closed runs before recovery.
  - Enqueues more newly closed items than `limit` (`2 * cameras`), verifies overflow items are immediately marked `unfinalised` in SQLite with `not_classified = false`.
- `TestQueueShutdownLimitLeavesOpen`: blocks worker, stops queue with a short shutdown limit (e.g. 50ms), verifies waiting items stay `open` in SQLite and any running rewrite's context is cancelled.
- `TestQueueSkipsTryWhenStorageMarkerMissing`: configures a storage marker checker that returns `storage.ErrMissing`, enqueues a segment, verifies neither finalising nor any DB state change occurs.
- `TestRetryBackoffDoublesUpToOneHour`: injects a failing finaliser, runs `TriggerRetries` across simulated clock advances, verifies the segment is retried only once its exponentially increasing backoff (`1m, 2m, 4m, ...` capped at `1h`) has elapsed, and succeeds cleanly once the injected failure clears.
- `TestLeasePreventsOverlapWithServe`:
  - `AcquireServe` succeeds when idle; while held, `BeginFinalise` returns `ErrBusy` (does not start).
  - While `BeginFinalise` is held, `AcquireServe` returns `ErrBusy` (for HTTP 503).
  - While a path is marked on the recovery list, `AcquireServe` returns `ErrBusy`.
- `TestLeaseDeleteCancelsRewriteAndWaitsForInPlace`:
  - Case A (rewrite running): `BeginDelete` invokes the rewrite's cancel func and returns once the try releases.
  - Case B (in-place running): `BeginDelete` does NOT cancel the in-place try, waits until it finishes, and blocks any new finalise try on that path.

- [ ] **Step 2: Run tests to verify they fail**

```bash
go test ./internal/finalise -v
```

Expected: compilation fails.

- [ ] **Step 3: Implement `internal/finalise/lease.go` and `internal/finalise/queue.go`**

Key design points:
- `LeaseManager`:
  - Per-path entry guarded by a mutex + condition/done channels:
    - `onRecoveryList bool`
    - `readers int`
    - `finalising bool`, `inPlace bool`, `cancelRewrite context.CancelFunc`, `finaliseDone chan struct{}`
    - `deleting bool`
  - Methods: `MarkRecovery(path)`, `ClearRecovery(path)`, `AcquireServe(path) (release func(), err error)`, `TryBeginFinalise(path) (setMode func(inPlace bool, cancel context.CancelFunc), release func(), ok bool)`, `BeginDelete(ctx, path) (release func(), err error)`.
- `Queue`:
  - Two internal slices guarded by `sync.Mutex` + `notify chan struct{}` (buffered 1):
    - `fresh []FreshItem` (capped at `limit = 2 * numCameras`; overflow sets `unfinalised` in DB immediately with `not_classified = false`).
    - `background []string` (recovery list & due retries, deduplicated by path).
  - Worker loop always pops from `fresh` before `background`.
  - Before every try: calls `checkStorage() error`. If missing, skips without modifying DB state.
  - Acquires `LeaseManager.TryBeginFinalise(path)` (if busy because served or deleting, skips/requeues appropriately).
  - For a `FreshItem` (first try): runs `segment.FinaliseOrRewrite` using `info.Record`; on success updates DB row to `closed` with `os.Stat` size; on failure (not shutdown cancel) calls `store.RecordFinaliseFailure(..., notClassified: false, ...)`.
  - For a background item (recovery or retry):
    - If `os.Stat` returns `os.ErrNotExist`: deletes row and clears recovery mark.
    - Calls `segment.Classify(path)`:
      - `segment.ReadError`: `store.RecordFinaliseFailure(..., notClassified: true, ...)`, logs warning.
      - Logs any `c.Mismatches` (segment path + picture numbers) and increments atomic `KeyframeMismatches` counter.
      - Calls `segment.Repair(tryCtx, path, c, free)`:
        - `Deleted`: deletes DB row, logs rule.
        - `Untouched` + `ClassClosed`: updates DB row `closed` with `c.Duration` & file size.
        - `Untouched` + `ClassDamaged`: updates DB row `damaged` with unknown duration & file size, logs reason.
        - `Finalised`: updates DB row `closed` with `c.Duration` & `os.Stat` size (logs cut bytes if `c.CutTo > 0`).
        - `RepairError`: logs cut bytes if `Cut`, calls `store.RecordFinaliseFailure(..., notClassified: false, ...)` with updated file size.
  - `RemovePending(path)` removes a waiting path from `fresh` or `background` (used by camera deletion and Plan 3 fallback floor).
  - `Stop(limit time.Duration)` stops accepting new items, drains `fresh` up to `limit`, cancels running rewrites when `limit` expires, leaves remaining items `open`.

- [ ] **Step 4: Run tests and verify they pass**

```bash
go test ./internal/finalise -v -count=1
```

Expected: all tests in `internal/finalise` pass.

- [ ] **Step 5: Commit**

```bash
git add internal/finalise
git commit -m "Add per-segment lease manager and persistent one-at-a-time finalising queue"
```

---

### Task 8: Start-up / storage-return reconciliation and full `Reindex`

Implements `recovery.Reconcile` (start-up & storage-return reconciliation + recovery list handed to `finalise.Queue`) and `recovery.Reindex` (synchronous full rebuild of `segments` from disc for `wardreel reindex`, including re-evaluating previously `damaged` files).

**Files:**
- Create: `internal/recovery/reconcile.go`
- Create: `internal/recovery/reconcile_test.go`

- [ ] **Step 1: Write the failing tests**

Create `internal/recovery/reconcile_test.go`:
- `TestReconcileDeletesTmpAndReconcilesDisc`:
  - Sets up storage with valid marker, a matching `.mp4.tmp` file, a DB row whose file is missing on disc, an untracked valid open segment file on disc (with `-fb` in name), and an existing `closed` segment row whose file exists.
  - Runs `Reconcile` and waits for `finalise.Queue` to drain.
  - Asserts: `.tmp` deleted; missing-file row removed; untracked file was inserted as `open` with `Fallback: true` before queue ran and ended up `closed` with non-zero duration; existing `closed` file was not re-classified.
- `TestReconcileRepairsOpenAndInterrupted`: places an open segment with a cut-short trailing fragment, an interrupted-finalise segment, and a creation stub on disc; runs `Reconcile`; asserts stub is deleted (file + row), open and interrupted are repaired to `closed` with exact durations and sizes.
- `TestReconcileLeavesDamagedUntouched`: places a damaged file on disc; asserts `Reconcile` leaves file bytes untouched and records row as `damaged` with `DurationKnown == false`.
- `TestReconcileReadErrorMarksNotClassified`: injects a `segment.ReadError` during classification; asserts file is untouched, row is `unfinalised` with `NotClassified == true`, and `LeaseManager.AcquireServe` refuses it until a later try succeeds.
- `TestReindexReclassifiesDamagedAndPreservesFallback`: inserts a valid closed `-fb.mp4` file whose DB row was previously marked `damaged` (e.g. after a write error where fragments were intact); runs `Reindex`; asserts the row comes back as `closed` with `Fallback == true` and accurate duration.

- [ ] **Step 2: Run tests to verify they fail**

```bash
go test ./internal/recovery -v
```

Expected: compilation fails.

- [ ] **Step 3: Implement `internal/recovery/reconcile.go`**

- `Reconcile(ctx, st *store.Store, storageDir, marker string, q *finalise.Queue, leases *finalise.LeaseManager, log *slog.Logger) error`:
  1. `storage.CheckMarker(storageDir, marker)` -> return error immediately if missing.
  2. Walk `storageDir` (`filepath.WalkDir`):
     - Collect matching `.tmp` files -> delete each (only called when no rewrite is running).
     - Collect matching `.mp4` files mapped by clean path -> `segment.PathInfo`.
  3. Load all existing segment rows from `st`:
     - For each row whose path is not in the disc map: `st.DeleteSegmentByPath(row.Path)` (removed before recording starts/resumes).
     - Track remaining rows by path.
  4. Build recovery list (before recording starts/resumes):
     - For each existing row with state `open` or `unfinalised`: `os.Stat(path)` -> `st.UpdateSegmentBytes(path, size)`, add to recovery list.
     - For each disc file with no DB row: `os.Stat(path)`, ensure camera exists (or skip unknown camera? If camera exists, `st.InsertSegment` with `state=open, bytes=size, start=info.Start, fallback=info.Fallback, durationKnown=false`), add to recovery list.
  5. For every path on the recovery list: `leases.MarkRecovery(path)`.
  6. Enqueue recovery list on `q.EnqueueRecovery(paths)` and return so recording can start immediately.
- `Reindex(ctx, st *store.Store, storageDir, marker string, free segment.FreeSpace, log *slog.Logger) (ReindexReport, error)`:
  - Checks storage marker, deletes matching `.tmp` files, walks all matching `.mp4` files, removes DB rows for missing files, classifies & repairs *every* matching file synchronously (updating or inserting rows with `state`, `duration`, `bytes`, `fallback`, `not_classified`), returns counts (`Closed`, `Unfinalised`, `Damaged`, `Deleted`, `Mismatches`).

- [ ] **Step 4: Run tests and verify they pass**

```bash
go test ./internal/recovery -v -count=1
```

Expected: all tests in `internal/recovery` pass.

- [ ] **Step 5: Commit**

```bash
git add internal/recovery
git commit -m "Add start-up reconciliation, recovery list building, and full reindex"
```

---

### Task 9: Multi-camera manager & missing-storage supervision

Wires `store`, `storage`, `finalise`, `recovery`, `ingest`, `ringbuf`, and `segment.Writer` into a multi-camera manager that runs N cameras concurrently, handles missing storage at start-up and mid-run (pausing and retrying every 10s, reconciling on return), restarts a camera on stream edit, and supports removing a camera with or without deleting its recordings.

**Files:**
- Create: `internal/manager/manager.go`
- Create: `internal/manager/manager_test.go`

- [ ] **Step 1: Write the failing tests**

Create `internal/manager/manager_test.go` (using `internal/rtsptest` + synthetic H.264 clip from `internal/testclip`):
- `TestManagerRecordsMultipleCameras`: configures 2 cameras pointing at 2 `rtsptest` servers, runs manager briefly, stops cleanly; asserts both cameras wrote closed MP4 segments on disc and every file has a matching `closed` row in SQLite with accurate duration and byte size.
- `TestManagerStartsPausedWhenStorageMissing`: configures a storage folder without a marker; starts manager; asserts `Start` succeeds without error, `Status().StorageAvailable == false` with non-empty `StorageError`, and no files are written.
- `TestManagerPausesOnMidRunStorageLossAndResumes`: starts recording with valid marker; deletes the marker file mid-run (simulating an unmounted drive leaving an empty writable folder); verifies recording pauses within one segment and `Status().StorageAvailable == false`; restores the marker file; verifies within the poll interval (shortened to 50ms in test) reconciliation runs and recording resumes cleanly.
- `TestManagerEditRestartsCamera`: updates a camera's stream URL to a second `rtsptest` server via `EditCamera`; verifies the old segment closes cleanly and new segments are recorded from the new stream.
- `TestManagerRemoveCameraKeepOrDelete`:
  - `deleteRecordings=false`: stops camera, sets `removed=1` in DB, keeps segment files & rows.
  - `deleteRecordings=true`: stops camera, cancels/waits for any pending/running finalise via `LeaseManager`, deletes all segment files & rows, deletes camera row.

- [ ] **Step 2: Run tests to verify they fail**

```bash
go test ./internal/manager -v
```

Expected: compilation fails.

- [ ] **Step 3: Implement `internal/manager/manager.go`**

- `Options`: `Store *store.Store`, `Log *slog.Logger` (wrapped with `store.RedactHandler`), `StoragePollInterval time.Duration` (default 10s), `ShutdownLimit time.Duration` (default 10s), `FreeSpace segment.FreeSpace` (default `segment.DiskFree`).
- `Manager`:
  - Holds `leases *finalise.LeaseManager`, `queue *finalise.Queue`, active camera runners (`map[string]*cameraRunner`), storage availability state (`mu`, `storageOK`, `storageErr`).
  - `Start(ctx)`:
    - Loads settings (`storage_dir`, `storage_marker`) and enabled non-removed cameras.
    - Starts `finalise.Queue` with `limit = max(2, 2*len(cameras))` and storage check callback.
    - Checks storage marker: if valid, runs `recovery.Reconcile(...)` before starting camera writers; if missing, marks storage unavailable (`recording paused`) and starts storage-watch goroutine (polls every `StoragePollInterval`; on return runs `recovery.Reconcile` before unpausing writers).
    - Starts one `cameraRunner` per enabled camera.
  - Each `cameraRunner`:
    - Runs `ingest` -> `ringbuf` -> `segment.Writer` (same reconnect/backoff & rotation logic as `internal/record`).
    - When storage is unavailable, `ingest` stays connected (for live view in Plan 4) while the writer pauses and drops groups until storage returns.
    - `Writer.BeforeCreate`: checks `storage.CheckMarker` (if missing, triggers storage-missing transition and returns error) and inserts `open` row into `store`.
    - `Writer.OnCreateAborted`: deletes the pre-inserted row from `store`.
    - `Writer.OnClose`: updates row duration/bytes/state (`open` or `damaged`) in `store`, then hands non-damaged segments to `queue.AddFresh(info)`.
  - `EditCamera(ctx, cam, streams)`: persists changes in `store`, updates `RedactHandler` secrets, restarts that camera's runner if streams/enabled changed.
  - `RemoveCamera(ctx, id string, deleteRecordings bool)`: stops runner; if `!deleteRecordings`, calls `store.MarkCameraRemoved(id)`; if `deleteRecordings`, lists camera's segments, calls `queue.RemovePending` + `leases.BeginDelete` for each, removes file and row, then calls `store.DeleteCamera(id)`.
  - `Stop()`: cancels camera runners, waits for writers to close cleanly, stops `finalise.Queue` with `ShutdownLimit`.
  - `Status()`: returns `StorageAvailable`, `StorageError`, `UnfinalisedCount`, `DamagedCount`, `KeyframeMismatches`.

- [ ] **Step 4: Run tests and verify they pass**

```bash
go test ./internal/manager -v -count=1
```

Expected: all tests in `internal/manager` pass.

- [ ] **Step 5: Commit**

```bash
git add internal/manager
git commit -m "Add multi-camera manager with storage marker supervision and camera lifecycle"
```

---

### Task 10: CLI sub-commands (`reindex`, `reset-admin`) & final verification

Adds `wardreel reindex [--new-database --storage <folder>]` and `wardreel reset-admin` to `cmd/wardreel`, guarded by the exclusive data-folder lock, while keeping `wardreel record` working untouched. Runs the full test suite and race detector.

**Files:**
- Modify: `cmd/wardreel/main.go`
- Modify: `cmd/wardreel/main_test.go`

- [ ] **Step 1: Write the failing tests**

Add to `cmd/wardreel/main_test.go`:
- `TestCLIReindex`: creates a data dir + DB + storage dir with marker and a mix of closed, open, and stub segment files; runs `run(ctx, []string{"reindex", "--data", dataDir}, &stderr)`; asserts exit code `0`, stub deleted, open repaired to `closed`, DB rows match disc.
- `TestCLIReindexNewDatabase`: writes a corrupt `wardreel.db` in `dataDir`, puts a valid storage marker + camera folders with segments in `storageDir`; runs `run(ctx, []string{"reindex", "--data", dataDir, "--new-database", "--storage", storageDir}, &stderr)`; asserts exit code `0`, old corrupt DB moved aside (`wardreel.db.bak-*`), fresh DB adopts the existing marker, each camera folder recreated as a disabled placeholder (`enabled=false, name=folder`), and all segments indexed.
- `TestCLIResetAdmin`: creates DB with `admin_hash` and active sessions; runs `run(ctx, []string{"reset-admin", "--data", dataDir}, &stderr)`; asserts exit code `0`, `admin_hash == ""` and `sessions` empty.
- `TestCLILockRefusesSecondInstance`: acquires `lock.Acquire(dataDir)` in test, runs `reindex` and `reset-admin` against `dataDir`, asserts both exit non-zero and print a clear lock error to `stderr`.
- Keep all existing `wardreel record` tests passing unchanged.

- [ ] **Step 2: Run tests to verify they fail**

```bash
go test ./cmd/wardreel -v
```

Expected: new CLI tests fail (unknown sub-commands `reindex` and `reset-admin`).

- [ ] **Step 3: Implement `reindex` and `reset-admin` in `cmd/wardreel/main.go`**

- Dispatch on `args[0]`:
  - `"record"`: existing behaviour unchanged.
  - `"reindex"`:
    - Flags: `--data <folder>` (required), `--new-database` (bool), `--storage <folder>` (required when `--new-database` is set).
    - Acquires `lock.Acquire(*data)` (defer `Release()`).
    - If `--new-database`:
      - Reads existing storage marker via `storage.ReadMarker(*storageDir)` (fails clearly if missing).
      - Moves existing `wardreel.db` (plus `-wal`/`-shm` if present) to `wardreel.db.bak-<UTC timestamp>`.
      - Opens fresh DB, saves `storage_dir` + adopted `storage_marker`.
      - Scans top-level camera folders in `*storageDir` (matching `ValidCameraID` and containing at least one valid segment file) and creates each as a disabled placeholder camera (`CreatePlaceholderCamera`).
      - Runs `recovery.Reindex`.
    - Otherwise:
      - Opens existing DB (fails clearly if damaged), reads `storage_dir` & `storage_marker` from `settings`, runs `recovery.Reindex`.
    - Logs summary report.
  - `"reset-admin"`:
    - Flags: `--data <folder>` (required).
    - Acquires `lock.Acquire(*data)` (defer `Release()`).
    - Opens existing DB, calls `st.ResetAdmin()`, logs confirmation.

- [ ] **Step 4: Run full verification suite**

```bash
gofmt -l .
go vet ./...
go test ./... -count=1
CGO_ENABLED=1 go test -race ./... -count=1
```

Expected:
- `gofmt -l .` prints nothing.
- `go vet ./...` exits 0.
- `go test ./... -count=1` passes all packages with 0 skipped tests.
- `CGO_ENABLED=1 go test -race ./... -count=1` passes with no `DATA RACE`.

- [ ] **Step 5: Commit**

```bash
git add cmd/wardreel/main.go cmd/wardreel/main_test.go
git commit -m "Add reindex and reset-admin CLI sub-commands with data-folder locking"
```
