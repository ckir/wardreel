# wardreel structured logging: design

Status: approved by the owner (2026-12-05). Approach A was chosen by the owner. The agy consult was waived by the owner for this work.

## 1. Goal

wardreel already logs through `log/slog`, but:
- `serve` builds one `slog.NewTextHandler` on stderr at Info (`cmd/wardreel/main.go`), so there is no format or level choice.
- Nothing is written to disk, and the MSI and .deb install no service wrapper, so the log is lost with the console.
- Context attributes are uneven: `camera` is added by `.With` in `internal/manager/camera.go` and `internal/record/record.go`, and per call elsewhere, and there is no `component`.
- Credential redaction (`store.NewRedactHandler`) wraps only the manager's logger (`internal/manager/manager.go` `New`). The API and `main` log unredacted.

This work delivers:
1. `--log-format text|json` and `--log-level debug|info|warn|error` on `wardreel serve`.
2. A rotating JSON log file in the data directory with a fixed byte budget.
3. Consistent `component`, `camera` and `request_id` attributes, each appearing at most once per line.
4. An authenticated web UI view and API for recent log lines, filterable by level, camera and component, plus a download of the current log file.
5. A level change at runtime from the UI, persisted in the settings row.

Owner decisions: the HTTP access log is at Debug; 4xx, 5xx and slow responses are logged above Debug (section 6). The runtime level is persisted in the DB.

## 2. Non-goals

- OS-native sinks (Windows Event Log, journald), remote shipping, syslog.
- Per-component or per-camera levels. The level is global.
- Changing the logging of the `reindex` and `reset-password` subcommands. They keep their stderr text handlers.
- A configurable log directory, file size or file count. These are constants in v1 of this feature.
- Multi-user roles. "Admin" means an authenticated session, as for every other protected route.

## 3. Package `internal/logging`

### 3.1 Construction

```go
type Format string // "text" or "json"

type Config struct {
    Format  Format     // stderr format; the file is always JSON
    Level   slog.Level // initial level
    Dir     string     // log directory; "" disables the file sink
    Stderr  io.Writer
    Redact  func(slog.Handler) slog.Handler // may be nil; wraps the fan-out
}

type Logging struct {
    Logger *slog.Logger    // root logger handed to every package
    Level  *slog.LevelVar  // shared by all sinks; Set() takes effect immediately
    Ring   *Ring           // UI buffer
    // unexported: sinks, drop counters, file state
}

func New(cfg Config) (*Logging, error) // error only for an invalid Format
func (l *Logging) FilePath() string     // "" when the file sink is disabled
func (l *Logging) FileError() string    // "" when the file sink is healthy
func (l *Logging) Dropped() (stderr, file uint64)
func (l *Logging) Close(ctx context.Context) error // drains the async queues until ctx ends
```

Constants: `FileMaxBytes = 10 << 20`, `FileCount = 5` (the active file plus 4 rotated files, so a 50 MiB budget), `RingSize = 5000`, `QueueLen = 4096` records per async sink, `DropReportEvery = 5 * time.Second`, `ReopenEvery = 30 * time.Second`.

### 3.2 Handler chain

```
Logger -> RedactHandler (store, moved to the root) -> fanout
fanout -> ring sink   (synchronous, in memory)
       -> stderr sink (text or json, through async queue A)
       -> file sink   (json, through async queue B, rotating writer)
```

- **Level gating** happens once, in `fanout.Enabled`, against the shared `LevelVar`. The child handlers are built with `HandlerOptions{Level: slog.LevelDebug}` and never gate.
- **Redaction at the root.** `main` creates the `*store.SecretRegistry`, passes `Redact: func(h) { return store.NewRedactHandler(h, secrets) }` to `logging.New` and the registry to `manager.Options.Secrets` (new field). `internal/logging` imports only the standard library: an import of `store` would link SQLite into every package that tags its logger (`framesource`, `live`, `record`), and the prototype measured that doubling the run time of `TestFFmpegSourceBoundedQueueAndIsolation`, whose helper processes re-execute the test binary. When `Options.Secrets` is nil, the manager creates its own registry and keeps wrapping, as today, so existing tests still pass. When the field is set, the manager only fills the registry and does not wrap again.
- **Reserved keys.** `component`, `camera` and `request_id` are reserved. The fanout's `WithAttrs` takes them out of the attribute list and holds them separately, last value wins. `Handle` emits each set one exactly once, at top level, before the record's other attributes, whatever `WithGroup` nesting is active. Effect: a manager logger with `component=manager` that is later re-tagged `component=record` prints `component=record` once, never twice. A reserved key passed per call (`log.Info("x", "camera", id)`) also wins over an inherited one and is emitted once.
- **Request id from context.** `logging.WithRequestID(ctx, id) context.Context` stores the id. `fanout.Handle` reads it from the ctx argument when no `request_id` attribute is already set. This only works for the `...Context` logging calls, so section 6 converts the API handlers' log calls to them.

### 3.3 Async sinks

- slog's built-in Text and JSON handlers issue exactly one `Write` per record. The async writer copies those bytes into a buffered channel of `QueueLen` entries. If the channel is full, the line is dropped and an atomic per-sink counter is incremented. `Write` never blocks and always returns `len(p), nil`.
- One goroutine per sink drains the channel into the real writer. Drained bytes are written whole, in channel order, so lines are never interleaved. This replaces `main`'s `syncWriter` for logs.
- A reporter goroutine checks the counters every `DropReportEvery`. When a counter has grown since the last report, it logs `Warn "log lines dropped" sink=<stderr|file> count=<delta>` through the root logger, so the warning reaches the other sinks.
- `Close` stops accepting writes, then drains both queues until its ctx ends. `serve` calls it with a 2-second limit after the HTTP and manager shutdown, and before `return`.
- Why stderr is async too: on Windows a console in text-selection (QuickEdit) mode blocks writes to it, and a blocked stderr must not stall a camera goroutine.

### 3.4 Rotating file writer

- Path `<Dir>/wardreel.log`, rotated files `wardreel.log.1` to `wardreel.log.4` (`.1` is the newest). `Dir` is created with 0750 and files are opened append-only with 0640 (Windows ignores the mode bits).
- **Startup.** Open in append mode. The previous run's lines stay. If the existing file is already at or over `FileMaxBytes`, rotate before the first write.
- **Rotation trigger.** Before a write, if `size + len(p) > FileMaxBytes` and size > 0: close the file, delete `.4`, rename `.3` to `.4`, `.2` to `.3`, `.1` to `.2` and the base file to `.1`, then open a new base file. A single line larger than `FileMaxBytes` is still written whole, into a fresh file.
- **Rename failure** (on Windows, another process holding the file without `FILE_SHARE_DELETE`): reopen the base file in append mode and keep writing. Retry the rotation on the next write that crosses the size check, but no sooner than 1 second after the failed attempt. If the base file reaches `2 * FileMaxBytes`, empty it by closing it and reopening it with `O_TRUNC` (on Windows an `O_APPEND` handle has no write-data access, so `Truncate` is denied; measured in the prototype) and write a JSON line `{"level":"WARN","msg":"log file truncated: rotation failed",...}` first. The budget is therefore always at most `FileMaxBytes * (FileCount - 1) + 2 * FileMaxBytes` = 60 MiB.
- **Open or write failure** (no directory, permission, disk full): the file sink goes unhealthy. `FileError()` returns the error text, the line is counted as dropped, and the writer retries the open every `ReopenEvery`. The transition to unhealthy is logged once at Error through the root logger, and the recovery once at Info. The ring and stderr continue.
- For tests, the writer's `rename`, `open` and clock are package-level seams.

### 3.5 Ring

```go
type Entry struct {
    Seq       uint64            `json:"seq"`        // 1-based, monotonic per process
    Time      time.Time         `json:"time"`       // RFC 3339 with nanoseconds in JSON
    Level     string            `json:"level"`      // "DEBUG" | "INFO" | "WARN" | "ERROR"
    Msg       string            `json:"msg"`
    Component string            `json:"component,omitempty"`
    Camera    string            `json:"camera,omitempty"`
    RequestID string            `json:"request_id,omitempty"`
    Attrs     map[string]string `json:"attrs,omitempty"`
}

type Query struct {
    After     uint64     // return entries with Seq > After
    MinLevel  slog.Level // zero value is slog.LevelInfo: pass LevelDebug for everything
    Camera    string     // "" = any
    Component string     // "" = any
    Limit     int        // 1..1000; 0 means 200
}

func (r *Ring) Query(q Query) (entries []Entry, oldest uint64, last uint64)
```

- A fixed array of `RingSize` entries behind a mutex, holding entries after redaction.
- Attribute values are flattened to strings with `slog.Value.Resolve().String()`. Groups become dotted keys (`group.key`), `time.Time` uses RFC 3339 with nanoseconds, and `error` uses `Error()`.
- `Query` returns matches in ascending `Seq` order, at most `Limit` of them (a `Limit` over 1000 is clamped). `oldest` is the oldest Seq still held, and `last` is the newest Seq written. A client whose `After + 1 < oldest` has missed lines and shows a gap marker. Level filtering uses `MinLevel`: entries at or above it.
- The ring records everything that passes the level gate. Lowering the level later does not remove entries already held.

## 4. Attribute conventions

- `component` names the Go package that logs: `main`, `manager`, `record`, `live`, `api`, `finalise`, `retention`, `recovery`, `framesource`, plus `logging` for the logging package's own lines. Every package entry point that receives a logger applies `With("component", "<name>")` itself, so tests also get the tag: `api.NewServer`, `manager.New`, `finalise.New`, `retention.New`, `framesource.NewFFmpegSource`, `live.NewService`, `record.Run` (which also sets `camera`), `recovery.Reconcile` and `recovery.Reindex`. Children receive the creator's logger and re-tag, which section 3.2 makes safe.
- `camera` is set once per camera with `With("camera", id)` by the manager. That code already exists at `internal/manager/camera.go` (two sites) and `internal/manager/manager.go` (one site). Per-call `"camera", id` pairs remain valid and win, again by section 3.2.
- `request_id`: section 6.
- No other key is reserved. `err` stays the key for errors (existing convention).

## 5. Level: flag, persisted setting, runtime change

- **Schema migration 2:** `ALTER TABLE settings ADD COLUMN log_level TEXT NOT NULL DEFAULT ''`. `CurrentSchemaVersion` becomes 2, and `store.Settings` gains `LogLevel string`, read by `GetSettings`. The only writer is the new `Store.SetLogLevel(level string) error`; `UpdateSettings` leaves the column alone. Reason: `Manager.UpdateSettings` reads the whole row, edits it and writes it back, so if `UpdateSettings` wrote `log_level`, a level change made meanwhile would be overwritten with the stale value.
- **Downgrade consequence:** once v0.2 opens a data directory, v0.1.0 refuses it with `ErrFutureSchema`. This follows the existing forward-only migration policy. It is the first migration since the v0.1.0 release, so the release notes must say so.
- **Startup precedence:** an explicitly passed `--log-level` flag wins (detected with `flag.Visit`); otherwise the settings value when non-empty; otherwise `info`. The flag is not written to the DB. The first line after startup is `Info "logging started" log_level=<l> level_source=<flag|settings|default> format=<f> file=<path or "">` (`log_level`, not `level`: `level` is slog's built-in key and a second one would make duplicate JSON keys).
- **Startup window:** `serve` runs at the less strict of the resolved level and Info until it has logged `wardreel listening`, then sets the resolved level. Otherwise a saved level of warn or error would hide the listen address.
- **Runtime change:** `PUT /api/v1/system/settings` accepts `"log_level": "debug"|"info"|"warn"|"error"`. Any other value, including `""`, returns 400 `invalid log_level`. `log_level` is validated before anything is written. A request carrying only `log_level` does not touch the storage settings; otherwise the storage settings are applied first, as today, and then `SetLogLevel` runs. If persisting fails, the response is 500 and the runtime level is unchanged. When the server has no `Logging` (tests, embedders), a `log_level` request answers 503 `logging unavailable`. On success the value is persisted, `Level.Set` is called, and `Info "log level changed" from=<old> to=<new>` is logged. The new level applies to the very next record. A started process whose level came from the flag also changes at runtime; the flag only governs startup.
- `GET /api/v1/system` adds `"log_level"` (the current runtime level, lower case), `"log_file"` (path or `""`) and `"log_file_error"` (`""` when healthy). Parsing accepts the four names case-insensitively, plus `warning` for warn.

## 6. HTTP request logging

Middleware sits in `Server.ServeHTTP`, around everything (API and UI):
- **Request id:** 8 random bytes from `crypto/rand`, as 16 hex characters. It is set as the response header `X-Request-Id` and in the context with `logging.WithRequestID`. An incoming `X-Request-Id` header is ignored (forwarded headers are not trusted, per spec).
- **Status capture:** a `ResponseWriter` wrapper records the status, bytes and the time the header was written. It implements `Unwrap() http.ResponseWriter` so `http.NewResponseController` (used by `internal/api/sse.go` and live) still reaches `Flush` and `SetWriteDeadline`.
- **The line:** after the handler returns, one record `msg="http request"` with `method`, `path` (`URL.Path` only, the query is never logged), `status` (200 when never written), `bytes`, `ttfb_ms` and `duration_ms`. The client address is not logged.
- **Level:** 5xx → Warn; 4xx → Info; otherwise, if `ttfb_ms > 1000` → Warn (slow; time to first byte, so long-lived streams are not "slow"); otherwise Debug.
- **Excluded:** `GET /api/v1/logs` is never logged at Debug, since a polling log viewer would otherwise log itself. Its 4xx and 5xx lines still are.
- Every `s.log.<Level>(...)` call inside API handlers becomes `s.log.<Level>Context(r.Context(), ...)` so errors carry the request id.

## 7. Log API

`GET /api/v1/logs?after=<uint>&level=<debug|info|warn|error>&camera=<id>&component=<name>&limit=<1..1000>` (authenticated):
- All parameters are optional. Defaults: after=0, level=debug, limit=200. An invalid number, level or limit returns 400 with a message naming the parameter (`invalid after`, `invalid level`, `invalid limit`). Without `Logging` the endpoint answers 404 `logs unavailable`.
- The response is `200 {"entries":[Entry...], "oldest_seq":N, "last_seq":N, "dropped":{"stderr":N,"file":N}}`. `entries` is `[]` when empty, never `null`.

`GET /api/v1/logs/file` (authenticated): streams the current `wardreel.log` with `Content-Type: application/x-ndjson` and `Content-Disposition: attachment; filename="wardreel.log"`. It returns 404 `log file disabled` when the file sink is disabled, and 503 when the file cannot be opened: the message is `FileError()`, or `log file not created yet` when nothing has been written, or the open error. The download is a snapshot read; concurrent appends may or may not be included.

## 8. Web UI

- A new "Logs" view in a new module `internal/webui/static/logs.js` (`mountLogsView`), at the route `/logs`, linked from the top navigation:
  - Filters: level select (default info), camera select (from `/api/v1/cameras`), component select (the fixed list in section 4).
  - Polls every 2 s with `after=<last_seq seen>` and appends rows, keeping at most 2000 rows in the DOM.
  - Shows a gap row when `oldest_seq > after + 1`.
  - A Pause/Resume button stops polling. A filter change clears the list and restarts from `after=0`.
  - Columns: time (local), level, component, camera, message; the attributes expand on click. Text is set with `textContent` (no HTML injection).
  - A "Download log file" link to `/api/v1/logs/file`, hidden when `log_file` is `""`.
  - A non-zero `dropped` total shows as a warning badge.
- The System view gains a "Logging" card: a "Log level" select that saves on change (`PUT {"log_level": ...}`, separate from the storage form so a level change never restarts cameras), the log file path, a `log_file_error` alert and a "View logs" link.

## 9. `serve` wiring (`cmd/wardreel/main.go`)

- New flags: `--log-format` (default `text`) and `--log-level` (default `info`). Invalid values print the usage and exit 2, like other flag errors. The `usage` text gains both.
- The order is driven by precedence (section 5), which needs the store, and by the lock-and-store errors, which happen before logging exists:
  1. Parse the flags.
  2. Acquire the lock and open the store. Errors here print to stderr as today.
  3. Read the settings, resolve the level, and call `logging.New` with `Dir = <data>/logs`.
  4. Use `Logging.Logger.With("component","main")` for `main`'s own lines, and pass `Logging.Logger` to the manager and api packages (they tag themselves).
  5. Set `http.Server.ErrorLog` to `slog.NewLogLogger(<api-tagged handler>, slog.LevelError)`.
  6. `defer Logging.Close` with a 2 s limit, as the last step of shutdown.
- The api `Options` gain `Logging *logging.Logging` (optional). The prototype found no need for an interface: tests build a real one with `logging.New`.
- `logging.New` writes stderr through the existing `syncWriter`, so the setup-code line printed with `fmt` and the log lines never interleave mid-line.

## 10. Testing

Tests are written before code, per task. Required tests:
- **logging/fanout:** JSON validity of every file line; reserved keys appear exactly once and are last-wins across nested `With` and `WithGroup`; a per-call reserved key overrides an inherited one; a request id comes from ctx; gating follows `LevelVar.Set` on the very next record.
- **Redaction:** a registered secret appearing in a message, an attribute, an error value or a grouped attribute is absent from stderr, file and ring output.
- **Async:** with a sink writer that blocks forever, 10 000 `Info` calls return within 1 s; the drop counter equals the lines not delivered; a drop warning reaches the ring; `Close` returns by its deadline.
- **Rotation:**
  - size trigger, renaming and count (never more than 5 files);
  - an oversize single line;
  - startup with an over-size file;
  - rename failure through the seam: writes continue, then a truncate at 2× with the warning line first;
  - open failure: unhealthy, `FileError` set, a retry after `ReopenEvery` on the fake clock, Error then Info transition lines.
- **Ring:** wraparound; `oldest` and `last`; the `After` cursor; level, camera and component filters; the limit bounds; attribute flattening (groups, time, error).
- **Store:** a v1 → v2 migration test on a v1 database fixture; `LogLevel` round-trips.
- **API:**
  - logs endpoint parameters and 400s, unauthenticated 401, empty `entries` is `[]`;
  - file endpoint 200, 404 and 503;
  - system GET fields; PUT `log_level` valid and invalid, with the level applied to the next record;
  - middleware: `X-Request-Id` present and 16 hex characters; the request id lands on a handler error line; status levels 5xx/4xx/2xx/slow; the logs endpoint is not access-logged at Debug; the SSE stream still flushes through the wrapper (existing SSE tests pass unchanged).
- **main:** precedence (flag > settings > default); invalid flag values exit 2; JSON mode gives one valid JSON object per stderr line, each with `component`, and no duplicate `level`/`msg` keys in the file; a saved level of error still shows the startup lines.
- **Dependencies:** a test pins `internal/logging` to standard-library imports only.
- **UI:** there is no browser test runner in the repo; UI coverage is `TestWebUIEmbeddedAssetsAndRoutes` (`internal/webui/webui_test.go`). It gains asserts that the Logs view code and the log-level control ship in the embedded assets. The behaviour check is done by the driver in Chrome (Claude in Chrome), recorded in the plan's verification step: open Logs, see the "logging started" line, change the level to debug from settings, and see a debug "http request" line appear.

## 11. Decision record

- 2026-12-05, owner: persist the level with DB migration 2 (section 5), accepting that v0.1.0 cannot open an upgraded data directory. Rejected alternative: a `<data>/logging.json` file.
