# wardreel Plan 4: Live View, Access Control, HTTP API, Embedded Web UI, and `serve` Command — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Deliver WebRTC live view (`internal/live`), access control (`internal/auth`), HTTP JSON API & range-request segment playback (`internal/api`), the self-contained embedded static web UI (`internal/webui`), supporting extensions in `internal/store`, `internal/segment`, `internal/ringbuf`, and `internal/manager`, and the `wardreel serve` foreground CLI (replacing the temporary `wardreel record` subcommand).

**Architecture:** `ringbuf` remains the single source per camera stream; `internal/live` subscribes to `ringbuf` via `pion/webrtc/v4` with non-blocking drop semantics and LAN-only ICE host candidates (no FFmpeg, no STUN/TURN). `internal/auth` implements the one-time setup code (>=128-bit entropy), `argon2id` password hashing capped at 2 concurrent hashes, `HttpOnly`/`SameSite=Strict` 30-day session cookies, `Origin`-header CSRF defense, and bounded per-IP / `/64` IPv6 + global rate limits ignoring forwarded headers. `internal/api` exposes `/api/v1` endpoints, SSE status/motion updates, 24h timeline queries, and range-request segment playback via `LeaseManager.AcquireServe`, Windows delete-share file opens (`FILE_SHARE_DELETE`), open-head validation, and strong versioned ETags for `If-Range`. `internal/webui` embeds static HTML/CSS/ES modules directly into the binary via `embed.FS` with zero front-end build step or external assets.

**Tech Stack:** Go 1.26+, existing `internal/store`, `internal/ringbuf`, `internal/segment`, `internal/finalise`, `internal/storage`, `internal/motion`, `internal/manager`, `golang.org/x/sys` v0.50.0, `golang.org/x/crypto` (argon2, BSD-3-Clause), `github.com/pion/webrtc/v4` (MIT).

**Spec:** `docs/superpowers/specs/2026-11-29-wardreel-core-engine-design.md`, sections 4, 5, 6.4 (delete sharing), 6.5, 6.7, 7.4 (FFmpeg CLI-only), 8.1–8.4, 9, 10, and 11. Follows Plan 2b (`31db7de`).

---

## Prerequisites & Rules

Check before Task 1:

```bash
go version
git status --short
go test ./... -count=1
```

**Disciplines:**
- **TDD:** Write failing tests first, verify failure, implement minimal clean code, verify pass under `-race`, commit.
- **Strict licensing (Spec section 11):** Only add permissive dependencies (`golang.org/x/crypto` BSD-3-Clause, `github.com/pion/webrtc/v4` MIT) and record them in Spec section 11. Verify no copyleft dependencies enter `go.mod`.
- **Single source & isolation (Spec section 5):** `internal/live` reads only from `ringbuf.Buffer`; slow WebRTC viewers drop their own packets and never block `ingest` or `recorder`.
- **Credential hygiene (Spec section 8.2):** Passwords are never returned in API responses or written to logs; camera RTSP URLs strip embedded credentials before storage and errors are redacted.
- **No external web assets (Spec section 3):** All UI files under `internal/webui/static/` are self-contained HTML/CSS/JS embedded via `//go:embed`.
- **One logical commit per task** on `main`. Do not push without owner confirmation.

---

## Spec Coverage Table (Section 10)

Every rule of sections 6.4 (Windows delete sharing), 6.5, 6.7, 7.4 (FFmpeg CLI-only), 8.1–8.4, 9 (live/playback/shutdown), 10, and 11 covered by Plan 4 maps to named tests:

| Spec rule | Test(s) | Task |
|---|---|---|
| Licensing & schema auth/segment extensions (`SetAdminHashIfEmpty`, sessions, `GetSegmentByID`, `ListSegmentsForRange`, `TotalAllSegmentBytes`) | `TestAuthStoreSetupOnceAndSessions`, `TestSegmentLookupRangeAndTotalBytes` | 1 |
| Open-segment head validation (`ValidateOpenHead`) & Windows delete-sharing (`FILE_SHARE_DELETE` while open for read) | `TestValidateOpenHeadAndModifiedHead`, `TestOpenForReadAllowsDeleteWhileOpen` | 1 |
| One-time setup code (>=128-bit, wrong/reused/rate-limited/disabled once admin exists) | `TestAuthSetupLifecycleAndConcurrency` | 2 |
| `argon2id` hash, max 2 concurrent hashes (`PasswordHasher`), `HttpOnly`+`SameSite=Strict` 30-day session cookie & logout | `TestAuthHashConcurrencyLimitAndSessionCookies` | 2 |
| `Origin` rule (exact host:port match on state-changing routes; absent `Origin` allowed) | `TestAuthOriginRule` | 2 |
| Failed login rate limit (5 per IP / 1 min, `/64` IPv6 grouping, forwarded headers ignored, bounded eviction + 10/min global backstop) | `TestAuthRateLimitPerIPv6GlobalAndHeaders` | 2 |
| `ringbuf` non-blocking audio stream subscriber (`SubscribeAudio`), SPS dimensions, B-frame live warning, live zone reload, SSE events, `TestRTSP` (scheme/10s timeout/single-flight/redaction) | `TestRingbufAudioSubscribeNonBlocking`, `TestManagerLiveAPIZonesSettingsAndTestRTSP` | 3 |
| WebRTC live view from `ringbuf` (H.264/H.265, Opus audio vs AAC video-only, LAN host ICE, max 4 viewers, slow viewer isolation) | `TestLiveWebRTCH264VideoAndOpusAudio`, `TestLiveViewerCapAndSlowViewerIsolation` | 4 |
| HTTP API routes & access control (auth gate, JSON strictness rejecting `ffmpeg_path`, credentials stripped/absent from responses, `Add/Edit/Remove` camera, zones, snapshot, SSE, `PUT /system/settings`) | `TestAPIRoutesAuthAndAccessControl`, `TestAPICamerasZonesSettingsAndSSE` | 5 |
| Timeline 24h range query (no file paths exposed, open segments excluded) & segment playback (`206` range, open `404`, damaged `409`, busy/unclassified `503`+`Retry-After`, bad open head `409`, `If-Range` across finalise/rewrite, delete-while-reading on Windows) | `TestAPITimelineAndSegmentPlayback`, `TestAPIPlaybackAcrossFinaliseAndWindowsDelete` | 6 |
| Embedded static Web UI served cleanly with all views and no external CDN/build dependencies | `TestWebUIEmbeddedAssetsAndRoutes` | 7 |
| CLI `serve` startup, one-time setup code printed once, graceful shutdown, lock refusal, `record` command removed (`reindex` & `reset-admin` preserved) | `TestServeCommandLifecycleAndRemovedRecord` | 8 |
| Cross-OS vet (`windows`/`linux`/`darwin`), zero races across all packages | Full suite `gofmt`, `go vet`, `go test -race ./...` | 9 |

---

## File Structure

| File | Responsibility |
|---|---|
| `go.mod`, `go.sum`, `docs/superpowers/specs/2026-11-29-wardreel-core-engine-design.md` | Add `golang.org/x/crypto/argon2` and `github.com/pion/webrtc/v4`; record licences in Section 11 |
| `internal/store/auth.go`, `internal/store/segments.go` | Atomic setup hash, session CRUD, `GetSegmentByID`, `ListSegmentsForRange`, `TotalAllSegmentBytes` |
| `internal/segment/open_windows.go`, `open_other.go`, `serve.go` | Delete-share read opens (`FILE_SHARE_DELETE` on Windows) and open-layout head validator |
| `internal/auth/password.go`, `ratelimit.go`, `auth.go` | Setup code, `argon2id` 2-slot hasher, session cookies, CSRF `Origin`, per-IP/`/64`/global rate limiter |
| `internal/ringbuf/ringbuf.go` | Non-blocking `SubscribeAudio` for live Opus WebRTC |
| `internal/manager/sps.go`, `rtsp_test_conn.go`, `camera.go`, `manager.go` | SPS width/height, rolling bitrate, B-frame warning, `AddCamera`, `ReplaceZones`, `UpdateSettings`, `TestRTSP`, SSE events, `MainBuffer` |
| `internal/live/live.go` | WebRTC SFU-style single-stream sender (`pion/webrtc/v4`) reading only `ringbuf` |
| `internal/api/server.go`, `auth.go`, `system.go`, `cameras.go`, `sse.go`, `playback.go` | `/api/v1` router, middleware, JSON handlers, SSE stream, timeline & range playback |
| `internal/webui/webui.go`, `static/*` | `embed.FS` handler and standalone HTML/CSS/JS SPA |
| `cmd/wardreel/main.go`, `README.md` | Foreground `serve` command, setup code output, removal of `record` subcommand |

---

### Task 1: Dependencies, Store Auth/Playback Extensions & Delete-Share Segment Serving

**Files:**
- Modify: `go.mod`, `go.sum`
- Modify: `docs/superpowers/specs/2026-11-29-wardreel-core-engine-design.md` (Section 11)
- Create: `internal/store/auth.go`, `internal/store/auth_test.go`
- Modify: `internal/store/segments.go`, `internal/store/segments_test.go`
- Create: `internal/segment/open_windows.go`, `internal/segment/open_other.go`, `internal/segment/serve.go`, `internal/segment/serve_test.go`

- [ ] **Step 1: Add required permissive dependencies and document licences**
  Run `go get golang.org/x/crypto/argon2 github.com/pion/webrtc/v4`, inspect `go.mod`, verify only MIT/BSD/Apache/ISC licences, and update Spec section 11 with the exact `golang.org/x/crypto` version (BSD-3-Clause). `pion/webrtc` (MIT) is already noted in Section 11.
- [ ] **Step 2: Write failing tests** (`TestAuthStoreSetupOnceAndSessions`, `TestSegmentLookupRangeAndTotalBytes`, `TestValidateOpenHeadAndModifiedHead`, `TestOpenForReadAllowsDeleteWhileOpen`).
- [ ] **Step 3: Run tests to verify failure:**
  `go test ./internal/store ./internal/segment -run 'TestAuthStoreSetupOnceAndSessions|TestSegmentLookupRangeAndTotalBytes|TestValidateOpenHeadAndModifiedHead|TestOpenForReadAllowsDeleteWhileOpen' -v`
- [ ] **Step 4: Implement**
  - `internal/store/auth.go`: `Session` struct, `HasAdmin`, `GetAdminHash`, `SetAdminHashIfEmpty`, `CreateSession`, `GetSession`, `DeleteSession`, `DeleteExpiredSessions`.
  - `internal/store/segments.go`: `GetSegmentByID`, `ListSegmentsForRange(cameraID string, from, to time.Time, includeOpen bool)`, `TotalAllSegmentBytes`.
  - `internal/segment/open_windows.go` (`//go:build windows`): `OpenForRead(path string) (*os.File, error)` using `windows.CreateFile` with `FILE_SHARE_READ|FILE_SHARE_WRITE|FILE_SHARE_DELETE`.
  - `internal/segment/open_other.go` (`//go:build !windows`): `OpenForRead(path string) (*os.File, error)` calling `os.Open`.
  - `internal/segment/serve.go`: `ValidateOpenHead(path string) error` confirming the file starts with valid open `ftyp` (`mp42` + compatible open brands), `free` slot, 16-byte `free` box at `F+S`, and `moov` header after it.
- [ ] **Step 5: Verify:**
  `CGO_ENABLED=1 go test -race ./internal/store ./internal/segment -count=1 && go vet ./internal/store ./internal/segment`
  Cross-OS: `GOOS=linux GOARCH=amd64 go vet ./internal/segment && GOOS=darwin GOARCH=amd64 go vet ./internal/segment`
- [ ] **Step 6: Commit:**
  `git commit -m "Add auth/playback store queries and delete-share segment helpers"`

---

### Task 2: Access Control — Setup Code, Argon2id, Sessions, CSRF Origin & Rate Limiter (`internal/auth`)

**Files:**
- Create: `internal/auth/password.go`
- Create: `internal/auth/ratelimit.go`
- Create: `internal/auth/auth.go`
- Create: `internal/auth/auth_test.go`

- [ ] **Step 1: Write failing tests** (`TestAuthSetupLifecycleAndConcurrency`, `TestAuthHashConcurrencyLimitAndSessionCookies`, `TestAuthOriginRule`, `TestAuthRateLimitPerIPv6GlobalAndHeaders`).
- [ ] **Step 2: Run tests to verify failure:** `go test ./internal/auth -v`
- [ ] **Step 3: Implement**
  - `password.go`: Argon2id (`time=1, mem=64*1024, threads=4, keyLen=32`), 16-byte `crypto/rand` salt, `PasswordHasher` semaphore of capacity `2` respecting `ctx.Done()`, constant-time comparison.
  - `ratelimit.go`: `RateLimiter` parsing IP strictly from `RemoteAddr` (ignoring `X-Forwarded-For`/`Forwarded`), `/64` masking for IPv6, lockout after 5 failures for 1 minute, bounded entry table evicting oldest on capacity, global backstop of 10 failures per minute.
  - `auth.go`: `Service` generating 128-bit+ setup code when admin unset, constant-time `Setup` (consuming code atomically via `SetAdminHashIfEmpty`, disabling setup afterwards), `Login` / `Logout` / `Authenticate` (SHA-256 hex token hashes in SQLite `sessions`, 30-day TTL), `SetSessionCookie` (`HttpOnly`, `SameSite=Strict`), `CheckOrigin` enforcing exact host:port match when `Origin` is present on state-changing methods.
- [ ] **Step 4: Verify:**
  `CGO_ENABLED=1 go test -race ./internal/auth -v -count=1 && go vet ./internal/auth`
- [ ] **Step 5: Commit:**
  `git commit -m "Add auth package with setup code, argon2id, sessions, CSRF, and rate limiting"`

---

### Task 3: Manager & Ringbuf Extensions for Live View, API, Zones, Settings & RTSP Test

**Files:**
- Modify: `internal/ringbuf/ringbuf.go`, `internal/ringbuf/ringbuf_test.go`
- Create: `internal/manager/sps.go`, `internal/manager/rtsp_test_conn.go`
- Modify: `internal/manager/camera.go`, `internal/manager/manager.go`, `internal/manager/manager_test.go`

- [ ] **Step 1: Write failing tests** (`TestRingbufAudioSubscribeNonBlocking`, `TestManagerLiveAPIZonesSettingsAndTestRTSP`).
- [ ] **Step 2: Run tests to verify failure:**
  `go test ./internal/ringbuf ./internal/manager -run 'TestRingbufAudioSubscribeNonBlocking|TestManagerLiveAPIZonesSettingsAndTestRTSP' -v`
- [ ] **Step 3: Implement**
  - `internal/ringbuf`: `AudioUnitEvent` and non-blocking `SubscribeAudio(depth int) (<-chan AudioUnitEvent, func())`.
  - `internal/manager/sps.go`: Extract `Width`/`Height` from H.264/H.265 SPS (`mediacommon`).
  - `internal/manager/camera.go`: Track `Width`, `Height`, rolling `BitrateBps`, `HasBFrames` (`"live view unsupported"` warning), live `MotionScores` map per zone, `reloadZones`, and status transition notifications.
  - `internal/manager/rtsp_test_conn.go` & `manager.go`: Add `AddCamera`, `ReplaceZones`, `UpdateSettings`, `MainBuffer`, `SubscribeStatus`, and single-flight 10s-bounded `TestRTSP` (accepting only `rtsp`/`rtsps`, redacting credentials on error).
- [ ] **Step 4: Verify:**
  `CGO_ENABLED=1 go test -race ./internal/ringbuf ./internal/manager -count=1 && go vet ./internal/ringbuf ./internal/manager`
- [ ] **Step 5: Commit:**
  `git commit -m "Extend ringbuf and manager for live view, zones, settings, and RTSP testing"`

---

### Task 4: WebRTC Live View (`internal/live`)

**Files:**
- Create: `internal/live/live.go`
- Create: `internal/live/live_test.go`

- [ ] **Step 1: Write failing tests** (`TestLiveWebRTCH264VideoAndOpusAudio`, `TestLiveViewerCapAndSlowViewerIsolation`).
- [ ] **Step 2: Run tests to verify failure:** `go test ./internal/live -v`
- [ ] **Step 3: Implement**
  - `Service` using `pion/webrtc/v4` (`ICEServers: nil` for LAN-only host candidates), `MaxViewersPerCamera` default `4` (`ErrViewerLimitReached`), H.264/H.265 `TrackLocalStaticSample` fed exclusively from `ringbuf.SubscribeUnits` (prepending parameter sets on keyframes & drops), optional Opus audio track from `SubscribeAudio` (video-only when camera audio is AAC/G.711/none), automatic viewer slot release on close/disconnect/service shutdown, isolated slow-viewer drops.
- [ ] **Step 4: Verify:**
  `CGO_ENABLED=1 go test -race ./internal/live -v -count=1 && go vet ./internal/live`
- [ ] **Step 5: Commit:**
  `git commit -m "Add WebRTC live view service backed by ringbuf"`

---

### Task 5: HTTP API — Auth, System, Cameras, Zones, Snapshots & SSE (`internal/api`)

**Files:**
- Create: `internal/api/server.go`
- Create: `internal/api/auth.go`
- Create: `internal/api/system.go`
- Create: `internal/api/cameras.go`
- Create: `internal/api/sse.go`
- Create: `internal/api/api_test.go`

- [ ] **Step 1: Write failing tests** (`TestAPIRoutesAuthAndAccessControl`, `TestAPICamerasZonesSettingsAndSSE`).
- [ ] **Step 2: Run tests to verify failure:** `go test ./internal/api -v`
- [ ] **Step 3: Implement**
  - Middleware enforcing `auth.CheckOrigin` on state-changing requests and `auth.Authenticate` on all API routes except `/api/v1/auth/{status,setup,login}` and UI routes.
  - Auth endpoints (`/api/v1/auth/status`, `setup`, `login`, `logout`).
  - System endpoints (`GET /api/v1/system`, `PUT /api/v1/system/settings` with strict `DisallowUnknownFields()` rejecting unknown fields such as `ffmpeg_path`).
  - Camera endpoints (`GET/POST /api/v1/cameras`, `GET/PUT/DELETE /api/v1/cameras/{id}`, `POST /api/v1/cameras/test`, `GET/PUT /api/v1/cameras/{id}/zones`, `GET /api/v1/cameras/{id}/snapshot`, `POST /api/v1/cameras/{id}/live/offer`), never returning credentials, all timestamps in UTC RFC3339.
  - `GET /api/v1/events/stream` SSE stream emitting camera status and motion updates.
- [ ] **Step 4: Verify:**
  `CGO_ENABLED=1 go test -race ./internal/api -v -count=1 && go vet ./internal/api`
- [ ] **Step 5: Commit:**
  `git commit -m "Add HTTP JSON API handlers, SSE stream, and access control middleware"`

---

### Task 6: HTTP API — Timeline & Range-Request Segment Playback (`internal/api/playback.go`)

**Files:**
- Create: `internal/api/playback.go`
- Create: `internal/api/playback_test.go`

- [ ] **Step 1: Write failing tests** (`TestAPITimelineAndSegmentPlayback`, `TestAPIPlaybackAcrossFinaliseAndWindowsDelete`).
- [ ] **Step 2: Run tests to verify failure:**
  `go test ./internal/api -run 'TestAPITimeline|TestAPIPlayback' -v`
- [ ] **Step 3: Implement**
  - `GET /api/v1/cameras/{id}/timeline?from=...&to=...`: max 24h window, UTC RFC3339, returns segments (by numeric `id`, never filesystem path, excluding `open` segments) and motion events.
  - `GET /api/v1/segments/{id}`:
    - Not found or `Open` -> `404`.
    - `Damaged` -> `409 Conflict`.
    - `Unfinalised`: `NotClassified` -> `503` + `Retry-After: 5`; acquire `LeaseManager.AcquireServe` (`ErrBusy` -> `503` + `Retry-After: 5`); validate live head via `segment.ValidateOpenHead` (invalid -> `409`).
    - `Closed`: acquire `LeaseManager.AcquireServe` (`ErrBusy` -> `503` + `Retry-After: 5`).
    - Open via `segment.OpenForRead` (`FILE_SHARE_DELETE` on Windows), set `Content-Type: video/mp4`, `Cache-Control: private, no-cache`, strong versioned `ETag` (`"v<version>-<size>"`), call `http.ServeContent(w, r, "", time.Time{}, f)` so `If-Range` and range requests use only the ETag validator.
- [ ] **Step 4: Verify:**
  `CGO_ENABLED=1 go test -race ./internal/api -v -count=1 && go vet ./internal/api`
- [ ] **Step 5: Commit:**
  `git commit -m "Add 24h timeline endpoint and range-request segment playback"`

---

### Task 7: Embedded Static Web UI (`internal/webui`)

**Files:**
- Create: `internal/webui/webui.go`
- Create: `internal/webui/webui_test.go`
- Create: `internal/webui/static/index.html`
- Create: `internal/webui/static/styles.css`
- Create: `internal/webui/static/app.js`
- Create: `internal/webui/static/live.js`
- Create: `internal/webui/static/timeline.js`
- Create: `internal/webui/static/zones.js`

- [ ] **Step 1: Write failing test** (`TestWebUIEmbeddedAssetsAndRoutes`).
- [ ] **Step 2: Run test to verify failure:** `go test ./internal/webui -v`
- [ ] **Step 3: Implement**
  - `webui.go`: `//go:embed static/*` returning `http.Handler` serving static assets and SPA fallback without external dependencies.
  - Static SPA implementing Setup, Login, Live grid, Camera view (live + 24h timeline + sequential `<video>` playback across segments), Cameras (status, Add/Edit with "Test connection", Remove), Zone editor (snapshot overlay, include/exclude polygon drawing, sensitivity sliders, live motion meter via SSE), and System (storage, retention/slot settings, FFmpeg status & install hint).
- [ ] **Step 4: Verify:**
  `CGO_ENABLED=1 go test -race ./internal/webui -v -count=1 && go vet ./internal/webui`
- [ ] **Step 5: Commit:**
  `git commit -m "Add embedded static web UI"`

---

### Task 8: `cmd/wardreel` `serve` Command & Removal of Temporary `record` Command

**Files:**
- Modify: `cmd/wardreel/main.go`
- Modify: `cmd/wardreel/main_test.go`
- Modify: `README.md`

- [ ] **Step 1: Write failing tests** (`TestServeCommandLifecycleAndRemovedRecord`, plus update existing tests if needed for removal of `record`).
- [ ] **Step 2: Run tests to verify failure:** `go test ./cmd/wardreel -v`
- [ ] **Step 3: Implement**
  - Default / `serve` subcommand (`--data`, `--listen` default `0.0.0.0:8710`, `--ffmpeg` CLI-only): lock data folder, open store, init `auth.Service` (print one-time setup code when no admin exists), start `manager.Manager`, `live.Service`, `api.Server`, `http.Server`, handle `SIGINT`/`SIGTERM` graceful shutdown.
  - Keep `reindex` and `reset-admin`; remove `record` subcommand; update `README.md`.
- [ ] **Step 4: Verify:**
  `CGO_ENABLED=1 go test -race ./cmd/wardreel -v -count=1 && go vet ./cmd/wardreel`
- [ ] **Step 5: Commit:**
  `git commit -m "Replace temporary record CLI with foreground serve command"`

---

### Task 9: Final Full Plan 4 Code Review & Verification

- [ ] **Step 1: Full code review** across all Plan 4 commits (`31db7de..HEAD`), resolving any Critical or Important issues.
- [ ] **Step 2: Run full verification suite:**
  - `gofmt -l .` (clean)
  - `go vet ./...`
  - `GOOS=linux GOARCH=amd64 go vet ./...` and `GOOS=darwin GOARCH=amd64 go vet ./...`
  - `go test ./... -count=1` (0 failures, 0 unexpected skips)
  - `CGO_ENABLED=1 go test -race ./... -count=1` (0 failures, 0 data races, 0 unexpected skips)
  - `git status --short` (clean working tree; do NOT push)
