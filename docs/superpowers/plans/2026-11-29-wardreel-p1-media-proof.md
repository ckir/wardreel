# wardreel Plan 1: Media and Format Proof — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A `wardreel record` command that records one RTSP camera (H.264 or H.265) to fragmented MP4 segment files, proven by automated tests on Windows, Linux and macOS, plus the two experiments that settle the spec's open questions about browser seeking and audio.

**Architecture:** One Go module. `ingest` reads RTSP with `gortsplib` and emits access units; `ringbuf` groups them by keyframe in memory; `segment` writes each keyframe group as one fMP4 fragment with `mediacommon`; `record` keeps the camera connected and wires the three together; `cmd/wardreel` is the command line. An in-process RTSP test server (`rtsptest`) and FFmpeg-generated clips (`testclip`) drive the tests.

**Tech Stack:** Go 1.26 or newer, `github.com/bluenviron/gortsplib/v5` v5.7.0, `github.com/bluenviron/mediacommon/v2` v2.10.0, `github.com/pion/rtp` v1.10.6 (all MIT). FFmpeg and ffprobe for tests only.

**Spec:** `docs/superpowers/specs/2026-11-29-wardreel-core-engine-design.md`. This is plan 1 of 5 for that spec; see "Later plans" at the end.

---

## Read this first

**Every code block in this plan was built and run.** The code was prototyped outside the repository against the real libraries, with `go build`, `go vet` and `go test ./...` passing on Windows 11 with Go 1.27.4 and FFmpeg 8.0.1, before this plan was written. Type the code as given. If something does not compile or a test fails, the likely cause is a typing slip or a different library version, not a design problem.

**Stop and report instead of adapting** in these cases:

- `STATE_MISMATCH`: the repository is not in the state a task describes (for example a file already exists).
- A library call in this plan does not exist or has a different signature. Do not substitute a similar call. Report `[plan] -> [reality]` and stop. The versions above are pinned for this reason.
- A test in this plan fails after you have typed the code exactly. The tests are the oracle: do not edit a test to make it pass.

**Prerequisites.** Check before Task 1:

```bash
go version      # go1.26 or newer
ffmpeg -version # any recent build with libx264 and libx265
ffprobe -version
```

On Windows, Go installs to `C:\Program Files\Go\bin`. A shell opened before the install does not have it on `PATH`; open a new one, or run `export PATH="/c/Program Files/Go/bin:$PATH"` in Git Bash.

**Commands** are written for Git Bash on Windows and work unchanged on Linux and macOS. Run them from the repository root, `E:\Biris`.

**"Expected: the build fails with `undefined: ...`"** lists the names the test needs that do not exist yet. The Go compiler stops after ten errors, so you may see only some of them. Any `undefined:` error for a name on the list is the expected failure; an error of another kind is not.

**Tests that need FFmpeg skip themselves** when `ffmpeg` or `ffprobe` is not on `PATH`. A skipped test is not a passed test: on a machine without FFmpeg you have not verified this plan.

**Commits.** One commit per task, on `main`, with the message given. Do not push: pushing to GitHub is the owner's decision (Task 11).

**Facts about the libraries that shaped this code** (each was measured, not assumed):

- `gortsplib` v5 needs Go 1.26. TCP transport is selected with `Client.Protocol = &p` where `p := gortsplib.ProtocolTCP`.
- `Client.PacketPTS` returns the presentation time as `int64` in the stream's clock rate (90 kHz for video).
- `h264.AnnexB.Unmarshal` in `mediacommon` rejects input with more than 50 NAL units, so it cannot parse a whole file. `rtsptest` has its own start-code splitter.
- `fmp4.Init.Marshal` and `fmp4.Part.Marshal` take an `io.WriteSeeker`; an `*os.File` satisfies it.
- The fMP4 codec types are in `github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs`.
- `fmp4.Init.Marshal` parses the SPS, so tests need real parameter sets. The hex strings in `writer_test.go` come from a real 320x180 libx264 stream.
- `mediacommon`'s decode-time extractor returns `SPS not received yet` until it has seen a sequence parameter set inside the stream. Some cameras announce parameter sets only in the session description. `ingest` therefore supplies them to the extractor on every keyframe; without that, such a camera records nothing. `TestReadsH264WithParametersOnlyInSDP` failed with 0 frames before this was added.
- `gortsplib`'s client waits up to 10 seconds (`ReadTimeout`) for a reply. `ingest` closes the client when its context ends, so stopping does not wait for that.
- FFmpeg's `testsrc` pattern is RGB. Without `-pix_fmt yuv420p`, libx265 encodes it as `gbrp` and libx264 as 4:4:4, which no camera sends and browsers' hardware decoders reject. Every FFmpeg command in this plan sets the pixel format.

## What this plan covers, and what it leaves

Covered from the spec:

| Spec section | Rule | Where |
|---|---|---|
| 5 rule 1 | One RTSP connection per stream; no consumer opens its own | `ingest`, `record` |
| 5 rule 3 | A slow consumer drops its own data, never blocks ingest | `ringbuf.Subscribe` |
| 6.1 | Arrival time from the server's monotonic clock; media time from RTP | `ingest`, `segment` |
| 6.1 | Drift over 1 second re-anchors at the next keyframe | `segment.MaxDrift` |
| 6.1 | Ring buffer keeps at least two keyframe groups, with a byte cap that also bounds a group that never ends | `ringbuf` |
| 6.1 | A file is placed on the timeline by when its video arrived | `segment.Writer.Wall` |
| 6.1 | TCP by default, UDP optional | `ingest.Config.UDP` |
| 6.2 | fMP4, one fragment per keyframe group, no re-encoding | `segment` |
| 6.2 | New file on the first keyframe after the segment length | `segment` |
| 6.2 | File path and name, `-fb` suffix, exclusive creation | `segment` |
| 6.2 | Codec or parameter change starts a new file | `segment` |
| 9 | Camera drops: file closed cleanly, reconnect with 1 to 60 second backoff | `record` |
| 9 | Segment write error: file closed and marked damaged, a new one attempted | `segment`, `record` |
| 9 | A camera that plays but sends nothing decodable is an error, not a silent wait | `ingest.ErrNoPicture` |
| 9 | Normal shutdown closes the file | `record` |
| 12 | Open item: which audio codecs fMP4 can store | Task 13 |
| 12 | Open item: whether browsers seek in the files as written | Task 12 |

Left to later plans (nothing here blocks them):

- **Audio recording.** This plan records video only. Task 13 records what was measured and how audio is added in plan 2.
- **Credentials in logs.** The spec requires camera passwords to be kept out of logs. In this plan the password is part of the `--url` the user types, and `record` logs the error a failed connection returns, which may quote that address. Plan 2 stores credentials apart from the address and is where log redaction is implemented and tested. Until then, treat this command's log output as containing the address you gave it.
- **Streams that switch between several picture parameter sets inside a keyframe group.** The container type in `mediacommon` holds one sequence and one picture parameter set per file, and `ingest` takes parameter sets only from keyframes. A camera that alternates between several within a group is not supported; this is uncommon and is recorded here as a known limitation, not scheduled.
- **Database, index, lock, storage marker, crash recovery, `reindex`, `reset-admin`:** plan 2.
- **Motion detection, fallback recording, retention:** plan 3. `segment.Writer.Fallback` and `ringbuf.Buffer.Since` exist now because plan 3 needs them and they are cheap; they are tested here.
- **Live view, login, HTTP API, web UI:** plan 4.
- **Remaining fault tests and the full rule-to-test table:** plan 5.

## File structure

| File | Responsibility |
|---|---|
| `go.mod`, `go.sum` | Module `github.com/ckir/wardreel` and pinned dependencies |
| `LICENSE` | MIT licence |
| `README.md` | What the project is and how to run this stage |
| `.gitattributes` | Line endings and binary file types |
| `.claude/recommended-tools.json` | Tools a developer machine needs (already committed with this plan) |
| `internal/media/unit.go` | `Codec`, `Params`, `Unit`: types every pipeline stage shares |
| `internal/ringbuf/ringbuf.go` | Per-stream in-memory buffer grouped by keyframe, with subscribers |
| `internal/testclip/testclip.go` | Test helper: make a synthetic clip with FFmpeg, probe a file with ffprobe |
| `internal/rtsptest/server.go` | Test helper: in-process RTSP server looping a clip |
| `internal/ingest/ingest.go` | RTSP client: packets to access units with timestamps and parameter sets |
| `internal/segment/writer.go` | fMP4 segment files: naming, rotation, fragments |
| `internal/record/record.go` | One camera's supervisor: reconnect loop plus writer goroutine |
| `cmd/wardreel/main.go` | Command line: `wardreel record` |
| `internal/tools/testcam/main.go` | Manual tool: run a clip as an RTSP camera |
| `internal/tools/seekcheck/main.go` | Manual tool: page that tests seeking in a recorded file |
| `.github/workflows/ci.yml` | Tests on Windows, Linux and macOS |
| `docs/decisions/0001-segment-seeking.md` | Result of the browser seeking experiment |
| `docs/decisions/0002-audio-codecs.md` | What audio fMP4 can store, and the plan for it |

Each `*_test.go` file sits beside the file it tests.

---

### Task 1: Repository bootstrap

**Files:**
- Create: `go.mod`, `LICENSE`, `README.md`, `.gitattributes`

- [ ] **Step 1: Confirm the starting state**

Run: `git status --short && git ls-files`

Expected: nothing from `git status` (a clean tree), and exactly these tracked files:

```
.claude/recommended-tools.json
.gitignore
docs/superpowers/plans/2026-11-29-wardreel-p1-media-proof.md
docs/superpowers/specs/2026-11-29-wardreel-core-engine-design.md
```

This holds on a fresh clone and in a new worktree as well as in the original folder. Untracked files in the repository root that are plainly not project files, such as a conversation export ending in `.txt`: leave them alone and never `git add` them. If `go.mod` or `internal/` already exists, stop and report `STATE_MISMATCH`.

- [ ] **Step 2: Create the module**

Run: `go mod init github.com/ckir/wardreel`

Then edit `go.mod` so the `go` line reads `go 1.26.0`. The file must be exactly:

```
module github.com/ckir/wardreel

go 1.26.0
```

- [ ] **Step 3: Create `LICENSE`**

```
MIT License

Copyright (c) 2026 wardreel contributors

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```

- [ ] **Step 4: Create `.gitattributes`**

```
* text=auto eol=lf
*.mp4 binary
*.bin binary
*.h264 binary
*.hevc binary
```

- [ ] **Step 5: Create `README.md`**

````markdown
# wardreel

An open network video recorder for Windows, Linux and macOS. MIT licensed.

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

MIT. See `LICENSE`. Dependencies are listed in `go.mod`; only permissive
licences are accepted.
````

- [ ] **Step 6: Verify and commit**

Run: `go vet ./... ; git add go.mod LICENSE README.md .gitattributes && git status --short`

Expected: `go vet` prints a warning that there are no packages (that is correct at this point), and `git status` lists the four files as added. `source/` must not appear.

```bash
git commit -m "Bootstrap Go module, licence and readme"
```

---

### Task 2: Shared media types

**Files:**
- Create: `internal/media/unit.go`
- Test: `internal/media/unit_test.go`

- [ ] **Step 1: Write the failing test**

Create `internal/media/unit_test.go`:

```go
package media

import "testing"

func TestParamsComplete(t *testing.T) {
	cases := []struct {
		name string
		p    Params
		want bool
	}{
		{"h264 with both", Params{Codec: H264, SPS: []byte{1}, PPS: []byte{2}}, true},
		{"h264 without pps", Params{Codec: H264, SPS: []byte{1}}, false},
		{"h265 with all three", Params{Codec: H265, VPS: []byte{1}, SPS: []byte{2}, PPS: []byte{3}}, true},
		{"h265 without vps", Params{Codec: H265, SPS: []byte{2}, PPS: []byte{3}}, false},
		{"no codec", Params{SPS: []byte{1}, PPS: []byte{2}}, false},
	}
	for _, c := range cases {
		if got := c.p.Complete(); got != c.want {
			t.Errorf("%s: Complete() = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestParamsEqual(t *testing.T) {
	a := Params{Codec: H264, SPS: []byte{1, 2}, PPS: []byte{3}}
	b := Params{Codec: H264, SPS: []byte{1, 2}, PPS: []byte{3}}
	if !a.Equal(b) {
		t.Fatal("identical parameters reported as different")
	}
	b.PPS = []byte{4}
	if a.Equal(b) {
		t.Fatal("different PPS reported as equal")
	}
	b = a
	b.Codec = H265
	if a.Equal(b) {
		t.Fatal("different codecs reported as equal")
	}
}

func TestUnitSize(t *testing.T) {
	u := Unit{NALUs: [][]byte{make([]byte, 3), make([]byte, 5)}}
	if u.Size() != 8 {
		t.Fatalf("Size() = %d, want 8", u.Size())
	}
}

func TestCodecString(t *testing.T) {
	if H264.String() != "h264" || H265.String() != "h265" || Codec(0).String() != "unknown" {
		t.Fatal("unexpected codec names")
	}
}
```

- [ ] **Step 2: Run the test to verify it fails**

Run: `go test ./internal/media/`

Expected: the build fails with `undefined: Params` (and `Unit`, `H264`, `H265`, `Codec`).

- [ ] **Step 3: Write the implementation**

Create `internal/media/unit.go`:

```go
// Package media holds the types shared by every stage of the video pipeline.
package media

import (
	"bytes"
	"time"
)

// Codec identifies a video codec.
type Codec int

// Supported codecs.
const (
	H264 Codec = iota + 1
	H265
)

func (c Codec) String() string {
	switch c {
	case H264:
		return "h264"
	case H265:
		return "h265"
	}
	return "unknown"
}

// ClockRate is the timescale of PTS and DTS: 90 kHz, the RTP video clock.
const ClockRate = 90000

// Params are the parameter sets a decoder or muxer needs before the first frame.
type Params struct {
	Codec Codec
	VPS   []byte // H265 only
	SPS   []byte
	PPS   []byte
}

// Complete reports whether every parameter set the codec needs is present.
func (p Params) Complete() bool {
	switch p.Codec {
	case H264:
		return len(p.SPS) > 0 && len(p.PPS) > 0
	case H265:
		return len(p.VPS) > 0 && len(p.SPS) > 0 && len(p.PPS) > 0
	}
	return false
}

// Equal reports whether two parameter sets are byte-identical.
func (p Params) Equal(o Params) bool {
	return p.Codec == o.Codec && bytes.Equal(p.VPS, o.VPS) &&
		bytes.Equal(p.SPS, o.SPS) && bytes.Equal(p.PPS, o.PPS)
}

// Unit is one access unit (one coded picture) as received from a camera.
type Unit struct {
	Arrival  time.Duration // server monotonic clock at arrival
	PTS      int64         // presentation time, ClockRate units, from RTP
	DTS      int64         // decode time, ClockRate units
	NALUs    [][]byte
	Keyframe bool
}

// Size is the payload size in bytes.
func (u Unit) Size() int {
	n := 0
	for _, nalu := range u.NALUs {
		n += len(nalu)
	}
	return n
}
```

- [ ] **Step 4: Run the test to verify it passes**

Run: `go test ./internal/media/`

Expected: `ok  	github.com/ckir/wardreel/internal/media`

- [ ] **Step 5: Commit**

```bash
git add internal/media && git commit -m "Add shared media types"
```

---

### Task 3: Ring buffer

The ring buffer holds the most recent video of one stream, grouped by keyframe. A group is delivered to subscribers when it closes, which is when the next keyframe arrives. So a recording trails live video by one keyframe interval; that is by design (spec section 6.2: one fragment per keyframe group).

**Files:**
- Create: `internal/ringbuf/ringbuf.go`
- Test: `internal/ringbuf/ringbuf_test.go`

- [ ] **Step 1: Write the failing tests**

Create `internal/ringbuf/ringbuf_test.go`:

```go
package ringbuf

import (
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
)

// unit builds a unit arriving at ms milliseconds with a payload of size bytes.
func unit(ms int, key bool, size int) media.Unit {
	return media.Unit{Arrival: time.Duration(ms) * time.Millisecond, Keyframe: key, NALUs: [][]byte{make([]byte, size)}}
}

// pushGroups pushes n groups of 1 second each (a keyframe and one more unit), starting at second from.
func pushGroups(b *Buffer, from, n, size int) {
	for i := from; i < from+n; i++ {
		b.Push(unit(i*1000, true, size))
		b.Push(unit(i*1000+500, false, size))
	}
}

func TestDiscardsUnitsBeforeFirstKeyframe(t *testing.T) {
	b := New(10*time.Second, 1<<20)
	b.Push(unit(0, false, 10))
	b.Push(unit(100, false, 10))
	if s := b.Stats(); s.Bytes != 0 {
		t.Fatalf("bytes = %d, want 0", s.Bytes)
	}
}

func TestClosedGroupIsDeliveredWithParams(t *testing.T) {
	b := New(10*time.Second, 1<<20)
	p := media.Params{Codec: media.H264, SPS: []byte{1}, PPS: []byte{2}}
	b.SetParams(p)
	ch, cancel := b.Subscribe(4)
	defer cancel()
	pushGroups(b, 0, 1, 10)
	select {
	case <-ch:
		t.Fatal("group delivered before it closed")
	default:
	}
	b.Push(unit(1000, true, 10))
	g := <-ch
	if len(g.Units) != 2 || !g.Units[0].Keyframe || g.Bytes != 20 {
		t.Fatalf("group = %d units, %d bytes", len(g.Units), g.Bytes)
	}
	if !g.Params.Equal(p) {
		t.Fatal("group does not carry the parameters set before it started")
	}
}

func TestKeepsTwoGroupsEvenWhenLongerThanSpan(t *testing.T) {
	b := New(1*time.Second, 1<<20)
	// Two groups of 5 seconds each, far longer than the 1 second span.
	b.Push(unit(0, true, 10))
	b.Push(unit(5000, true, 10))
	b.Push(unit(10000, true, 10))
	if s := b.Stats(); s.Groups != 2 {
		t.Fatalf("groups = %d, want 2", s.Groups)
	}
}

func TestEvictsBySpan(t *testing.T) {
	b := New(3*time.Second, 1<<20)
	pushGroups(b, 0, 10, 10)
	s := b.Stats()
	if s.Span < 3*time.Second || s.Span >= 5*time.Second {
		t.Fatalf("span = %s, want at least 3 s and under 5 s", s.Span)
	}
	if s.CapHit {
		t.Fatal("byte cap reported although only the span limit applied")
	}
}

func TestByteCapDropsGroupsAndReportsIt(t *testing.T) {
	b := New(time.Hour, 100)
	pushGroups(b, 0, 10, 20) // 40 bytes per group
	s := b.Stats()
	if s.Bytes > 100+40 {
		t.Fatalf("bytes = %d, want at most the cap plus the open group", s.Bytes)
	}
	if !s.CapHit {
		t.Fatal("CapHit not set")
	}
}

// A camera that stops sending keyframes must not grow the buffer without limit.
func TestOpenGroupBeyondByteCapIsAbandoned(t *testing.T) {
	b := New(time.Hour, 100)
	ch, cancel := b.Subscribe(4)
	defer cancel()
	b.Push(unit(0, true, 30))
	for i := 1; i <= 10; i++ {
		b.Push(unit(i*100, false, 30))
	}
	s := b.Stats()
	if s.Bytes > 100 {
		t.Fatalf("bytes = %d, want at most the 100 byte cap", s.Bytes)
	}
	if s.Aborted != 1 || !s.CapHit {
		t.Fatalf("aborted = %d, capHit = %v, want 1 and true", s.Aborted, s.CapHit)
	}
	// Buffering resumes at the next keyframe, and the abandoned group is never delivered.
	b.Push(unit(2000, true, 10))
	b.Push(unit(3000, true, 10))
	g := <-ch
	if g.Start() != 2*time.Second {
		t.Fatalf("first delivered group starts at %v, want 2s", g.Start())
	}
}

func TestClosedGroupKnowsWhenItsLastPictureEnds(t *testing.T) {
	b := New(time.Hour, 1<<20)
	ch, cancel := b.Subscribe(4)
	defer cancel()
	b.Push(media.Unit{DTS: 0, Keyframe: true, NALUs: [][]byte{{1}}})
	b.Push(media.Unit{DTS: 3000, NALUs: [][]byte{{1}}})
	b.Push(media.Unit{DTS: 9000, Keyframe: true, NALUs: [][]byte{{1}}})
	if g := <-ch; !g.HasNext || g.NextDTS != 9000 {
		t.Fatalf("NextDTS = %d, HasNext = %v, want 9000 and true", g.NextDTS, g.HasNext)
	}
	b.Flush()
	if g := <-ch; g.HasNext {
		t.Fatal("a group ended by Flush claims to know the next keyframe")
	}
}

func TestSlowSubscriberLosesGroupsWithoutBlocking(t *testing.T) {
	b := New(time.Hour, 1<<20)
	_, cancel := b.Subscribe(1)
	defer cancel()
	done := make(chan struct{})
	go func() { pushGroups(b, 0, 5, 10); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Push blocked on a subscriber that is not reading")
	}
	if s := b.Stats(); s.Dropped != 3 {
		t.Fatalf("dropped = %d, want 3 (4 closed groups, 1 buffered)", s.Dropped)
	}
}

func TestSinceStartsAtGroupContainingTime(t *testing.T) {
	b := New(time.Hour, 1<<20)
	pushGroups(b, 0, 5, 10) // closed groups start at 0, 1, 2, 3 s; the group at 4 s is open
	got := b.Since(2500 * time.Millisecond)
	if len(got) != 2 || got[0].Start() != 2*time.Second {
		t.Fatalf("got %d groups starting at %v, want 2 starting at 2s", len(got), got[0].Start())
	}
	if all := b.Since(-time.Second); len(all) != 4 {
		t.Fatalf("Since(before everything) = %d groups, want all 4", len(all))
	}
}

func TestFlushClosesOpenGroup(t *testing.T) {
	b := New(time.Hour, 1<<20)
	ch, cancel := b.Subscribe(4)
	defer cancel()
	pushGroups(b, 0, 1, 10)
	b.Flush()
	select {
	case g := <-ch:
		if len(g.Units) != 2 {
			t.Fatalf("units = %d, want 2", len(g.Units))
		}
	default:
		t.Fatal("Flush did not deliver the open group")
	}
}

func TestCancelClosesChannel(t *testing.T) {
	b := New(time.Hour, 1<<20)
	ch, cancel := b.Subscribe(1)
	cancel()
	cancel() // a second call is harmless
	if _, ok := <-ch; ok {
		t.Fatal("channel still open after cancel")
	}
}
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./internal/ringbuf/`

Expected: the build fails with `undefined: Buffer` and `undefined: New`.

- [ ] **Step 3: Write the implementation**

Create `internal/ringbuf/ringbuf.go`:

```go
// Package ringbuf keeps the most recent video of one stream in memory,
// grouped by keyframe, and hands closed groups to subscribers.
package ringbuf

import (
	"sync"
	"time"

	"github.com/ckir/wardreel/internal/media"
)

// GOP is one keyframe group: a keyframe and every unit up to the next keyframe.
type GOP struct {
	Params media.Params
	Units  []media.Unit
	Bytes  int

	// NextDTS is the decode time of the keyframe that ended this group, which
	// is when its last picture stops being shown. HasNext is false when the
	// group was ended by Flush and no such keyframe exists.
	NextDTS int64
	HasNext bool
}

// Start is the arrival time of the group's keyframe.
func (g GOP) Start() time.Duration { return g.Units[0].Arrival }

// Stats describes the buffer's current contents.
type Stats struct {
	Groups  int           // closed groups held
	Bytes   int           // bytes held, open group included
	Span    time.Duration // arrival time covered, open group included
	CapHit  bool          // the byte cap forced a drop below the wanted span
	Dropped uint64        // groups not delivered to a slow subscriber
	Aborted uint64        // open groups discarded because one group alone exceeded the byte cap
}

// Buffer is safe for one writer and any number of readers.
type Buffer struct {
	mu       sync.Mutex
	maxSpan  time.Duration
	maxBytes int
	params   media.Params
	closed   []GOP
	open     *GOP
	bytes    int
	capHit   bool
	dropped  uint64
	aborted  uint64
	subs     map[int]chan GOP
	nextSub  int
}

// New returns a buffer that keeps at least maxSpan of video and at most maxBytes.
func New(maxSpan time.Duration, maxBytes int) *Buffer {
	return &Buffer{maxSpan: maxSpan, maxBytes: maxBytes, subs: map[int]chan GOP{}}
}

// SetParams records the parameter sets stamped onto every group that starts afterwards.
func (b *Buffer) SetParams(p media.Params) {
	b.mu.Lock()
	b.params = p
	b.mu.Unlock()
}

// Push adds one unit. Units before the first keyframe are discarded.
func (b *Buffer) Push(u media.Unit) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if u.Keyframe {
		b.closeOpen(&u)
		b.open = &GOP{Params: b.params}
	}
	if b.open == nil {
		return
	}
	b.open.Units = append(b.open.Units, u)
	b.open.Bytes += u.Size()
	b.bytes += u.Size()
	// A camera that stops sending keyframes would grow the open group without
	// limit. Past the byte cap the group is abandoned, and buffering resumes
	// at the next keyframe.
	if b.open.Bytes > b.maxBytes {
		b.bytes -= b.open.Bytes
		b.open = nil
		b.aborted++
		b.capHit = true
		return
	}
	b.evict()
}

// Flush closes the open group, for use when the stream ends.
func (b *Buffer) Flush() {
	b.mu.Lock()
	b.closeOpen(nil)
	b.mu.Unlock()
}

// closeOpen ends the open group. next is the keyframe that ends it, or nil.
func (b *Buffer) closeOpen(next *media.Unit) {
	if b.open == nil {
		return
	}
	g := *b.open
	b.open = nil
	if next != nil {
		g.NextDTS, g.HasNext = next.DTS, true
	}
	b.closed = append(b.closed, g)
	for _, ch := range b.subs {
		select {
		case ch <- g:
		default:
			b.dropped++
		}
	}
}

func (b *Buffer) span() time.Duration {
	var first, last time.Duration
	switch {
	case len(b.closed) > 0:
		first = b.closed[0].Start()
	case b.open != nil:
		first = b.open.Start()
	default:
		return 0
	}
	if b.open != nil {
		last = b.open.Units[len(b.open.Units)-1].Arrival
	} else {
		g := b.closed[len(b.closed)-1]
		last = g.Units[len(g.Units)-1].Arrival
	}
	return last - first
}

// evict drops the oldest closed groups. It always keeps two complete groups
// unless the byte cap is exceeded, in which case it keeps at least one.
func (b *Buffer) evict() {
	for len(b.closed) > 2 && b.span()-b.closed[0].duration(b.next(0)) >= b.maxSpan {
		b.drop()
	}
	for len(b.closed) > 1 && b.bytes > b.maxBytes {
		b.drop()
		b.capHit = true
	}
}

// next returns the arrival time at which the group after index i starts.
func (b *Buffer) next(i int) time.Duration {
	if i+1 < len(b.closed) {
		return b.closed[i+1].Start()
	}
	if b.open != nil {
		return b.open.Start()
	}
	g := b.closed[i]
	return g.Units[len(g.Units)-1].Arrival
}

func (g GOP) duration(nextStart time.Duration) time.Duration { return nextStart - g.Start() }

func (b *Buffer) drop() {
	b.bytes -= b.closed[0].Bytes
	b.closed[0] = GOP{} // release the video held by the slot the slice leaves behind
	b.closed = b.closed[1:]
}

// Subscribe returns a channel that receives each group as it closes. A
// subscriber that falls more than depth groups behind loses groups; the loss
// is counted in Stats.Dropped. Call cancel to stop.
func (b *Buffer) Subscribe(depth int) (<-chan GOP, func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := b.nextSub
	b.nextSub++
	ch := make(chan GOP, depth)
	b.subs[id] = ch
	return ch, func() {
		b.mu.Lock()
		if _, ok := b.subs[id]; ok {
			delete(b.subs, id)
			close(ch)
		}
		b.mu.Unlock()
	}
}

// Since returns the closed groups needed to replay from time t: the group
// whose keyframe is at or before t, and every later one.
func (b *Buffer) Since(t time.Duration) []GOP {
	b.mu.Lock()
	defer b.mu.Unlock()
	from := 0
	for i, g := range b.closed {
		if g.Start() <= t {
			from = i
		}
	}
	out := make([]GOP, len(b.closed)-from)
	copy(out, b.closed[from:])
	return out
}

// Stats returns a snapshot of the buffer's contents.
func (b *Buffer) Stats() Stats {
	b.mu.Lock()
	defer b.mu.Unlock()
	return Stats{Groups: len(b.closed), Bytes: b.bytes, Span: b.span(), CapHit: b.capHit, Dropped: b.dropped, Aborted: b.aborted}
}
```

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/ringbuf/ -count=1`

Expected: `ok  	github.com/ckir/wardreel/internal/ringbuf`

- [ ] **Step 5: Commit**

```bash
git add internal/ringbuf && git commit -m "Add keyframe-grouped ring buffer"
```

---

### Task 4: Synthetic test clips

Tests need video. Nothing is checked into the repository: each test generates a 4-second test pattern with FFmpeg. The clip is 4:2:0 like a camera's, has a keyframe every second, no B-frames, and an access unit delimiter before every picture, which is what lets the test RTSP server split it into pictures without parsing slice headers.

**Files:**
- Create: `internal/testclip/testclip.go`
- Test: `internal/testclip/testclip_test.go`

- [ ] **Step 1: Write the failing test**

Create `internal/testclip/testclip_test.go`:

```go
package testclip

import (
	"bytes"
	"os"
	"testing"

	"github.com/ckir/wardreel/internal/media"
)

func TestMakeWritesAnnexB(t *testing.T) {
	for _, codec := range []media.Codec{media.H264, media.H265} {
		path := Make(t, codec)
		if got := PixelFormat(t, path); got != "yuv420p" {
			t.Fatalf("%v: pixel format %q, want yuv420p as a camera sends", codec, got)
		}
		buf, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(buf) < 1000 {
			t.Fatalf("%v: clip is only %d bytes", codec, len(buf))
		}
		if !bytes.HasPrefix(buf, []byte{0, 0, 0, 1}) && !bytes.HasPrefix(buf, []byte{0, 0, 1}) {
			t.Fatalf("%v: clip does not begin with an Annex-B start code", codec)
		}
	}
}
```

- [ ] **Step 2: Run the test to verify it fails**

Run: `go test ./internal/testclip/`

Expected: the build fails with `undefined: Make` and `undefined: PixelFormat`.

- [ ] **Step 3: Write the implementation**

Create `internal/testclip/testclip.go`:

```go
// Package testclip makes short synthetic video clips for tests and inspects
// recorded files. It needs FFmpeg; tests that use it are skipped without it.
package testclip

import (
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ckir/wardreel/internal/media"
)

// Make writes a 4-second, 10 frames per second, 320x180 test pattern as an
// Annex-B file with a keyframe every second, no B-frames, and an access unit
// delimiter before every picture. It returns the file's path.
func Make(t *testing.T, codec media.Codec) string {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found; skipping")
	}
	out := filepath.Join(t.TempDir(), "clip.bin")
	args := []string{"-v", "error", "-y", "-f", "lavfi", "-i", "testsrc=d=4:r=10:s=320x180"}
	if codec == media.H265 {
		args = append(args, "-c:v", "libx265",
			"-x265-params", "keyint=10:min-keyint=10:bframes=0:log-level=error",
			"-pix_fmt", "yuv420p", "-bsf:v", "hevc_metadata=aud=insert", "-f", "hevc", out)
	} else {
		args = append(args, "-c:v", "libx264", "-g", "10", "-keyint_min", "10", "-bf", "0",
			"-pix_fmt", "yuv420p", "-bsf:v", "h264_metadata=aud=insert", "-f", "h264", out)
	}
	if b, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v\n%s", err, b)
	}
	return out
}

// PixelFormat returns the pixel format of the first video stream in a file.
// Cameras send 4:2:0 video, and browsers' hardware decoders accept little
// else, so the test clips must be yuv420p. FFmpeg's test pattern is RGB and
// is encoded as 4:4:4 or RGB unless told otherwise.
func PixelFormat(t *testing.T, path string) string {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=pix_fmt", "-of", "default=nw=1:nk=1", path).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// Probe returns the codec name and the number of decodable video frames in a file.
func Probe(t *testing.T, path string) (codec string, frames int) {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-count_frames",
		"-show_entries", "stream=codec_name,nb_read_frames", "-of", "default=nw=1", path).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe: %v\n%s", err, out)
	}
	for _, line := range strings.Split(strings.ReplaceAll(string(out), "\r", ""), "\n") {
		k, v, _ := strings.Cut(line, "=")
		switch k {
		case "codec_name":
			codec = v
		case "nb_read_frames":
			frames, _ = strconv.Atoi(v)
		}
	}
	return codec, frames
}
```

- [ ] **Step 4: Run the test to verify it passes**

Run: `go test ./internal/testclip/ -count=1 -v`

Expected: `--- PASS: TestMakeWritesAnnexB`. If it says `SKIP`, FFmpeg is not on `PATH`: fix that before going on.

- [ ] **Step 5: Commit**

```bash
git add internal/testclip && git commit -m "Add synthetic test clip helper"
```

---

### Task 5: In-process RTSP test server

**Files:**
- Create: `internal/rtsptest/server.go`
- Test: `internal/rtsptest/split_test.go`
- Modify: `go.mod`, `go.sum` (dependencies)

- [ ] **Step 1: Add the dependencies at the pinned versions**

Run:

```bash
go get github.com/bluenviron/gortsplib/v5@v5.7.0 github.com/bluenviron/mediacommon/v2@v2.10.0 github.com/pion/rtp@v1.10.6
```

Expected: lines beginning `go: added`. `go.mod` now has a `require` block.

- [ ] **Step 2: Write the failing tests**

Create `internal/rtsptest/split_test.go`:

```go
package rtsptest

import (
	"bytes"
	"testing"

	"github.com/ckir/wardreel/internal/media"
)

func TestSplitAnnexB(t *testing.T) {
	buf := []byte{0, 0, 0, 1, 0x09, 0xf0, 0, 0, 1, 0x67, 0xaa, 0, 0, 0, 1, 0x65, 0xbb, 0xcc}
	got := splitAnnexB(buf)
	want := [][]byte{{0x09, 0xf0}, {0x67, 0xaa}, {0x65, 0xbb, 0xcc}}
	if len(got) != len(want) {
		t.Fatalf("got %d NAL units, want %d", len(got), len(want))
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Errorf("unit %d = %x, want %x", i, got[i], want[i])
		}
	}
}

func TestSplitAccessUnitsAtDelimiters(t *testing.T) {
	nalus := [][]byte{{0x09}, {0x67}, {0x68}, {0x65}, {0x09}, {0x41}, {0x09}, {0x41}}
	aus := splitAccessUnits(nalus, media.H264)
	if len(aus) != 3 || len(aus[0]) != 3 || len(aus[1]) != 1 {
		t.Fatalf("got %d access units (first has %d NAL units), want 3 (first with 3)", len(aus), len(aus[0]))
	}
	for _, au := range aus {
		for _, n := range au {
			if n[0]&0x1f == 9 {
				t.Fatal("delimiter was not removed")
			}
		}
	}
}

func TestH265DelimiterType(t *testing.T) {
	if !isDelimiter([]byte{35 << 1, 1}, media.H265) {
		t.Fatal("H265 NAL unit type 35 not recognised as a delimiter")
	}
	if isDelimiter([]byte{19 << 1, 1}, media.H265) {
		t.Fatal("H265 IDR recognised as a delimiter")
	}
}
```

- [ ] **Step 3: Run the tests to verify they fail**

Run: `go test ./internal/rtsptest/`

Expected: the build fails with `undefined: splitAnnexB`, `undefined: splitAccessUnits` and `undefined: isDelimiter`.

- [ ] **Step 4: Write the implementation**

Create `internal/rtsptest/server.go`:

```go
// Package rtsptest is an in-process RTSP server that plays an Annex-B clip
// in a loop. It exists only for tests.
package rtsptest

import (
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/pion/rtp"

	"github.com/ckir/wardreel/internal/media"
)

// Options describe the camera to imitate.
type Options struct {
	Addr  string      // listen address; "127.0.0.1:0" picks a free port
	Path  string      // Annex-B file; every picture must begin with an access unit delimiter
	Codec media.Codec // codec of the file
	FPS   int         // pictures sent per second

	// ParamsInSDPOnly announces the parameter sets in the session description
	// and removes them from the stream, as some cameras do.
	ParamsInSDPOnly bool

	// ParamsInOwnUnit sends each keyframe's parameter sets as an access unit
	// of their own, just before the keyframe and with its timestamp, as some
	// cameras do.
	ParamsInOwnUnit bool

	// SkipKeyframes never sends a keyframe, imitating a camera whose stream
	// cannot be decoded.
	SkipKeyframes bool
}

// frame is one access unit to send. together marks a unit sent in the same
// tick and with the same timestamp as the one after it.
type frame struct {
	au       [][]byte
	together bool
}

// Server serves one stream at URL().
type Server struct {
	srv    *gortsplib.Server
	stream *gortsplib.ServerStream
	mu     sync.RWMutex
	done   chan struct{}
	wg     sync.WaitGroup
}

type encoder interface {
	Encode(au [][]byte) ([]*rtp.Packet, error)
}

// Start serves the clip at path on a free local port.
func Start(path string, codec media.Codec, fps int) (*Server, error) {
	return StartWith(Options{Addr: "127.0.0.1:0", Path: path, Codec: codec, FPS: fps})
}

// StartOn is Start on a chosen listen address, so a test can stop a server
// and bring another up where the first one was.
func StartOn(addr, path string, codec media.Codec, fps int) (*Server, error) {
	return StartWith(Options{Addr: addr, Path: path, Codec: codec, FPS: fps})
}

// StartWith starts a server with every option available.
func StartWith(o Options) (*Server, error) {
	buf, err := os.ReadFile(o.Path)
	if err != nil {
		return nil, err
	}
	aus := splitAccessUnits(splitAnnexB(buf), o.Codec)
	if len(aus) == 0 {
		return nil, fmt.Errorf("rtsptest: no access units in %s", o.Path)
	}

	var forma format.Format
	switch o.Codec {
	case media.H264:
		f := &format.H264{PayloadTyp: 96, PacketizationMode: 1}
		if o.ParamsInSDPOnly {
			f.SPS, f.PPS = firstOfType(aus, o.Codec, 7), firstOfType(aus, o.Codec, 8)
		}
		forma = f
	case media.H265:
		f := &format.H265{PayloadTyp: 96}
		if o.ParamsInSDPOnly {
			f.VPS, f.SPS, f.PPS = firstOfType(aus, o.Codec, 32), firstOfType(aus, o.Codec, 33), firstOfType(aus, o.Codec, 34)
		}
		forma = f
	default:
		return nil, fmt.Errorf("rtsptest: unsupported codec %v", o.Codec)
	}
	if o.ParamsInSDPOnly {
		aus = withoutParams(aus, o.Codec)
	}
	if o.SkipKeyframes {
		aus = withoutKeyframes(aus, o.Codec)
		if len(aus) == 0 {
			return nil, fmt.Errorf("rtsptest: %s has only keyframes", o.Path)
		}
	}

	s := &Server{done: make(chan struct{})}
	s.mu.Lock()
	s.srv = &gortsplib.Server{Handler: s, RTSPAddress: o.Addr}
	if err = s.srv.Start(); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	desc := &description.Session{Medias: []*description.Media{{
		Type:    description.MediaTypeVideo,
		Formats: []format.Format{forma},
	}}}
	s.stream = &gortsplib.ServerStream{Server: s.srv, Desc: desc}
	if err = s.stream.Initialize(); err != nil {
		s.mu.Unlock()
		s.srv.Close()
		return nil, err
	}
	s.mu.Unlock()

	var enc encoder
	switch f := forma.(type) {
	case *format.H264:
		enc, err = f.CreateEncoder()
	case *format.H265:
		enc, err = f.CreateEncoder()
	}
	if err != nil {
		s.Close()
		return nil, err
	}

	frames := make([]frame, 0, len(aus))
	for _, au := range aus {
		if o.ParamsInOwnUnit {
			var params, rest [][]byte
			for _, n := range au {
				if isParam(n, o.Codec) {
					params = append(params, n)
				} else {
					rest = append(rest, n)
				}
			}
			if len(params) > 0 && len(rest) > 0 {
				frames = append(frames, frame{au: params, together: true}, frame{au: rest})
				continue
			}
		}
		frames = append(frames, frame{au: au})
	}

	s.wg.Add(1)
	go s.play(enc, desc.Medias[0], frames, o.FPS)
	return s, nil
}

func (s *Server) play(enc encoder, medi *description.Media, frames []frame, fps int) {
	defer s.wg.Done()
	tick := time.NewTicker(time.Second / time.Duration(fps))
	defer tick.Stop()
	step := uint32(media.ClockRate / fps)
	var ts uint32
	for i := 0; ; i++ {
		f := frames[i%len(frames)]
		if !(i > 0 && frames[(i-1)%len(frames)].together) {
			select {
			case <-s.done:
				return
			case <-tick.C:
			}
		}
		pkts, err := enc.Encode(f.au)
		if err == nil {
			for _, p := range pkts {
				p.Timestamp = ts
				_ = s.stream.WritePacketRTP(medi, p)
			}
		}
		if !f.together {
			ts += step
		}
	}
}

// Addr is the address the server listens on, as host:port.
func (s *Server) Addr() string {
	return s.srv.NetListener().Addr().String()
}

// URL is the address a client connects to.
func (s *Server) URL() string {
	return "rtsp://" + s.Addr() + "/stream"
}

// Close stops the server.
func (s *Server) Close() {
	close(s.done)
	s.wg.Wait()
	s.stream.Close()
	s.srv.Close()
}

// naluType returns the NAL unit type for the codec.
func naluType(n []byte, codec media.Codec) byte {
	if codec == media.H265 {
		return (n[0] >> 1) & 0x3f
	}
	return n[0] & 0x1f
}

// isParam reports whether a NAL unit is a parameter set.
func isParam(n []byte, codec media.Codec) bool {
	t := naluType(n, codec)
	if codec == media.H265 {
		return t >= 32 && t <= 34
	}
	return t == 7 || t == 8
}

// isKeyframeNALU reports whether a NAL unit is a slice of a keyframe.
func isKeyframeNALU(n []byte, codec media.Codec) bool {
	t := naluType(n, codec)
	if codec == media.H265 {
		return t >= 16 && t <= 21
	}
	return t == 5
}

func firstOfType(aus [][][]byte, codec media.Codec, typ byte) []byte {
	for _, au := range aus {
		for _, n := range au {
			if naluType(n, codec) == typ {
				return n
			}
		}
	}
	return nil
}

func withoutParams(aus [][][]byte, codec media.Codec) [][][]byte {
	out := make([][][]byte, 0, len(aus))
	for _, au := range aus {
		var kept [][]byte
		for _, n := range au {
			if !isParam(n, codec) {
				kept = append(kept, n)
			}
		}
		if len(kept) > 0 {
			out = append(out, kept)
		}
	}
	return out
}

func withoutKeyframes(aus [][][]byte, codec media.Codec) [][][]byte {
	var out [][][]byte
	for _, au := range aus {
		key := false
		for _, n := range au {
			if isKeyframeNALU(n, codec) {
				key = true
			}
		}
		if !key {
			out = append(out, au)
		}
	}
	return out
}

// splitAnnexB cuts an Annex-B byte stream into NAL units at each start code
// (00 00 01, optionally preceded by further zero bytes). The format is the
// same for H264 and H265. mediacommon's own parser is not used because it is
// built for a single access unit and rejects a whole file.
func splitAnnexB(buf []byte) [][]byte {
	var out [][]byte
	start := -1
	for i := 0; i+2 < len(buf); i++ {
		if buf[i] != 0 || buf[i+1] != 0 || buf[i+2] != 1 {
			continue
		}
		if start >= 0 {
			end := i
			for end > start && buf[end-1] == 0 {
				end--
			}
			out = append(out, buf[start:end])
		}
		start = i + 3
		i += 2
	}
	if start >= 0 && start < len(buf) {
		out = append(out, buf[start:])
	}
	return out
}

// splitAccessUnits groups NAL units into access units at each delimiter.
func splitAccessUnits(nalus [][]byte, codec media.Codec) [][][]byte {
	var out [][][]byte
	var cur [][]byte
	for _, n := range nalus {
		if len(n) == 0 {
			continue
		}
		if isDelimiter(n, codec) {
			if len(cur) > 0 {
				out = append(out, cur)
			}
			cur = nil
			continue // the delimiter itself is not sent
		}
		cur = append(cur, n)
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

func isDelimiter(n []byte, codec media.Codec) bool {
	if codec == media.H265 {
		return naluType(n, codec) == 35
	}
	return naluType(n, codec) == 9
}

// OnDescribe implements gortsplib.ServerHandlerOnDescribe.
func (s *Server) OnDescribe(_ *gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return &base.Response{StatusCode: base.StatusOK}, s.stream, nil
}

// OnSetup implements gortsplib.ServerHandlerOnSetup.
func (s *Server) OnSetup(_ *gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return &base.Response{StatusCode: base.StatusOK}, s.stream, nil
}

// OnPlay implements gortsplib.ServerHandlerOnPlay.
func (s *Server) OnPlay(_ *gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	return &base.Response{StatusCode: base.StatusOK}, nil
}
```

- [ ] **Step 5: Run the tests to verify they pass**

Run: `go mod tidy && go test ./internal/rtsptest/ -count=1`

Expected: `ok  	github.com/ckir/wardreel/internal/rtsptest`

The server itself is exercised by the ingest tests in Task 6.

- [ ] **Step 6: Check the dependency licences**

Run:

```bash
for m in github.com/bluenviron/gortsplib/v5 github.com/bluenviron/mediacommon/v2 github.com/pion/rtp; do head -1 "$(go list -m -f '{{.Dir}}' $m)/LICENSE"; done
```

Expected: `MIT License` three times. If any line differs, stop and report it: the project accepts only permissive licences.

- [ ] **Step 7: Commit**

```bash
git add go.mod go.sum internal/rtsptest && git commit -m "Add in-process RTSP test server"
```

---

### Task 6: Ingest

`RunOnce` makes one connection and returns when it ends. It does not retry; the supervisor in Task 8 does. Units before the first keyframe are dropped, and so are units that arrive before the parameter sets are complete, so everything downstream can assume a decodable stream. If nothing decodable arrives within `StartTimeout` of playback starting, it returns `ErrNoPicture`. When its context ends it returns promptly at any stage.

The in-process server from Task 5 has three options used here: `ParamsInSDPOnly` imitates a camera that never repeats its parameter sets in the stream, `ParamsInOwnUnit` one that sends them as a unit of their own apart from the keyframe, and `SkipKeyframes` one whose stream cannot be decoded.

Parameter sets are accepted from keyframes and from units that carry no picture, and from nowhere else.

**Files:**
- Create: `internal/ingest/ingest.go`
- Test: `internal/ingest/ingest_test.go`

- [ ] **Step 1: Write the failing tests**

Create `internal/ingest/ingest_test.go`:

```go
package ingest

import (
	"bytes"
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/rtsptest"
	"github.com/ckir/wardreel/internal/testclip"
)

// collector is a Sink that keeps everything it is given.
type collector struct {
	mu     sync.Mutex
	params []media.Params
	units  []media.Unit
}

func (c *collector) SetParams(p media.Params) {
	c.mu.Lock()
	c.params = append(c.params, p)
	c.mu.Unlock()
}

func (c *collector) Push(u media.Unit) {
	c.mu.Lock()
	c.units = append(c.units, u)
	c.mu.Unlock()
}

func collect(t *testing.T, codec media.Codec) *collector {
	t.Helper()
	clip := testclip.Make(t, codec)
	srv, err := rtsptest.Start(clip, codec, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	c := &collector{}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	err = RunOnce(ctx, Config{URL: srv.URL(), Clock: func() time.Duration { return time.Since(start) }}, c)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RunOnce = %v, want the context deadline", err)
	}
	return c
}

func checkStream(t *testing.T, codec media.Codec) {
	c := collect(t, codec)
	if len(c.params) == 0 || !c.params[0].Complete() || c.params[0].Codec != codec {
		t.Fatalf("parameters = %+v", c.params)
	}
	if len(c.units) < 15 {
		t.Fatalf("units = %d, want at least 15 in 3 s at 10 frames per second", len(c.units))
	}
	if !c.units[0].Keyframe {
		t.Fatal("the first unit is not a keyframe")
	}
	keyframes := 0
	for i, u := range c.units {
		if u.Keyframe {
			keyframes++
		}
		if len(u.NALUs) == 0 {
			t.Fatalf("unit %d has no NAL units", i)
		}
		if i == 0 {
			continue
		}
		prev := c.units[i-1]
		if u.DTS <= prev.DTS {
			t.Fatalf("unit %d: decode time %d does not follow %d", i, u.DTS, prev.DTS)
		}
		if u.Arrival < prev.Arrival {
			t.Fatalf("unit %d: arrival went backwards", i)
		}
		// The test camera sends 10 frames per second with no B-frames.
		if step := u.DTS - prev.DTS; step != media.ClockRate/10 {
			t.Fatalf("unit %d: decode time step %d, want %d", i, step, media.ClockRate/10)
		}
		if u.PTS != u.DTS {
			t.Fatalf("unit %d: presentation time %d differs from decode time %d without B-frames", i, u.PTS, u.DTS)
		}
	}
	if keyframes < 2 {
		t.Fatalf("keyframes = %d, want at least 2", keyframes)
	}
}

// Some cameras announce their parameter sets only in the session description
// and never repeat them in the stream. The stream must still be read.
func checkParamsInSDPOnly(t *testing.T, codec media.Codec) {
	clip := testclip.Make(t, codec)
	srv, err := rtsptest.StartWith(rtsptest.Options{Addr: "127.0.0.1:0", Path: clip, Codec: codec, FPS: 10, ParamsInSDPOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	c := &collector{}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	_ = RunOnce(ctx, Config{URL: srv.URL(), Clock: func() time.Duration { return time.Since(start) }}, c)
	if len(c.params) == 0 || !c.params[0].Complete() {
		t.Fatalf("parameters = %+v", c.params)
	}
	if len(c.units) < 10 {
		t.Fatalf("units = %d, want at least 10", len(c.units))
	}
}

// Some cameras send parameter sets as a unit of their own, apart from the
// keyframe they belong to, and do not announce them in the session
// description. They must still be picked up.
func checkParamsInOwnUnit(t *testing.T, codec media.Codec) {
	clip := testclip.Make(t, codec)
	srv, err := rtsptest.StartWith(rtsptest.Options{Addr: "127.0.0.1:0", Path: clip, Codec: codec, FPS: 10, ParamsInOwnUnit: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	c := &collector{}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	_ = RunOnce(ctx, Config{URL: srv.URL(), Clock: func() time.Duration { return time.Since(start) }}, c)
	if len(c.params) == 0 || !c.params[0].Complete() {
		t.Fatalf("parameters = %+v", c.params)
	}
	if len(c.units) < 10 {
		t.Fatalf("units = %d, want at least 10", len(c.units))
	}
	for i, u := range c.units {
		if !hasPicture(u.NALUs, codec) {
			t.Fatalf("unit %d holds no picture", i)
		}
	}
}

func TestReadsH264WithParametersInTheirOwnUnit(t *testing.T) { checkParamsInOwnUnit(t, media.H264) }
func TestReadsH265WithParametersInTheirOwnUnit(t *testing.T) { checkParamsInOwnUnit(t, media.H265) }

func TestReadsH264WithParametersOnlyInSDP(t *testing.T) { checkParamsInSDPOnly(t, media.H264) }
func TestReadsH265WithParametersOnlyInSDP(t *testing.T) { checkParamsInSDPOnly(t, media.H265) }

func TestReadsH264(t *testing.T) { checkStream(t, media.H264) }
func TestReadsH265(t *testing.T) { checkStream(t, media.H265) }

func TestUnreachableCameraFails(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := RunOnce(ctx, Config{URL: "rtsp://127.0.0.1:1/none", Clock: func() time.Duration { return 0 }}, &collector{})
	if err == nil {
		t.Fatal("no error for an address nothing listens on")
	}
}

// A camera that never sends a keyframe must be reported, not waited on forever.
func TestStreamWithoutKeyframesTimesOut(t *testing.T) {
	clip := testclip.Make(t, media.H264)
	srv, err := rtsptest.StartWith(rtsptest.Options{Addr: "127.0.0.1:0", Path: clip, Codec: media.H264, FPS: 10, SkipKeyframes: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	began := time.Now()
	err = RunOnce(context.Background(), Config{URL: srv.URL(), StartTimeout: time.Second,
		Clock: func() time.Duration { return time.Since(began) }}, &collector{})
	if !errors.Is(err, ErrNoPicture) {
		t.Fatalf("RunOnce = %v, want ErrNoPicture", err)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("took %s to give up with a 1 s limit", took)
	}
}

// Stopping must not wait for a camera that accepted the connection and then
// said nothing.
func TestStopsPromptlyWhenCameraNeverAnswers(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			defer conn.Close() // held open, never answered
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	began := time.Now()
	err = RunOnce(ctx, Config{URL: "rtsp://" + ln.Addr().String() + "/s", Clock: func() time.Duration { return 0 }}, &collector{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RunOnce = %v, want context.Canceled", err)
	}
	if took := time.Since(began); took > 3*time.Second {
		t.Fatalf("took %s to stop; the library's own timeout is 10 s", took)
	}
}

// countingContext counts the cancellation hooks registered on it and how many
// of them were released. context.AfterFunc calls a context's own AfterFunc
// method when it has one, but only if it cannot find a standard cancellable
// context underneath, which it checks by comparing Done channels. So this
// type has a Done channel of its own.
type countingContext struct {
	context.Context
	done       chan struct{}
	mu         sync.Mutex
	registered int
	released   int
}

// newCountingContext returns a live context and the function that ends it.
func newCountingContext() (*countingContext, context.CancelFunc) {
	inner, cancel := context.WithCancel(context.Background())
	c := &countingContext{Context: inner, done: make(chan struct{})}
	go func() {
		<-inner.Done()
		close(c.done)
	}()
	return c, cancel
}

func (c *countingContext) Done() <-chan struct{} { return c.done }

func (c *countingContext) AfterFunc(f func()) (stop func() bool) {
	c.mu.Lock()
	c.registered++
	c.mu.Unlock()
	inner := context.AfterFunc(c.Context, f)
	var once sync.Once
	return func() bool {
		once.Do(func() {
			c.mu.Lock()
			c.released++
			c.mu.Unlock()
		})
		return inner()
	}
}

// The supervisor calls RunOnce again and again on one long-lived context.
// Every hook RunOnce registers on that context must be released when it
// returns, or each failed connection would leave one behind for good.
func TestReleasesItsCancellationHooksOnEveryReturn(t *testing.T) {
	check := func(name string, ctx *countingContext) {
		t.Helper()
		ctx.mu.Lock()
		defer ctx.mu.Unlock()
		if ctx.registered == 0 {
			t.Fatalf("%s: no hook was registered, so the test proves nothing", name)
		}
		if ctx.released != ctx.registered {
			t.Fatalf("%s: %d hooks registered, %d released", name, ctx.registered, ctx.released)
		}
	}

	// A camera that accepts the connection and hangs up at once: RunOnce
	// returns early, after its first hook is in place.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			conn.Close()
		}
	}()
	hungUp, cancelHungUp := newCountingContext()
	defer cancelHungUp()
	if err = RunOnce(hungUp, Config{URL: "rtsp://" + ln.Addr().String() + "/s", Clock: func() time.Duration { return 0 }}, &collector{}); err == nil {
		t.Fatal("no error from a camera that hangs up")
	}
	check("camera that hangs up", hungUp)

	// A camera that plays but sends nothing decodable: RunOnce returns after playing.
	clip := testclip.Make(t, media.H264)
	srv, err := rtsptest.StartWith(rtsptest.Options{Addr: "127.0.0.1:0", Path: clip, Codec: media.H264, FPS: 10, SkipKeyframes: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	silent, cancelSilent := newCountingContext()
	defer cancelSilent()
	began := time.Now()
	err = RunOnce(silent, Config{URL: srv.URL(), StartTimeout: time.Second, Clock: func() time.Duration { return time.Since(began) }}, &collector{})
	if !errors.Is(err, ErrNoPicture) {
		t.Fatalf("RunOnce = %v, want ErrNoPicture", err)
	}
	check("stream without keyframes", silent)
}

func TestHasPicture(t *testing.T) {
	if hasPicture([][]byte{{0x67, 1}, {0x68, 2}}, media.H264) {
		t.Fatal("parameter sets alone reported as a picture")
	}
	if !hasPicture([][]byte{{0x67, 1}, {0x65, 2}}, media.H264) {
		t.Fatal("an IDR slice not reported as a picture")
	}
	if hasPicture([][]byte{{33 << 1, 0}}, media.H265) {
		t.Fatal("an H265 SPS alone reported as a picture")
	}
	if !hasPicture([][]byte{{19 << 1, 0}}, media.H265) {
		t.Fatal("an H265 IDR slice not reported as a picture")
	}
}

func TestWithParamsAddsThemOnlyWhenMissing(t *testing.T) {
	p := media.Params{Codec: media.H264, SPS: []byte{0x67, 1}, PPS: []byte{0x68, 2}}
	idr := []byte{0x65, 3}
	if got := withParams(p, [][]byte{idr}); len(got) != 3 || got[0][0] != 0x67 || got[2][0] != 0x65 {
		t.Fatalf("got %x", got)
	}
	if got := withParams(p, [][]byte{{0x67, 9}, idr}); len(got) != 2 {
		t.Fatalf("parameter sets added although the unit has its own: %x", got)
	}
}

func TestBadAddressFails(t *testing.T) {
	err := RunOnce(context.Background(), Config{URL: "not a url", Clock: func() time.Duration { return 0 }}, &collector{})
	if err == nil {
		t.Fatal("no error for a malformed address")
	}
}

func TestMergeParamsH264(t *testing.T) {
	p := media.Params{Codec: media.H264}
	sps, pps, idr := []byte{0x67, 1}, []byte{0x68, 2}, []byte{0x65, 3}
	p, changed := mergeParams(p, [][]byte{sps, pps, idr})
	if !changed || !bytes.Equal(p.SPS, sps) || !bytes.Equal(p.PPS, pps) {
		t.Fatalf("params = %+v, changed = %v", p, changed)
	}
	if _, changed = mergeParams(p, [][]byte{sps, pps, idr}); changed {
		t.Fatal("identical parameter sets reported as a change")
	}
	if _, changed = mergeParams(p, [][]byte{{0x67, 9}}); !changed {
		t.Fatal("a new SPS was not reported")
	}
}

func TestMergeParamsH265(t *testing.T) {
	p := media.Params{Codec: media.H265}
	vps, sps, pps := []byte{32 << 1, 0, 1}, []byte{33 << 1, 0, 2}, []byte{34 << 1, 0, 3}
	p, changed := mergeParams(p, [][]byte{vps, sps, pps})
	if !changed || !p.Complete() {
		t.Fatalf("params = %+v, changed = %v", p, changed)
	}
}

func TestMergeParamsCopiesTheBytes(t *testing.T) {
	sps := []byte{0x67, 1}
	p, _ := mergeParams(media.Params{Codec: media.H264}, [][]byte{sps})
	sps[1] = 99
	if p.SPS[1] != 1 {
		t.Fatal("the stored SPS shares memory with the packet buffer")
	}
}
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./internal/ingest/`

Expected: the build fails with `undefined: RunOnce`, `undefined: Config`, `undefined: ErrNoPicture`, `undefined: hasPicture`, `undefined: withParams` and `undefined: mergeParams`.

- [ ] **Step 3: Write the implementation**

Create `internal/ingest/ingest.go`:

```go
// Package ingest reads one RTSP stream and turns it into media.Units.
package ingest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
	"github.com/pion/rtp"

	"github.com/ckir/wardreel/internal/media"
)

// Sink receives what ingest produces. ringbuf.Buffer implements it.
type Sink interface {
	SetParams(media.Params)
	Push(media.Unit)
}

// Config describes one stream.
type Config struct {
	URL   string
	UDP   bool                 // use UDP; the default is TCP
	Clock func() time.Duration // server monotonic clock

	// StartTimeout is how long to wait after playback starts for the first
	// decodable picture before giving up. The default is 10 seconds.
	StartTimeout time.Duration

	// OnDrop is called, from the stream's goroutine, each time a picture is
	// discarded, with the reason. It may be nil.
	OnDrop func(reason string)
}

// ErrNoVideo is returned when the stream offers neither H264 nor H265.
var ErrNoVideo = errors.New("ingest: stream has no H264 or H265 video")

// ErrNoPicture is returned when a stream plays but delivers no decodable
// picture within StartTimeout: no keyframe, or parameter sets never complete.
var ErrNoPicture = errors.New("ingest: no decodable picture received")

type decoder interface {
	Decode(pkt *rtp.Packet) ([][]byte, error)
}

type dtsExtractor interface {
	Extract(au [][]byte, pts int64) (int64, error)
}

// RunOnce connects, plays until the stream fails or ctx ends, and returns why.
// When ctx ends it returns ctx.Err() promptly, whatever stage it had reached.
func RunOnce(ctx context.Context, cfg Config, sink Sink) error {
	if cfg.StartTimeout <= 0 {
		cfg.StartTimeout = 10 * time.Second
	}
	drop := func(reason string) {
		if cfg.OnDrop != nil {
			cfg.OnDrop(reason)
		}
	}
	// fail reports ctx's error in preference to the one it caused.
	fail := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("ingest: %w", err)
	}

	u, err := base.ParseURL(cfg.URL)
	if err != nil {
		return fail(err)
	}
	c := gortsplib.Client{Scheme: u.Scheme, Host: u.Host}
	if !cfg.UDP {
		p := gortsplib.ProtocolTCP
		c.Protocol = &p
	}
	if err = c.Start(); err != nil {
		return fail(err)
	}
	defer c.Close()
	// Closing the client is what interrupts a request that is waiting on the
	// camera; without this a cancelled context would wait out the timeout.
	stop := context.AfterFunc(ctx, c.Close)
	// Released on every return. The context outlives this call (the
	// supervisor reuses it for each reconnect), so a hook left behind would
	// stay registered, holding this client, for as long as the camera runs.
	defer stop()

	desc, _, err := c.Describe(u)
	if err != nil {
		return fail(err)
	}

	var (
		forma  format.Format
		dec    decoder
		dts    dtsExtractor
		params media.Params
		isKey  func([][]byte) bool
	)
	var f264 *format.H264
	var f265 *format.H265
	medi := desc.FindFormat(&f264)
	if medi != nil {
		forma = f264
		dec, err = f264.CreateDecoder()
		dts = h264.NewDTSExtractor()
		isKey = h264.IsRandomAccess
		sps, pps := f264.SafeParams()
		params = media.Params{Codec: media.H264, SPS: sps, PPS: pps}
	} else if medi = desc.FindFormat(&f265); medi != nil {
		forma = f265
		dec, err = f265.CreateDecoder()
		dts = h265.NewDTSExtractor()
		isKey = h265.IsRandomAccess
		vps, sps, pps := f265.SafeParams()
		params = media.Params{Codec: media.H265, VPS: vps, SPS: sps, PPS: pps}
	} else {
		return ErrNoVideo
	}
	if err != nil {
		return fail(err)
	}
	if params.Complete() {
		sink.SetParams(params)
	}

	if _, err = c.Setup(desc.BaseURL, medi, 0, 0); err != nil {
		return fail(err)
	}

	// The callback is registered with the client's internal state, so it must
	// not be registered while this function's own AfterFunc is closing the
	// client. Disarm it first; if it has already fired, the context is over.
	if !stop() {
		return ctx.Err()
	}
	var pushed, timedOut atomic.Bool
	started := false
	c.OnPacketRTP(medi, forma, func(pkt *rtp.Packet) {
		pts, ok := c.PacketPTS(medi, pkt)
		if !ok {
			return
		}
		au, derr := dec.Decode(pkt)
		if derr != nil {
			return // more packets needed, or a lost packet: the decoder resynchronises
		}
		picture := hasPicture(au, params.Codec)
		key := picture && isKey(au)
		// Parameter sets are taken from keyframes and from units that carry
		// no picture (some cameras send them on their own), never from a
		// picture inside a group. A stream that alternates between several
		// picture parameter sets inside a group is not supported: the
		// container holds one of each.
		if key || !picture {
			if updated, changed := mergeParams(params, au); changed {
				params = updated
				if params.Complete() {
					sink.SetParams(params)
				}
			}
		}
		if !picture {
			return // nothing to record in this unit
		}
		if !started {
			if !key || !params.Complete() {
				return
			}
			started = true
		}
		// The decode-time extractor must see the parameter sets in the
		// stream. Cameras that announce them only in the session description
		// never send them, so they are supplied here.
		forDTS := au
		if key {
			forDTS = withParams(params, au)
		}
		d, derr := dts.Extract(forDTS, pts)
		if derr != nil {
			drop("decode time: " + derr.Error())
			started = false // resume cleanly at the next keyframe
			return
		}
		pushed.Store(true)
		sink.Push(media.Unit{Arrival: cfg.Clock(), PTS: pts, DTS: d, NALUs: au, Keyframe: key})
	})

	// Armed again for the rest of the connection. Client.Close only cancels
	// the client's context and waits for it to finish, so it is safe to call
	// from here, from the watchdog below and from the deferred call above.
	stopPlaying := context.AfterFunc(ctx, c.Close)
	defer stopPlaying()

	if _, err = c.Play(nil); err != nil {
		return fail(err)
	}

	watchdog := time.AfterFunc(cfg.StartTimeout, func() {
		if !pushed.Load() {
			timedOut.Store(true)
			c.Close()
		}
	})
	defer watchdog.Stop()

	err = c.Wait()
	if ctx.Err() == nil && timedOut.Load() {
		return ErrNoPicture
	}
	return fail(err)
}

// naluType returns the NAL unit type for the codec.
func naluType(n []byte, codec media.Codec) byte {
	if codec == media.H265 {
		return (n[0] >> 1) & 0x3f
	}
	return n[0] & 0x1f
}

// hasPicture reports whether an access unit contains coded picture data.
func hasPicture(au [][]byte, codec media.Codec) bool {
	for _, n := range au {
		if len(n) == 0 {
			continue
		}
		t := naluType(n, codec)
		if codec == media.H265 {
			if t <= 31 {
				return true
			}
		} else if t >= 1 && t <= 5 {
			return true
		}
	}
	return false
}

// withParams returns au with the parameter sets in front, unless au already
// carries a sequence parameter set of its own.
func withParams(p media.Params, au [][]byte) [][]byte {
	spsType := byte(7)
	if p.Codec == media.H265 {
		spsType = 33
	}
	for _, n := range au {
		if len(n) > 0 && naluType(n, p.Codec) == spsType {
			return au
		}
	}
	out := make([][]byte, 0, len(au)+3)
	if p.Codec == media.H265 {
		out = append(out, p.VPS)
	}
	out = append(out, p.SPS, p.PPS)
	return append(out, au...)
}

// mergeParams returns p updated with any parameter sets found in au.
func mergeParams(p media.Params, au [][]byte) (media.Params, bool) {
	changed := false
	set := func(dst *[]byte, n []byte) {
		if !bytes.Equal(*dst, n) {
			*dst = append([]byte(nil), n...)
			changed = true
		}
	}
	for _, n := range au {
		if len(n) == 0 {
			continue
		}
		t := naluType(n, p.Codec)
		if p.Codec == media.H265 {
			switch t {
			case 32:
				set(&p.VPS, n)
			case 33:
				set(&p.SPS, n)
			case 34:
				set(&p.PPS, n)
			}
			continue
		}
		switch t {
		case 7:
			set(&p.SPS, n)
		case 8:
			set(&p.PPS, n)
		}
	}
	return p, changed
}
```

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/ingest/ -count=1 -v 2>&1 | grep -E "^(--- |ok|FAIL|PASS)"`

Expected: `--- PASS` for all sixteen tests, then `ok`:

```
TestReadsH264WithParametersInTheirOwnUnit
TestReadsH265WithParametersInTheirOwnUnit
TestReadsH264WithParametersOnlyInSDP
TestReadsH265WithParametersOnlyInSDP
TestReadsH264
TestReadsH265
TestUnreachableCameraFails
TestStreamWithoutKeyframesTimesOut
TestStopsPromptlyWhenCameraNeverAnswers
TestReleasesItsCancellationHooksOnEveryReturn
TestHasPicture
TestWithParamsAddsThemOnlyWhenMissing
TestBadAddressFails
TestMergeParamsH264
TestMergeParamsH265
TestMergeParamsCopiesTheBytes
```

The package takes about 40 seconds. No test may show `SKIP`.

- [ ] **Step 5: Commit**

```bash
git add internal/ingest && git commit -m "Add RTSP ingest for H.264 and H.265"
```

---

### Task 7: Segment writer

One file holds an initialisation block followed by one fragment per keyframe group. A new file starts when any of these is true for the next group: none is open; the file has reached `MaxLen`; the parameter sets changed; the group's decode time does not follow the last picture written (a new camera session); or the camera's clock has drifted more than `MaxDrift` from the server's since the file began.

A picture lasts until the next one decodes. For the last picture of a group, that is the next keyframe, whose decode time the ring buffer supplies (`GOP.NextDTS`). Only when the stream ends is it unknown, and then the previous picture's duration is repeated.

A file is named and dated by when its first picture arrived, through `Writer.Wall`, not by when it is written. Today the two differ by one keyframe group; in plan 3, pre-trigger footage is written seconds after it arrived.

If a write fails, the partial fragment is cut off so the file still ends on a whole one; if even that fails the file is reported with `Damaged` set. A file that never received a fragment is deleted and not reported.

**Files:**
- Create: `internal/segment/writer.go`
- Test: `internal/segment/writer_test.go`

- [ ] **Step 1: Write the failing tests**

Create `internal/segment/writer_test.go`:

```go
package segment

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"

	"github.com/ckir/wardreel/internal/media"
)

// Real parameter sets from a 320x180 libx264 stream. The muxer parses the SPS,
// so made-up bytes will not do.
func testParams(t *testing.T) media.Params {
	t.Helper()
	sps, err := hex.DecodeString("6764000bacb202833f3e022000000300200000030281e28549")
	if err != nil {
		t.Fatal(err)
	}
	pps, err := hex.DecodeString("68ebc3cb22c0")
	if err != nil {
		t.Fatal(err)
	}
	return media.Params{Codec: media.H264, SPS: sps, PPS: pps}
}

// gop builds a group of n units at 10 pictures per second starting at decode time dts.
// The payloads are not decodable video; the writer only packages them.
func gop(dts int64, n int) []media.Unit {
	const step = media.ClockRate / 10
	units := make([]media.Unit, n)
	for i := range units {
		nalu := []byte{0x41, 0x9a, 0x00}
		if i == 0 {
			nalu = []byte{0x65, 0x88, 0x80}
		}
		d := dts + int64(i)*step
		// Arrival tracks decode time exactly unless a test shifts it.
		units[i] = media.Unit{Arrival: ticks(d), PTS: d, DTS: d, NALUs: [][]byte{nalu}, Keyframe: i == 0}
	}
	return units
}

// shift moves every unit's arrival time by d, as a drifting camera clock would.
func shift(units []media.Unit, d time.Duration) []media.Unit {
	for i := range units {
		units[i].Arrival += d
	}
	return units
}

// epoch is the wall-clock time of arrival time zero in these tests.
var epoch = time.Date(2026, 11, 29, 14, 5, 10, 0, time.UTC)

func newWriter(t *testing.T, maxLen time.Duration) (*Writer, *[]Info) {
	t.Helper()
	var infos []Info
	w := &Writer{Dir: t.TempDir(), Camera: "cam1", MaxLen: maxLen,
		Wall:    func(arrival time.Duration) time.Time { return epoch.Add(arrival) },
		OnClose: func(i Info) { infos = append(infos, i) }}
	return w, &infos
}

// put writes a group whose following keyframe is not known.
func put(t *testing.T, w *Writer, p media.Params, units []media.Unit) {
	t.Helper()
	if err := w.WriteGOP(p, units, 0, false); err != nil {
		t.Fatal(err)
	}
}

func closeWriter(t *testing.T, w *Writer) {
	t.Helper()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestFileNameAndLayout(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	put(t, w, testParams(t), gop(0, 10))
	closeWriter(t, w)
	rel, err := filepath.Rel(w.Dir, (*infos)[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	want := regexp.MustCompile(`^cam1/2026/11/29/14/20261129T140510Z-[0-9a-f]{8}\.mp4$`)
	if got := filepath.ToSlash(rel); !want.MatchString(got) {
		t.Fatalf("path = %s", got)
	}
	if strings.ContainsAny(filepath.Base(rel), `:*?"<>|`) {
		t.Fatal("file name contains a character Windows forbids")
	}
}

// A file is dated by when its first picture arrived, not by when it is
// written: footage written late from a buffer must land where it happened.
func TestFileIsDatedByArrivalOfItsFirstPicture(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	put(t, w, testParams(t), gop(90*media.ClockRate, 10)) // arrived 90 s after the epoch
	closeWriter(t, w)
	i := (*infos)[0]
	if want := epoch.Add(90 * time.Second); !i.Start.Equal(want) {
		t.Fatalf("Start = %s, want %s", i.Start, want)
	}
	if !strings.Contains(filepath.Base(i.Path), "20261129T140640Z") {
		t.Fatalf("file name %s does not carry the arrival time", filepath.Base(i.Path))
	}
}

func TestInfoReportsDurationAndSize(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	p := testParams(t)
	for i := 0; i < 3; i++ {
		put(t, w, p, gop(int64(i)*media.ClockRate, 10))
	}
	closeWriter(t, w)
	if len(*infos) != 1 {
		t.Fatalf("files = %d, want 1", len(*infos))
	}
	i := (*infos)[0]
	if i.Duration != 3*time.Second {
		t.Errorf("duration = %s, want 3s", i.Duration)
	}
	if i.Damaged {
		t.Error("an untroubled file is reported damaged")
	}
	st, err := os.Stat(i.Path)
	if err != nil {
		t.Fatal(err)
	}
	if i.Bytes != st.Size() || i.Bytes == 0 {
		t.Errorf("bytes = %d, file size = %d", i.Bytes, st.Size())
	}
}

// The last picture of a group lasts until the next keyframe decodes. When
// that time is known it is used exactly, whatever the rate before it.
func TestLastPictureLastsUntilTheNextKeyframe(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	units := gop(0, 10) // pictures every 0.1 s, the last at 0.9 s
	// The next keyframe comes at 1.5 s: the last picture lasts 0.6 s, not 0.1 s.
	if err := w.WriteGOP(testParams(t), units, 135000, true); err != nil {
		t.Fatal(err)
	}
	closeWriter(t, w)
	if d := (*infos)[0].Duration; d != 1500*time.Millisecond {
		t.Fatalf("duration = %s, want 1.5s", d)
	}
}

func TestUnknownNextKeyframeAssumesSteadyRate(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	put(t, w, testParams(t), gop(0, 10))
	closeWriter(t, w)
	if d := (*infos)[0].Duration; d != time.Second {
		t.Fatalf("duration = %s, want 1s", d)
	}
}

func TestRotatesAfterMaxLenAtGroupBoundary(t *testing.T) {
	w, infos := newWriter(t, 2*time.Second)
	p := testParams(t)
	for i := 0; i < 5; i++ { // five groups of 1 second
		put(t, w, p, gop(int64(i)*media.ClockRate, 10))
	}
	closeWriter(t, w)
	if len(*infos) != 3 {
		t.Fatalf("files = %d, want 3 (2 s, 2 s, 1 s)", len(*infos))
	}
	if d := (*infos)[0].Duration; d != 2*time.Second {
		t.Errorf("first file duration = %s, want 2s", d)
	}
}

func TestRotatesWhenParametersChange(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	p := testParams(t)
	put(t, w, p, gop(0, 10))
	q := p
	q.PPS = append([]byte(nil), p.PPS...)
	q.PPS[len(q.PPS)-1] ^= 0x40
	put(t, w, q, gop(media.ClockRate, 10))
	closeWriter(t, w)
	if len(*infos) != 2 {
		t.Fatalf("files = %d, want 2", len(*infos))
	}
}

// A new camera session starts its clock again. Even a small step backwards
// must start a new file: within a file, decode times only increase.
func TestRotatesWhenDecodeTimeDoesNotAdvance(t *testing.T) {
	for name, next := range map[string]int64{
		"far back":       0,
		"slightly back":  50*media.ClockRate + 4500, // inside the group already written
		"same as before": 50*media.ClockRate + 81000,
	} {
		w, infos := newWriter(t, time.Minute)
		p := testParams(t)
		put(t, w, p, gop(50*media.ClockRate, 10)) // last picture at 50 s + 81000 ticks
		put(t, w, p, shift(gop(next, 10), ticks(50*media.ClockRate+90000-next)))
		closeWriter(t, w)
		if len(*infos) != 2 {
			t.Errorf("%s: files = %d, want 2", name, len(*infos))
		}
	}
}

func TestRotatesWhenCameraClockDrifts(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	p := testParams(t)
	put(t, w, p, gop(0, 10))
	put(t, w, p, shift(gop(media.ClockRate, 10), 900*time.Millisecond))    // within the limit
	put(t, w, p, shift(gop(2*media.ClockRate, 10), 1100*time.Millisecond)) // beyond it
	closeWriter(t, w)
	if len(*infos) != 2 {
		t.Fatalf("files = %d, want 2", len(*infos))
	}
	if d := (*infos)[0].Duration; d != 2*time.Second {
		t.Errorf("first file lasts %s, want 2s", d)
	}
}

func TestRejectsGroupNotStartingWithKeyframe(t *testing.T) {
	w, _ := newWriter(t, time.Minute)
	if err := w.WriteGOP(testParams(t), gop(0, 3)[1:], 0, false); err == nil {
		t.Fatal("no error for a group without a leading keyframe")
	}
}

func TestRejectsIncompleteParameters(t *testing.T) {
	w, _ := newWriter(t, time.Minute)
	p := testParams(t)
	p.PPS = nil
	if err := w.WriteGOP(p, gop(0, 3), 0, false); err == nil {
		t.Fatal("no error for missing PPS")
	}
}

func TestRejectsDecodeTimesThatDoNotIncrease(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	units := gop(0, 3)
	units[2].DTS = units[1].DTS
	if err := w.WriteGOP(testParams(t), units, 0, false); err == nil {
		t.Fatal("no error for a repeated decode time")
	}
	closeWriter(t, w)
	if len(*infos) != 0 {
		t.Fatal("a file was created for a group that was rejected")
	}
}

func TestFallbackFilesAreMarkedInTheName(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	w.Fallback = true
	put(t, w, testParams(t), gop(0, 10))
	closeWriter(t, w)
	i := (*infos)[0]
	if !i.Fallback || !strings.HasSuffix(i.Path, "-fb.mp4") {
		t.Fatalf("fallback = %v, path = %s", i.Fallback, i.Path)
	}
}

func TestFileStartsWithReadableInit(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	p := testParams(t)
	put(t, w, p, gop(0, 10))
	closeWriter(t, w)
	f, err := os.Open((*infos)[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var init fmp4.Init
	if err = init.Unmarshal(f); err != nil {
		t.Fatal(err)
	}
	if len(init.Tracks) != 1 || init.Tracks[0].TimeScale != media.ClockRate {
		t.Fatalf("tracks = %d", len(init.Tracks))
	}
	c, ok := init.Tracks[0].Codec.(*codecs.H264)
	if !ok || hex.EncodeToString(c.SPS) != hex.EncodeToString(p.SPS) {
		t.Fatalf("codec = %T", init.Tracks[0].Codec)
	}
}

// A failed write must not pass unnoticed: the file is reported, and reported
// as damaged.
func TestWriteErrorIsReportedAsDamage(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	p := testParams(t)
	put(t, w, p, gop(0, 10))
	w.f.Close() // every later operation on the file now fails, as on a lost drive
	if err := w.WriteGOP(p, gop(media.ClockRate, 10), 0, false); err == nil {
		t.Fatal("no error writing to a closed file")
	}
	if err := w.Close(); err == nil {
		t.Fatal("no error closing a file that failed")
	}
	if len(*infos) != 1 || !(*infos)[0].Damaged {
		t.Fatalf("infos = %+v, want one file marked damaged", *infos)
	}
	// The writer is usable again: the next group opens a new file.
	put(t, w, p, gop(2*media.ClockRate, 10))
	closeWriter(t, w)
	if len(*infos) != 2 || (*infos)[1].Damaged {
		t.Fatalf("infos = %+v, want a second, undamaged file", *infos)
	}
}

// A file that never received a fragment holds no video and must not be left
// behind or reported, or a full disc would fill the index with empty files.
func TestFileWithoutVideoIsRemoved(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	if err := w.open(testParams(t), gop(0, 1)[0]); err != nil {
		t.Fatal(err)
	}
	path := w.info.Path
	closeWriter(t, w)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("empty file still exists (stat error: %v)", err)
	}
	if len(*infos) != 0 {
		t.Fatal("OnClose called for a file without video")
	}
}

func TestCloseWithoutOpenFileIsHarmless(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	closeWriter(t, w)
	if len(*infos) != 0 {
		t.Fatal("OnClose called with no file open")
	}
}
```

- [ ] **Step 2: Run the tests to verify they fail**

The test imports `mediacommon`'s `fmp4` package, which needs one more module (`github.com/abema/go-mp4`), so tidy first.

Run: `go mod tidy && go test ./internal/segment/`

Expected: the build fails with `undefined: Writer`, `undefined: Info` and `undefined: ticks`. (Without the `go mod tidy`, it fails earlier with `missing go.sum entry for module providing package github.com/abema/go-mp4`.)

- [ ] **Step 3: Write the implementation**

Create `internal/segment/writer.go`:

```go
// Package segment writes keyframe groups to fragmented MP4 files.
package segment

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"

	"github.com/ckir/wardreel/internal/media"
)

// MaxDrift is how far the camera's clock may wander from the server's within
// one file before a new file is started.
const MaxDrift = time.Second

// Info describes a segment file.
type Info struct {
	Path     string
	Start    time.Time     // wall clock, UTC, when the file's first picture arrived
	Duration time.Duration // media time written
	Bytes    int64
	Fallback bool
	Damaged  bool // a write or close failed; the file may end in a broken fragment
}

// Writer writes one camera's video as a sequence of segment files.
// It is not safe for concurrent use.
type Writer struct {
	Dir    string        // storage folder
	Camera string        // camera identifier, used as a folder name
	MaxLen time.Duration // a new file starts at the first group after this much video

	// Wall converts a unit's arrival time to wall-clock time. A file is named
	// and dated by when its first picture arrived, not by when it was written,
	// so footage written late (from a buffer) lands at the right place on the
	// timeline.
	Wall func(arrival time.Duration) time.Time

	OnClose  func(Info) // called after each file is closed; may be nil
	Fallback bool       // mark files opened from now on as fallback footage

	f            *os.File
	info         Info
	params       media.Params
	startArrival time.Duration
	startDTS     int64
	lastDTS      int64 // decode time of the last picture written
	endDTS       int64 // decode time at which the last picture written ends
	seq          uint32
	damaged      bool
}

// WriteGOP appends one keyframe group as one fragment. nextDTS is the decode
// time of the keyframe that follows the group, which fixes how long its last
// picture lasts; pass hasNext false when that is not known.
//
// A new file is started when none is open, when MaxLen is reached, when the
// parameters change, when the camera's clock restarts, or when it has drifted
// more than MaxDrift from the server's.
//
// After an error the open file is intact up to the previous group and stays
// open; the caller decides whether to Close it.
func (w *Writer) WriteGOP(p media.Params, units []media.Unit, nextDTS int64, hasNext bool) error {
	if len(units) == 0 || !units[0].Keyframe {
		return fmt.Errorf("segment: a group must start with a keyframe")
	}
	if !p.Complete() {
		return fmt.Errorf("segment: incomplete parameter sets")
	}
	for i := 1; i < len(units); i++ {
		if units[i].DTS <= units[i-1].DTS {
			return fmt.Errorf("segment: decode times do not increase (%d after %d)", units[i].DTS, units[i-1].DTS)
		}
	}
	last := len(units) - 1
	if hasNext && nextDTS <= units[last].DTS {
		hasNext = false // a restarted clock: fall back to the estimate
	}

	if w.f != nil {
		// Decode times never go backwards within a session, so a group that
		// does not follow the last picture written is a new camera session.
		restarted := units[0].DTS <= w.lastDTS
		// Media time comes from the camera's clock, the timeline from the
		// server's. When they have drifted apart by more than MaxDrift since
		// the file began, a new file re-anchors them.
		drift := (units[0].Arrival - w.startArrival) - ticks(units[0].DTS-w.startDTS)
		drifted := drift > MaxDrift || drift < -MaxDrift
		if restarted || drifted || !p.Equal(w.params) || ticks(units[0].DTS-w.startDTS) >= w.MaxLen {
			if err := w.Close(); err != nil {
				return err
			}
		}
	}
	if w.f == nil {
		if err := w.open(p, units[0]); err != nil {
			return err
		}
	}

	samples := make([]*fmp4.Sample, len(units))
	for i, u := range units {
		var s *fmp4.Sample
		var err error
		if p.Codec == media.H265 {
			s, err = fmp4.NewSampleH265(int32(u.PTS-u.DTS), u.NALUs)
		} else {
			s, err = fmp4.NewSampleH264(int32(u.PTS-u.DTS), u.NALUs)
		}
		if err != nil {
			return fmt.Errorf("segment: %w", err)
		}
		samples[i] = s
	}
	// A picture lasts until the next one decodes.
	for i := range samples {
		switch {
		case i < last:
			samples[i].Duration = uint32(units[i+1].DTS - units[i].DTS)
		case hasNext:
			samples[i].Duration = uint32(nextDTS - units[i].DTS)
		case i > 0:
			samples[i].Duration = samples[i-1].Duration // unknown: assume a steady rate
		default:
			samples[i].Duration = media.ClockRate / 25 // a lone picture: assume 25 per second
		}
	}

	offset, err := w.f.Seek(0, io.SeekCurrent)
	if err != nil {
		w.damaged = true
		return fmt.Errorf("segment: %w", err)
	}
	part := fmp4.Part{SequenceNumber: w.seq, Tracks: []*fmp4.PartTrack{{
		ID:       1,
		BaseTime: uint64(units[0].DTS - w.startDTS),
		Samples:  samples,
	}}}
	if err = part.Marshal(w.f); err != nil {
		// Remove the partial fragment so the file still ends on a whole one.
		if terr := w.f.Truncate(offset); terr != nil {
			w.damaged = true
		} else if _, serr := w.f.Seek(offset, io.SeekStart); serr != nil {
			w.damaged = true
		}
		return fmt.Errorf("segment: %w", err)
	}
	w.seq++
	w.lastDTS = units[last].DTS
	w.endDTS = units[last].DTS + int64(samples[last].Duration)
	return nil
}

func (w *Writer) open(p media.Params, first media.Unit) error {
	start := w.Wall(first.Arrival).UTC()
	dir := filepath.Join(w.Dir, w.Camera, start.Format("2006"), start.Format("01"), start.Format("02"), start.Format("15"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("segment: %w", err)
	}
	var suffix [4]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return fmt.Errorf("segment: %w", err)
	}
	name := start.Format("20060102T150405Z") + "-" + hex.EncodeToString(suffix[:])
	if w.Fallback {
		name += "-fb"
	}
	path := filepath.Join(dir, name+".mp4")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("segment: %w", err)
	}

	var codec codecs.Codec
	if p.Codec == media.H265 {
		codec = &codecs.H265{VPS: p.VPS, SPS: p.SPS, PPS: p.PPS}
	} else {
		codec = &codecs.H264{SPS: p.SPS, PPS: p.PPS}
	}
	init := fmp4.Init{Tracks: []*fmp4.InitTrack{{ID: 1, TimeScale: media.ClockRate, Codec: codec}}}
	if err = init.Marshal(f); err != nil {
		f.Close()
		os.Remove(path)
		return fmt.Errorf("segment: %w", err)
	}
	w.f, w.params, w.seq, w.damaged = f, p, 0, false
	w.startArrival = first.Arrival
	w.startDTS, w.endDTS = first.DTS, first.DTS
	w.lastDTS = first.DTS - 1
	w.info = Info{Path: path, Start: start, Fallback: w.Fallback}
	return nil
}

// Close finishes the current file, if any. A file that holds no video is
// deleted and not reported. OnClose is called even when closing fails, with
// Damaged set, so a caller never loses track of a file that exists.
func (w *Writer) Close() error {
	if w.f == nil {
		return nil
	}
	f, empty := w.f, w.seq == 0
	w.f = nil
	size, serr := f.Seek(0, io.SeekEnd)
	cerr := f.Close()
	if empty {
		if rerr := os.Remove(w.info.Path); rerr != nil {
			return fmt.Errorf("segment: %w", rerr)
		}
		return nil
	}
	w.info.Bytes = size
	w.info.Duration = ticks(w.endDTS - w.startDTS)
	w.info.Damaged = w.damaged || serr != nil || cerr != nil
	if w.OnClose != nil {
		w.OnClose(w.info)
	}
	if serr != nil {
		return fmt.Errorf("segment: %w", serr)
	}
	if cerr != nil {
		return fmt.Errorf("segment: %w", cerr)
	}
	return nil
}

func ticks(n int64) time.Duration {
	return time.Duration(n) * time.Second / media.ClockRate
}
```

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/segment/ -count=1`

Expected: `ok  	github.com/ckir/wardreel/internal/segment`

- [ ] **Step 5: Check the new dependency's licence**

Run: `head -1 "$(go list -m -f '{{.Dir}}' github.com/abema/go-mp4)/LICENSE"`

Expected: `MIT License`. If it differs, stop and report it.

- [ ] **Step 6: Commit**

```bash
git add go.mod go.sum internal/segment && git commit -m "Add fragmented MP4 segment writer"
```

---

### Task 8: Camera supervisor

`Run` owns one camera. A reconnect loop calls `ingest.RunOnce` again and again, waiting 1 second after the first failure and doubling up to 60 seconds. The delay starts again from 1 second only after a connection has delivered video for 10 seconds; a connection that merely took a long time to fail does not reset it. That rule is the pure function `nextDelay`, so it can be tested without waiting. A second goroutine is the only one that touches the segment writer. After each connection ends, the loop flushes the ring buffer and asks the writer goroutine to finish the file, because the next connection's clock starts again.

**Files:**
- Create: `internal/record/record.go`
- Test: `internal/record/record_test.go`, `internal/record/pipeline_test.go`

- [ ] **Step 1: Write the failing tests**

Create `internal/record/record_test.go`:

```go
package record

import (
	"context"
	"io"
	"log/slog"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/ringbuf"
	"github.com/ckir/wardreel/internal/rtsptest"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/testclip"
)

func TestRejectsBadOptions(t *testing.T) {
	cases := map[string]Options{
		"no address":      {Dir: "x", Camera: "cam1"},
		"no folder":       {URL: "rtsp://h/s", Camera: "cam1"},
		"empty name":      {URL: "rtsp://h/s", Dir: "x"},
		"path in name":    {URL: "rtsp://h/s", Dir: "x", Camera: "../etc"},
		"space in name":   {URL: "rtsp://h/s", Dir: "x", Camera: "front door"},
		"too long a name": {URL: "rtsp://h/s", Dir: "x", Camera: string(make([]byte, 65))},
	}
	for name, o := range cases {
		if err := Run(context.Background(), o); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestNextDelay(t *testing.T) {
	const lo, hi = time.Second, 60 * time.Second
	// Repeated failures double the wait up to the limit.
	cur := lo
	var waits []time.Duration
	for i := 0; i < 8; i++ {
		var wait time.Duration
		wait, cur = nextDelay(cur, lo, hi, 0)
		waits = append(waits, wait)
	}
	want := []time.Duration{1, 2, 4, 8, 16, 32, 60, 60}
	for i, w := range want {
		if waits[i] != w*time.Second {
			t.Fatalf("waits = %v, want %v seconds", waits, want)
		}
	}
	// A connection that delivered video for long enough starts again from the minimum.
	if wait, next := nextDelay(32*time.Second, lo, hi, stableAfter); wait != lo || next != 2*lo {
		t.Fatalf("after a stable connection: wait %s, next %s; want %s and %s", wait, next, lo, 2*lo)
	}
	// One that took a long time to fail without delivering video does not.
	if wait, _ := nextDelay(32*time.Second, lo, hi, 0); wait != 32*time.Second {
		t.Fatalf("after a slow failure: wait %s, want 32s", wait)
	}
	if wait, _ := nextDelay(32*time.Second, lo, hi, stableAfter-time.Millisecond); wait != 32*time.Second {
		t.Fatalf("after a short-lived connection: wait %s, want 32s", wait)
	}
}

func TestSessionMeasuresHowLongVideoFlowed(t *testing.T) {
	s := &session{Buffer: ringbuf.New(time.Hour, 1<<20)}
	if got := s.streamed(); got != 0 {
		t.Fatalf("before any video: %s, want 0", got)
	}
	s.Push(media.Unit{Arrival: 5 * time.Second, Keyframe: true, NALUs: [][]byte{{1}}})
	if got := s.streamed(); got != 0 {
		t.Fatalf("after one picture: %s, want 0 (one picture is not a stream)", got)
	}
	s.Push(media.Unit{Arrival: 17 * time.Second, NALUs: [][]byte{{1}}})
	if got := s.streamed(); got != 12*time.Second {
		t.Fatalf("streamed = %s, want 12s", got)
	}
}

// collectSegments returns an OnSegment callback and a way to read what it has seen.
func collectSegments() (func(segment.Info), func() []segment.Info) {
	var mu sync.Mutex
	var infos []segment.Info
	add := func(i segment.Info) {
		mu.Lock()
		infos = append(infos, i)
		mu.Unlock()
	}
	get := func() []segment.Info {
		mu.Lock()
		defer mu.Unlock()
		return append([]segment.Info(nil), infos...)
	}
	return add, get
}

// waitFor polls until cond is true, failing the test after limit.
func waitFor(t *testing.T, limit time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", limit, what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestRecordsAcrossACameraRestart drops the camera mid-stream and brings it
// back on the same address. Recording must resume, and no file may span the gap.
func TestRecordsAcrossACameraRestart(t *testing.T) {
	clip := testclip.Make(t, media.H264)
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found; skipping")
	}

	srv, err := rtsptest.Start(clip, media.H264, 10)
	if err != nil {
		t.Fatal(err)
	}
	addr, url := srv.Addr(), srv.URL()

	add, get := collectSegments()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{
			URL: url, Dir: t.TempDir(), Camera: "cam1", SegmentLen: time.Minute,
			Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
			RetryMin: 200 * time.Millisecond, RetryMax: 400 * time.Millisecond,
			OnSegment: add,
		})
	}()

	// Let the first session record for a while, then drop the camera. The
	// file for the first session is closed when the drop is noticed.
	time.Sleep(3 * time.Second)
	srv.Close()
	waitFor(t, 20*time.Second, "the first session's file to close", func() bool { return len(get()) == 1 })

	// Bring the camera back on the same address. Another process may hold the
	// port for a moment, so keep trying.
	var srv2 *rtsptest.Server
	waitFor(t, 10*time.Second, "the camera's address to be free again", func() bool {
		srv2, err = rtsptest.StartOn(addr, clip, media.H264, 10)
		return err == nil
	})
	defer srv2.Close()

	// Stop once the second session has been recording for a few seconds. Its
	// file closes on shutdown.
	time.Sleep(4 * time.Second)
	cancel()
	if err = <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}

	infos := get()
	if len(infos) != 2 {
		t.Fatalf("files = %d, want 2 (one per camera session)", len(infos))
	}
	for n, i := range infos {
		codec, frames := testclip.Probe(t, i.Path)
		t.Logf("%s: %s, %d frames, %s", i.Path, codec, frames, i.Duration)
		if codec != "h264" || frames < 1 {
			t.Errorf("file %d: codec %q, %d frames", n, codec, frames)
		}
		if i.Damaged {
			t.Errorf("file %d is reported damaged", n)
		}
		// Each session lasted a few seconds. A file spanning the gap would be
		// longer than both together.
		if i.Duration > 6*time.Second {
			t.Errorf("file %d lasts %s: it spans the gap", n, i.Duration)
		}
	}
	if !infos[1].Start.After(infos[0].Start) {
		t.Errorf("the second file (%s) does not start after the first (%s)", infos[1].Start, infos[0].Start)
	}
}
```

Create `internal/record/pipeline_test.go`:

```go
package record

import (
	"context"
	"io"
	"log/slog"
	"os/exec"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/rtsptest"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/testclip"
)

// recordFor runs the whole pipeline against a test camera for d and returns the files written.
func recordFor(t *testing.T, codec media.Codec, d time.Duration) []segment.Info {
	t.Helper()
	clip := testclip.Make(t, codec)
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found; skipping")
	}
	srv, err := rtsptest.Start(clip, codec, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	add, get := collectSegments()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	began := time.Now()
	err = Run(ctx, Options{
		URL: srv.URL(), Dir: t.TempDir(), Camera: "cam1", SegmentLen: 3 * time.Second,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), OnSegment: add,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	infos := get()
	for _, i := range infos {
		// A file is dated by when its first picture arrived, which is during the run.
		if i.Start.Before(began.Add(-time.Second)) || i.Start.After(time.Now()) {
			t.Errorf("%s is dated %s, outside the run", i.Path, i.Start)
		}
	}
	return infos
}

func checkRecording(t *testing.T, codec media.Codec, wantCodec string) {
	// 10 seconds leaves room for a slow connection and still closes two full files.
	infos := recordFor(t, codec, 10*time.Second)
	if len(infos) < 3 {
		t.Fatalf("files = %d, want at least 3 in 10 s with a 3 s limit", len(infos))
	}
	for n, i := range infos {
		got, frames := testclip.Probe(t, i.Path)
		t.Logf("%s: %s, %d frames, %s, %d bytes", i.Path, got, frames, i.Duration, i.Bytes)
		if got != wantCodec {
			t.Errorf("file %d: codec = %q, want %q", n, got, wantCodec)
		}
		if i.Damaged {
			t.Errorf("file %d is reported damaged", n)
		}
		if n == len(infos)-1 {
			// The last file is cut off by the shutdown and may be short.
			if frames < 1 {
				t.Errorf("last file has no frames")
			}
			continue
		}
		// The clip has a keyframe every second and the camera's clock is the
		// test server's counter, so every full file is exactly 3 s and 30
		// frames however slowly this machine runs.
		if i.Duration != 3*time.Second {
			t.Errorf("file %d lasts %s, want 3s", n, i.Duration)
		}
		if frames != 30 {
			t.Errorf("file %d has %d frames, want 30", n, frames)
		}
	}
}

func TestRecordsH264(t *testing.T) { checkRecording(t, media.H264, "h264") }
func TestRecordsH265(t *testing.T) { checkRecording(t, media.H265, "hevc") }
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./internal/record/`

Expected: the build fails with `undefined: Run`, `undefined: Options`, `undefined: nextDelay`, `undefined: stableAfter` and `undefined: session`.

- [ ] **Step 3: Write the implementation**

Create `internal/record/record.go`:

```go
// Package record runs one camera: it keeps the stream connected and writes
// what arrives to segment files, continuously.
package record

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sync/atomic"
	"time"

	"github.com/ckir/wardreel/internal/ingest"
	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/ringbuf"
	"github.com/ckir/wardreel/internal/segment"
)

// Options configure Run.
type Options struct {
	URL         string
	UDP         bool
	Dir         string             // storage folder
	Camera      string             // letters, digits, '-' and '_' only
	SegmentLen  time.Duration      // default 60 s
	BufferSpan  time.Duration      // default 15 s
	BufferBytes int                // default 64 MiB
	Log         *slog.Logger       // default slog.Default()
	OnSegment   func(segment.Info) // called after each file is closed; may be nil
	RetryMin    time.Duration      // first reconnect delay, default 1 s
	RetryMax    time.Duration      // largest reconnect delay, default 60 s
}

var cameraName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// stableAfter is how long video must have been arriving for the reconnect
// delay to start again from RetryMin.
const stableAfter = 10 * time.Second

func (o *Options) defaults() error {
	if o.URL == "" {
		return fmt.Errorf("record: no stream address")
	}
	if o.Dir == "" {
		return fmt.Errorf("record: no storage folder")
	}
	if !cameraName.MatchString(o.Camera) {
		return fmt.Errorf("record: camera name %q must be 1 to 64 letters, digits, '-' or '_'", o.Camera)
	}
	if o.SegmentLen <= 0 {
		o.SegmentLen = 60 * time.Second
	}
	if o.BufferSpan <= 0 {
		o.BufferSpan = 15 * time.Second
	}
	if o.BufferBytes <= 0 {
		o.BufferBytes = 64 << 20
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.RetryMin <= 0 {
		o.RetryMin = time.Second
	}
	if o.RetryMax < o.RetryMin {
		o.RetryMax = 60 * time.Second
	}
	return nil
}

// nextDelay decides how long to wait before reconnecting. cur is the delay
// that would apply now; streamed is how long video arrived on the connection
// that just ended. It returns the wait to use and the delay for next time.
// A connection that delivered video for stableAfter starts again from lo;
// one that failed sooner, however long it took to fail, doubles up to hi.
func nextDelay(cur, lo, hi, streamed time.Duration) (wait, next time.Duration) {
	if streamed >= stableAfter {
		cur = lo
	}
	return cur, min(cur*2, hi)
}

// session is the sink for one connection. It notes the arrival times of the
// first and the latest unit, on the server's monotonic clock, so a change to
// the system clock cannot distort them.
type session struct {
	*ringbuf.Buffer
	first atomic.Int64 // arrival of the first unit in nanoseconds, plus one; 0 if none
	last  atomic.Int64 // arrival of the latest unit in nanoseconds, plus one
}

func (s *session) Push(u media.Unit) {
	at := int64(u.Arrival) + 1
	s.first.CompareAndSwap(0, at)
	s.last.Store(at)
	s.Buffer.Push(u)
}

// streamed reports for how long video arrived on this connection: the time
// from its first unit to its latest. A connection that delivered one picture
// and then went silent has streamed for no time at all.
func (s *session) streamed() time.Duration {
	first := s.first.Load()
	if first == 0 {
		return 0
	}
	return time.Duration(s.last.Load() - first)
}

// Run records until ctx ends. It returns nil on a clean stop.
func Run(ctx context.Context, o Options) error {
	if err := o.defaults(); err != nil {
		return err
	}
	log := o.Log.With("camera", o.Camera)

	start := time.Now()
	clock := func() time.Duration { return time.Since(start) }
	buf := ringbuf.New(o.BufferSpan, o.BufferBytes)
	gops, cancelSub := buf.Subscribe(16)
	w := &segment.Writer{Dir: o.Dir, Camera: o.Camera, MaxLen: o.SegmentLen, OnClose: o.OnSegment,
		// The wall-clock time of something that arrived at monotonic time a.
		Wall: func(a time.Duration) time.Time { return time.Now().Add(a - clock()) }}

	write := func(g ringbuf.GOP) {
		if err := w.WriteGOP(g.Params, g.Units, g.NextDTS, g.HasNext); err != nil {
			log.Error("segment write failed; closing the file", "err", err)
			if cerr := w.Close(); cerr != nil {
				log.Error("segment close failed", "err", cerr)
			}
		}
	}

	rotate := make(chan chan struct{})
	writerDone := make(chan error, 1)
	go func() {
		var lastClose error // result of the most recent end-of-session close
		for {
			select {
			case g, ok := <-gops:
				if !ok {
					writerDone <- errors.Join(lastClose, w.Close())
					return
				}
				write(g)
			case ack := <-rotate:
				// Write whatever is already queued, then end the file: the
				// camera session is over and its clock will start again.
			drain:
				for {
					select {
					case g, ok := <-gops:
						if !ok {
							break drain
						}
						write(g)
					default:
						break drain
					}
				}
				if lastClose = w.Close(); lastClose != nil {
					log.Error("segment close failed", "err", lastClose)
				}
				close(ack)
			}
		}
	}()

	delay := o.RetryMin
	for ctx.Err() == nil {
		s := &session{Buffer: buf}
		drops, lastDrop := 0, ""
		err := ingest.RunOnce(ctx, ingest.Config{
			URL: o.URL, UDP: o.UDP, Clock: clock,
			OnDrop: func(reason string) { drops++; lastDrop = reason },
		}, s)

		buf.Flush()
		ack := make(chan struct{})
		rotate <- ack
		<-ack

		if drops > 0 {
			log.Warn("pictures were discarded on this connection", "count", drops, "last_reason", lastDrop)
		}
		if ctx.Err() != nil {
			break
		}
		var wait time.Duration
		wait, delay = nextDelay(delay, o.RetryMin, o.RetryMax, s.streamed())
		log.Warn("stream ended; reconnecting", "err", err, "retry_in", wait)
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}

	cancelSub()
	err := <-writerDone
	if st := buf.Stats(); st.Dropped > 0 || st.Aborted > 0 {
		log.Warn("video was lost in the buffer", "groups_writer_missed", st.Dropped, "groups_over_byte_cap", st.Aborted)
	}
	if err != nil {
		return fmt.Errorf("record: %w", err)
	}
	return nil
}
```

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/record/ -count=1 -v 2>&1 | grep -E "^(--- |ok|FAIL|PASS)"`

Expected: `--- PASS` for `TestRecordsH264`, `TestRecordsH265`, `TestRejectsBadOptions`, `TestNextDelay`, `TestSessionMeasuresHowLongVideoFlowed` and `TestRecordsAcrossACameraRestart`, then `ok`. The package takes about 40 seconds. No test may show `SKIP`.

These tests wait on conditions, not fixed moments, wherever a slow machine could otherwise fail them. The checks on full files (exactly 3 seconds, exactly 30 frames) depend only on the test camera's own counter, not on this machine's speed, with one exception: a machine that stalls for more than a second mid-test makes arrival times fall behind the camera's clock, and the drift rule then correctly starts a new file early. If a full file is shorter than 3 seconds on a heavily loaded machine, re-run before suspecting the code. The last file of a run is cut off by the shutdown and is only required to hold at least one frame.

- [ ] **Step 5: Commit**

```bash
git add internal/record && git commit -m "Add camera supervisor with reconnect"
```

---

### Task 9: Command line

**Files:**
- Create: `cmd/wardreel/main.go`
- Test: `cmd/wardreel/main_test.go`

- [ ] **Step 1: Write the failing tests**

Create `cmd/wardreel/main_test.go`:

```go
package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestUsageErrors(t *testing.T) {
	cases := map[string][]string{
		"no arguments":    {},
		"unknown command": {"serve"},
		"no address":      {"record", "--out", "x"},
		"no folder":       {"record", "--url", "rtsp://h/s"},
		"stray argument":  {"record", "--url", "rtsp://h/s", "--out", "x", "extra"},
		"unknown flag":    {"record", "--nope"},
	}
	for name, args := range cases {
		var stderr bytes.Buffer
		if code := run(context.Background(), args, &stderr); code != 2 {
			t.Errorf("%s: exit code %d, want 2", name, code)
		}
		if !strings.Contains(stderr.String(), "usage: wardreel record") {
			t.Errorf("%s: usage not printed", name)
		}
	}
}

func TestBadCameraNameFails(t *testing.T) {
	var stderr bytes.Buffer
	code := run(context.Background(), []string{"record", "--url", "rtsp://h/s", "--out", t.TempDir(), "--camera", "../x"}, &stderr)
	if code != 1 {
		t.Fatalf("exit code %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "camera name") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./cmd/wardreel/`

Expected: the build fails with `undefined: run`.

- [ ] **Step 3: Write the implementation**

Create `cmd/wardreel/main.go`:

```go
// Command wardreel is an open network video recorder.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ckir/wardreel/internal/record"
	"github.com/ckir/wardreel/internal/segment"
)

const usage = `usage: wardreel record --url <rtsp address> --out <folder> [options]

Records one camera to fragmented MP4 files until interrupted.

options:
  --camera <name>     camera name, used as a folder name (default "camera")
  --segment <length>  length of each file (default 1m0s)
  --udp               use UDP instead of TCP for the stream
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stderr))
}

// run is main without the process-wide parts, so it can be tested.
func run(ctx context.Context, args []string, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "record" {
		fmt.Fprint(stderr, usage)
		return 2
	}
	fs := flag.NewFlagSet("record", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	url := fs.String("url", "", "")
	out := fs.String("out", "", "")
	camera := fs.String("camera", "camera", "")
	seg := fs.Duration("segment", time.Minute, "")
	udp := fs.Bool("udp", false, "")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if *url == "" || *out == "" || fs.NArg() != 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}

	log := slog.New(slog.NewTextHandler(stderr, nil))
	err := record.Run(ctx, record.Options{
		URL: *url, UDP: *udp, Dir: *out, Camera: *camera, SegmentLen: *seg, Log: log,
		OnSegment: func(i segment.Info) {
			if i.Damaged {
				log.Error("segment closed with errors; it may end in a broken fragment", "camera", *camera, "path", i.Path)
				return
			}
			log.Info("segment closed", "camera", *camera, "path", i.Path, "duration", i.Duration, "bytes", i.Bytes)
		},
	})
	if err != nil {
		fmt.Fprintln(stderr, "wardreel:", err)
		return 1
	}
	return 0
}
```

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./cmd/wardreel/ -count=1`

Expected: `ok  	github.com/ckir/wardreel/cmd/wardreel`

- [ ] **Step 5: Commit**

```bash
git add cmd/wardreel && git commit -m "Add wardreel record command"
```

---

### Task 10: Manual tools

Two small programs for trying things by hand. Neither is part of the product, and neither has tests of its own: `testcam` is a thin wrapper over `rtsptest`, and `seekcheck` is a web page whose result is read by a person in Task 12.

**Files:**
- Create: `internal/tools/testcam/main.go`, `internal/tools/seekcheck/main.go`

- [ ] **Step 1: Create `internal/tools/testcam/main.go`**

```go
// Command testcam plays an Annex-B clip as an RTSP camera, for trying
// wardreel by hand without real hardware. It is not part of the product.
//
//	go run ./internal/tools/testcam <clip> <h264|h265>
package main

import (
	"fmt"
	"os"
	"os/signal"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/rtsptest"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: testcam <clip> <h264|h265>")
		os.Exit(2)
	}
	codec := media.H264
	switch os.Args[2] {
	case "h264":
	case "h265":
		codec = media.H265
	default:
		fmt.Fprintln(os.Stderr, "usage: testcam <clip> <h264|h265>")
		os.Exit(2)
	}
	srv, err := rtsptest.StartOn("127.0.0.1:8554", os.Args[1], codec, 10)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer srv.Close()
	fmt.Println("camera running at", srv.URL(), "- press Ctrl+C to stop")
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt)
	<-stop
}
```

- [ ] **Step 2: Create `internal/tools/seekcheck/main.go`**

```go
// Command seekcheck serves one recorded segment and a page that reports
// whether the browser can seek inside it. It answers an open question of the
// design and is not part of the product. The file must be at least 20 seconds
// long; the experiment uses a 30-second one.
//
//	go run ./internal/tools/seekcheck <file.mp4>
package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
)

const page = `<!doctype html>
<meta charset="utf-8">
<title>seekcheck: running</title>
<video id="v" src="/segment.mp4" muted playsinline controls width="640"></video>
<pre id="out">running...</pre>
<script>
const v = document.getElementById('v'), out = document.getElementById('out');
const MIN_REACH = 20; // seconds; the file under test is 30 seconds long
const r = {userAgent: navigator.userAgent};
function done(pass, why) {
  r.pass = pass; r.why = why;
  out.textContent = JSON.stringify(r, null, 2);
  document.title = 'seekcheck: ' + (pass ? 'PASS' : 'FAIL');
}
const timer = setTimeout(() => done(false, 'timed out after 15 s'), 15000);
v.addEventListener('error', () => { clearTimeout(timer); done(false, 'media error ' + (v.error && v.error.code)); });
v.addEventListener('loadedmetadata', () => {
  r.duration = v.duration;
  r.seekableEnd = v.seekable.length ? v.seekable.end(v.seekable.length - 1) : 0;
  // How much of the file the browser believes it can reach. A browser that
  // sees only the first fragment reports about one second here, and a seek
  // to the middle of that would prove nothing.
  r.reach = Math.max(Number.isFinite(v.duration) ? v.duration : 0, r.seekableEnd);
  if (r.reach < MIN_REACH) {
    clearTimeout(timer);
    done(false, 'the browser can reach only ' + r.reach.toFixed(1) + ' s of a file that should be at least ' + MIN_REACH + ' s');
    return;
  }
  r.target = r.reach / 2;
  v.currentTime = r.target;
});
v.addEventListener('seeked', () => {
  clearTimeout(timer);
  r.currentTime = v.currentTime;
  const ok = Math.abs(v.currentTime - r.target) < 1.5;
  done(ok, ok ? 'seeked to the middle of the file' : 'seek landed in the wrong place');
});
</script>
`

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: seekcheck <file.mp4>")
		os.Exit(2)
	}
	file, err := filepath.Abs(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if _, err = os.Stat(file); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, page)
	})
	mux.HandleFunc("/segment.mp4", func(w http.ResponseWriter, req *http.Request) {
		http.ServeFile(w, req, file) // ServeFile handles range requests
	})
	const addr = "127.0.0.1:8711"
	fmt.Println("open http://" + addr + "/ in each browser; the page title ends in PASS or FAIL")
	if err = http.ListenAndServe(addr, mux); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
```

- [ ] **Step 3: Build, then try the recorder by hand**

Run: `go build ./... && go vet ./...`

Expected: no output.

Then, in one shell, make a clip and start the test camera:

```bash
mkdir -p /tmp/wardreel-try
ffmpeg -v error -y -f lavfi -i testsrc=d=4:r=10:s=320x180 -c:v libx264 -g 10 -keyint_min 10 -bf 0 -pix_fmt yuv420p -bsf:v h264_metadata=aud=insert -f h264 /tmp/wardreel-try/clip.h264
go run ./internal/tools/testcam /tmp/wardreel-try/clip.h264 h264
```

Expected: `camera running at rtsp://127.0.0.1:8554/stream - press Ctrl+C to stop`

In a second shell:

```bash
go run ./cmd/wardreel record --url rtsp://127.0.0.1:8554/stream --out /tmp/wardreel-try/rec --camera demo --segment 3s
```

Expected: every 3 seconds, a log line `msg="segment closed" camera=demo path=...mp4 duration=3s bytes=...`. Press Ctrl+C after three of them; the command exits with one more `segment closed` line. Stop the camera with Ctrl+C in the first shell.

- [ ] **Step 4: Commit**

```bash
git add internal/tools && git commit -m "Add manual test camera and seek check tools"
```

---

### Task 11: Continuous integration

This workflow cannot be verified on a developer machine: it is verified the first time it runs on GitHub. That requires a push, and **pushing is the owner's decision**. Write and commit the file, then ask the owner whether to push `main` to `origin`. If the owner declines, leave this task's last step unchecked and say so in the final report.

**Files:**
- Create: `.github/workflows/ci.yml`

- [ ] **Step 1: Create `.github/workflows/ci.yml`**

```yaml
name: ci

on:
  push:
  pull_request:

jobs:
  test:
    strategy:
      fail-fast: false
      matrix:
        os: [ubuntu-latest, windows-latest, macos-latest]
    runs-on: ${{ matrix.os }}
    steps:
      - uses: actions/checkout@v4

      - uses: actions/setup-go@v5
        with:
          go-version-file: go.mod

      - name: Install FFmpeg (Linux)
        if: runner.os == 'Linux'
        run: sudo apt-get update && sudo apt-get install -y ffmpeg

      - name: Install FFmpeg (macOS)
        if: runner.os == 'macOS'
        run: brew install ffmpeg

      - name: Install FFmpeg (Windows)
        if: runner.os == 'Windows'
        run: choco install ffmpeg -y --no-progress

      # The list is captured first and searched afterwards. Piping straight
      # into "grep -q" would let grep exit early and, under the shell's
      # pipefail setting, fail the step when ffmpeg is cut off mid-write.
      - name: FFmpeg has the encoders the tests need
        shell: bash
        run: |
          encoders="$(ffmpeg -hide_banner -encoders)"
          grep -q libx264 <<<"$encoders"
          grep -q libx265 <<<"$encoders"

      - name: Formatting
        shell: bash
        run: test -z "$(gofmt -l .)"

      - name: Vet
        run: go vet ./...

      # One run, kept in a file. The step fails if any test fails (pipefail
      # carries go's exit status through tee), and the next step reads the
      # same output, so the tests are not run twice.
      - name: Test
        shell: bash
        run: go test ./... -count=1 -v 2>&1 | tee test.log

      # "[[:space:]]" and not "\s": the grep on macOS does not accept "\s".
      - name: No test was skipped
        shell: bash
        run: |
          if grep -E -- '^[[:space:]]*--- SKIP' test.log; then
            echo "a test was skipped; FFmpeg is missing or incomplete" >&2
            exit 1
          fi

      - name: Race detector
        if: runner.os == 'Linux'
        run: go test ./... -count=1 -race
```

- [ ] **Step 2: Check formatting locally, as the workflow will**

Run: `test -z "$(gofmt -l .)" && echo formatted`

Expected: `formatted`

- [ ] **Step 3: Commit**

```bash
git add .github && git commit -m "Add CI on Linux, Windows and macOS"
```

- [ ] **Step 4: Ask the owner whether to push, and if yes, verify the run**

If the owner agrees: `git push -u origin main`, then `gh run watch` (or `gh run list --limit 1`).

Expected: the `ci` run finishes with all three jobs green. If a job fails, read its log with `gh run view --log-failed`, reproduce the failure locally where possible, fix it in a new commit, and push again. Do not loop on pushing to find the error: after two failed pushes, stop and report.

The race detector step is the first time this code runs under `-race` (the prototype machine had no C compiler). A data race reported there is a real defect: fix it, do not disable the step.

---

### Task 12: Experiment — do browsers seek in the recorded files?

Spec section 6.7 requires seeking inside a segment to work in current Chrome, Firefox and Safari, and section 12 lists it as unverified. This task finds out and records the answer. It writes no product code. If the answer is "no", the fix is a design decision for the owner, not something to improvise here.

Three programs run at once in this task, each in its own shell, each stopped with Ctrl+C: the test camera (port 8554), the recorder, and the page server (port 8711). Only one camera and one page server can run at a time. Every step says what to start and what to stop.

**Files:**
- Create: `docs/decisions/0001-segment-seeking.md`

- [ ] **Step 1: Make both clips**

```bash
mkdir -p /tmp/wardreel-try
ffmpeg -v error -y -f lavfi -i testsrc=d=4:r=10:s=320x180 -c:v libx264 -g 10 -keyint_min 10 -bf 0 -pix_fmt yuv420p -bsf:v h264_metadata=aud=insert -f h264 /tmp/wardreel-try/clip.h264
ffmpeg -v error -y -f lavfi -i testsrc=d=4:r=10:s=320x180 -c:v libx265 -x265-params keyint=10:min-keyint=10:bframes=0:log-level=error -pix_fmt yuv420p -bsf:v hevc_metadata=aud=insert -f hevc /tmp/wardreel-try/clip.hevc
ffprobe -v error -show_entries stream=pix_fmt -of default=nw=1:nk=1 /tmp/wardreel-try/clip.h264
ffprobe -v error -show_entries stream=pix_fmt -of default=nw=1:nk=1 /tmp/wardreel-try/clip.hevc
```

Expected: `yuv420p` twice, once from each `ffprobe` (it takes one file at a time). Anything else means the clip is not like a camera's video and the experiment would mislead.

- [ ] **Step 2: Record a 30-second H.264 file**

Shell A, start the camera:

```bash
go run ./internal/tools/testcam /tmp/wardreel-try/clip.h264 h264
```

Expected: `camera running at rtsp://127.0.0.1:8554/stream - press Ctrl+C to stop`

Shell B, record:

```bash
rm -rf /tmp/wardreel-try/rec-h264
go run ./cmd/wardreel record --url rtsp://127.0.0.1:8554/stream --out /tmp/wardreel-try/rec-h264 --camera demo --segment 30s
```

Wait for the first `segment closed` line with `duration=30s`, then press Ctrl+C in shell B. Copy the `path=` it printed. Then press Ctrl+C in shell A to stop the camera.

- [ ] **Step 3: Test the H.264 file in each browser**

Shell C:

```bash
go run ./internal/tools/seekcheck "<the path from Step 2>"
```

Expected: `open http://127.0.0.1:8711/ in each browser; the page title ends in PASS or FAIL`

Open `http://127.0.0.1:8711/` in Chrome, in Firefox, and in Safari if a Mac is available. In each, wait until the title reads `seekcheck: PASS` or `seekcheck: FAIL` (at most 15 seconds) and copy the JSON shown on the page. Then drag the video's seek bar by hand to three different places and note whether the picture follows.

The page fails a browser that can reach less than 20 seconds of the 30-second file, so a browser that sees only the first fragment cannot pass by seeking within it.

Press Ctrl+C in shell C when done.

- [ ] **Step 4: Repeat with H.265**

Shell A: `go run ./internal/tools/testcam /tmp/wardreel-try/clip.hevc h265`

Shell B, as in Step 2 but with `--out /tmp/wardreel-try/rec-h265`. Stop both when the first 30-second file has closed.

Shell C: `go run ./internal/tools/seekcheck "<the H.265 path>"`, test each browser as in Step 3, then stop it.

A browser that cannot play H.265 at all reports a media error. That is the limitation the spec already accepts in section 4; record it as "H.265 not supported by this browser", which is different from "plays but cannot seek".

- [ ] **Step 5: Write `docs/decisions/0001-segment-seeking.md`**

Use exactly this structure, replacing each bracketed instruction with what you measured. Do not record a result for a browser you did not run.

```markdown
# Decision 0001: browser seeking in segment files

Date: [the date you ran the experiment]
Status: [see the rule under "Decision"]

## Question

Spec section 6.7: can current Chrome, Firefox and Safari seek inside wardreel's
segment files as written (fragmented MP4, one fragment per keyframe group, no
index box), when served over HTTP with range requests?

## Method

A 30-second file recorded by `wardreel record` from the synthetic test camera
(320x180, 4:2:0, 10 pictures per second, keyframe every second), served by
`internal/tools/seekcheck`. The page requires the browser to reach at least 20
seconds of the file, seeks to the middle, and reports the result; the seek bar
was then dragged by hand.

wardreel commit: [output of git rev-parse --short HEAD]

## Results

| Browser and version | Codec | Page result | duration | seekableEnd | Manual seek |
|---|---|---|---|---|---|
| [one row per browser and codec tested, copied from the page's JSON] |

Browsers the spec names that were not tested, and why: [list, or "none"]

## Decision

[Exactly one of the following three paragraphs, with the matching status.]

Status "Accepted". Seeking works in Chrome, Firefox and Safari. Segments stay
as written; no change to the recorder is needed for spec section 6.7.

Status "Accepted for Chrome and Firefox; Safari open". Seeking works in Chrome
and Firefox. Safari was not tested because [reason]. Spec section 6.7 is not
yet met. The Safari test must be run on a Mac, with these same steps, before
plan 4 (which builds playback) is written; if it fails there, the paragraph
below applies. Plan 2 may proceed on the Chrome and Firefox result only with
the owner's agreement, because a Safari failure could still change the file
format.

Status "Open - owner decision needed". Seeking does not work in [browsers].
The recorder or the player must change. The options named in spec section 6.7
are finalising closed segments with the index data browsers need, or playing
them through Media Source Extensions. This is a design decision for the owner
and is not made here.
```

- [ ] **Step 6: Commit**

```bash
git add docs/decisions/0001-segment-seeking.md && git commit -m "Record browser seeking experiment"
```

- [ ] **Step 7: Unless the status is "Accepted", stop and ask**

Report the results table to the owner. With "Open", plan 2 must not be written until the format question is settled. With "Safari open", ask the owner whether plan 2 may proceed before Safari is tested.

---

### Task 13: Decision record — audio

The spec's second open item for this plan is which camera audio codecs can be stored in fMP4 unmodified. The answer was measured while this plan was prepared, by listing the codec types that `mediacommon` v2.10.0's `fmp4` package accepts. This task writes it down.

**Files:**
- Create: `docs/decisions/0002-audio-codecs.md`

- [ ] **Step 1: Confirm the measurement still holds**

Run: `go doc -short github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4 | grep "^type Codec"`

Expected:

```
type Codec = codecs.Codec
type CodecAC3 = codecs.AC3
type CodecAV1 = codecs.AV1
type CodecH264 = codecs.H264
type CodecH265 = codecs.H265
type CodecLPCM = codecs.LPCM
type CodecMJPEG = codecs.MJPEG
type CodecMPEG1Audio = codecs.MPEG1Audio
type CodecMPEG1Video = codecs.MPEG1Video
type CodecMPEG4Audio = codecs.MPEG4Audio
type CodecMPEG4Video = codecs.MPEG4Video
type CodecOpus = codecs.Opus
type CodecVP9 = codecs.VP9
```

If the list differs, write the list you got into the record below instead.

- [ ] **Step 2: Create `docs/decisions/0002-audio-codecs.md`**

```markdown
# Decision 0002: which camera audio is recorded

Date: 2026-11-29
Status: Accepted

## Question

Spec section 6.2 says audio is recorded when the camera's audio codec can be
stored in fMP4 unmodified, and otherwise dropped and reported. Section 12 asks
which codecs that is.

## Measurement

The audio codec types accepted by `mediacommon` v2.10.0's `fmp4` package are
MPEG-4 Audio (AAC), Opus, LPCM, AC-3 and MPEG-1 Audio. There is no type for
G.711 (PCMA or PCMU).

## Decision

- AAC and Opus are recorded unmodified. These are the two a camera is likely
  to send that fMP4 can hold.
- G.711 is not recorded. It is common on cameras, so many will record video
  only; the camera's status must say "audio not recorded: G.711" so this is
  not a silent loss. Converting G.711 to another form would be re-encoding,
  which the spec rules out for the recording path.
- LPCM, AC-3 and MPEG-1 Audio are storable but rare on cameras. They are not
  implemented until a camera that sends them is reported.

## Consequence for the plans

Plan 1 records video only. Audio recording is added in plan 2, as additions
that do not change what plan 1 built:

- `media`: an audio unit type and audio parameters beside the video ones.
- `ingest`: a second media set up on the same RTSP connection.
- `ringbuf`: each keyframe group also carries the audio that arrived during it.
- `segment`: a second track in the initialisation block and in each fragment.
```

- [ ] **Step 3: Commit**

```bash
git add docs/decisions/0002-audio-codecs.md && git commit -m "Record audio codec decision"
```

---

### Task 14: Final verification

- [ ] **Step 1: Run everything from a clean state**

```bash
go clean -testcache
test -z "$(gofmt -l .)" && echo formatted
go vet ./...
go test ./... -count=1
```

Expected: `formatted`, no output from `go vet`, and:

```
ok  	github.com/ckir/wardreel/cmd/wardreel
ok  	github.com/ckir/wardreel/internal/ingest
ok  	github.com/ckir/wardreel/internal/media
ok  	github.com/ckir/wardreel/internal/record
ok  	github.com/ckir/wardreel/internal/ringbuf
ok  	github.com/ckir/wardreel/internal/rtsptest
ok  	github.com/ckir/wardreel/internal/segment
ok  	github.com/ckir/wardreel/internal/testclip
?   	github.com/ckir/wardreel/internal/tools/seekcheck	[no test files]
?   	github.com/ckir/wardreel/internal/tools/testcam	[no test files]
```

- [ ] **Step 2: Confirm nothing was skipped**

Run: `go test ./... -count=1 -v 2>&1 | grep -c -- "--- SKIP"`

Expected: `0`

- [ ] **Step 3: Confirm the proprietary installer was never committed**

Run: `git ls-files | grep -i -E "source/|\.exe$" ; echo "exit=$?"`

Expected: `exit=1` and no file names.

- [ ] **Step 4: Check each rule has its test**

Every row below must name a test that exists and passes. Run `go test ./... -count=1 -v 2>&1 | grep -E -- '^[[:space:]]*--- PASS' | sed 's/ (.*//'` and tick each one off.

| Spec rule | Test that fails if the rule is not implemented |
|---|---|
| Units before the first keyframe are not buffered | `ringbuf.TestDiscardsUnitsBeforeFirstKeyframe` |
| A group is delivered when it closes, with its parameters | `ringbuf.TestClosedGroupIsDeliveredWithParams` |
| A closed group knows when its last picture ends | `ringbuf.TestClosedGroupKnowsWhenItsLastPictureEnds` |
| At least two keyframe groups are always kept | `ringbuf.TestKeepsTwoGroupsEvenWhenLongerThanSpan` |
| Older groups are dropped past the configured length | `ringbuf.TestEvictsBySpan` |
| The byte cap drops groups and is reported | `ringbuf.TestByteCapDropsGroupsAndReportsIt` |
| A group that never ends cannot exceed the byte cap | `ringbuf.TestOpenGroupBeyondByteCapIsAbandoned` |
| A slow consumer loses data and never blocks ingest | `ringbuf.TestSlowSubscriberLosesGroupsWithoutBlocking` |
| A reach-back starts at the keyframe at or before its time | `ringbuf.TestSinceStartsAtGroupContainingTime` |
| A stream's end closes the open group | `ringbuf.TestFlushClosesOpenGroup` |
| H.264 is read with correct timestamps, starting on a keyframe | `ingest.TestReadsH264` |
| H.265 is read with correct timestamps, starting on a keyframe | `ingest.TestReadsH265` |
| A camera that announces parameter sets only in the session description is recorded | `ingest.TestReadsH264WithParametersOnlyInSDP`, `ingest.TestReadsH265WithParametersOnlyInSDP` |
| A camera that sends parameter sets as a unit of their own is recorded | `ingest.TestReadsH264WithParametersInTheirOwnUnit`, `ingest.TestReadsH265WithParametersInTheirOwnUnit` |
| Parameter sets sent in the stream are picked up | `ingest.TestMergeParamsH264`, `ingest.TestMergeParamsH265` |
| Data sent without a picture is not treated as one | `ingest.TestHasPicture` |
| An unreachable camera is an error, not a hang | `ingest.TestUnreachableCameraFails` |
| A camera that sends nothing decodable is reported | `ingest.TestStreamWithoutKeyframesTimesOut` |
| Stopping does not wait for a silent camera | `ingest.TestStopsPromptlyWhenCameraNeverAnswers` |
| A failed connection leaves nothing registered on the long-lived context | `ingest.TestReleasesItsCancellationHooksOnEveryReturn` |
| File path and name; no characters Windows forbids | `segment.TestFileNameAndLayout` |
| A file is dated by when its video arrived | `segment.TestFileIsDatedByArrivalOfItsFirstPicture` |
| Picture durations are exact when the next keyframe is known | `segment.TestLastPictureLastsUntilTheNextKeyframe` |
| A new file starts at the segment length, on a group boundary | `segment.TestRotatesAfterMaxLenAtGroupBoundary` |
| A parameter change starts a new file | `segment.TestRotatesWhenParametersChange` |
| A new camera session starts a new file, however small the step back | `segment.TestRotatesWhenDecodeTimeDoesNotAdvance` |
| Clock drift over 1 second starts a new file | `segment.TestRotatesWhenCameraClockDrifts` |
| Decode times within a file only increase | `segment.TestRejectsDecodeTimesThatDoNotIncrease` |
| A failed write is reported as damage and recording continues in a new file | `segment.TestWriteErrorIsReportedAsDamage` |
| A file without video is not left behind | `segment.TestFileWithoutVideoIsRemoved` |
| Fallback footage carries `-fb` in its name | `segment.TestFallbackFilesAreMarkedInTheName` |
| Every file is self-contained | `segment.TestFileStartsWithReadableInit` |
| A recording never starts mid-group | `segment.TestRejectsGroupNotStartingWithKeyframe` |
| The whole chain records valid H.264 | `record.TestRecordsH264` |
| The whole chain records valid H.265 | `record.TestRecordsH265` |
| A camera drop closes the file and recording resumes | `record.TestRecordsAcrossACameraRestart` |
| Reconnect delay doubles to 60 seconds and resets only after video has flowed | `record.TestNextDelay`, `record.TestSessionMeasuresHowLongVideoFlowed` |
| A camera name cannot escape the storage folder | `record.TestRejectsBadOptions`, `main.TestBadCameraNameFails` |
| Test clips are 4:2:0, as a camera's video is | `testclip.TestMakeWritesAnnexB` |

Not covered by an automated test in this plan, and where each goes:

- **Exclusive file creation.** The name has a random suffix, so a collision cannot be arranged from outside the package without a test hook. The `O_EXCL` flag is in `segment.Writer.open`. Plan 2 adds the index, which makes a deterministic collision test natural.
- **The supervisor's reaction to a write error.** `segment.TestWriteErrorIsReportedAsDamage` covers the writer. That `record.Run` then closes the file and carries on is not exercised end to end, because provoking a write error portably from outside needs a fault-injecting file layer. Plan 5.
- **A partial fragment being cut off after a failed write.** The test above closes the file underneath the writer, so the cut-off also fails and the file is reported damaged. The path where the cut-off succeeds needs the same fault-injecting layer. Plan 5.
- **UDP transport.** `ingest.Config.UDP` is implemented and reachable from `--udp`; the in-process test server is TCP-only as configured. Plan 5.
- **Anything under the race detector, and anything on Linux or macOS.** First exercised by Task 11's workflow.

- [ ] **Step 5: Report**

Report to the owner: the output of Step 1; the decision status of Task 12; whether Task 11 Step 4 (push and CI) was done; and the five items above that have no automated test yet.

---

## Review record

Panel round 1 (2026-11-29), agy, against the first version of this plan: 21 findings. Each was checked against the running prototype before anything changed.

Confirmed by measurement and fixed:

- A camera that announces its parameter sets only in the session description recorded nothing: a new test showed 0 frames for both codecs. `ingest` now supplies them to the decode-time extractor.
- The H.265 test clip was encoded as `gbrp` (and H.264 would be 4:4:4 without the flag). Every clip is now `yuv420p`, and a test checks it.
- Connection setup ignored cancellation; the library's reply timeout is 10 seconds. `ingest` now closes the client when its context ends, and a test stops a silent camera in under 3 seconds.

Fixed on reading the code, each with a test where one is possible: a keyframe group that never ends is bounded by the byte cap; a camera that sends nothing decodable is reported after `StartTimeout`; data sent without a picture is ignored; decode-time errors resume at the next keyframe and are counted; any step back in decode time starts a new file, and decode times inside a file must increase; a file is dated by arrival time; the last picture's duration is exact; a failed write cuts off the partial fragment or marks the file damaged; an empty file is deleted; the reconnect delay resets only after video has flowed; the final close error is returned; an evicted group's memory is released; the recording tests no longer depend on connection speed or on a fixed port being free at a fixed moment; `seekcheck` cannot pass a browser that sees only the first fragment; Task 12's steps start and stop each program explicitly and cannot mark Safari accepted untested; the workflow's `grep` steps work under `pipefail` and on macOS.

Panel round 2 (2026-11-29), agy, auditing the round 1 fixes, hunting data races and following the plan as an executing agent would: 5 findings.

- Confirmed by a failing test and fixed: a round 1 fix had made `ingest` ignore parameter sets sent as a unit of their own, so such a camera delivered no parameters. They are now accepted from units without a picture as well as from keyframes.
- Confirmed by running it and fixed: `ffprobe` takes one file, so Task 12's check is now two commands.
- Confirmed and fixed: Task 1 relied on a file that was not committed. `.claude/recommended-tools.json` is now committed with this plan, and Task 1 expects a clean tree.
- Fixed: how long video flowed on a connection is now measured on the monotonic clock, from the first unit to the latest, so a system clock change or a connection that sent one picture and went silent cannot reset the reconnect delay.
- Hardened: `ingest` no longer registers its packet callback while its own cancellation hook could be closing the client.

Panel round 3 (2026-11-29), agy, auditing the round 2 changes and reading the file handling, signals and shell commands for Linux and macOS: 1 finding, nothing platform-specific.

- Confirmed by a failing test and fixed: the round 2 rearrangement of the cancellation hook had dropped its release on early returns, so a camera that hung up after connecting left one hook registered per attempt (the test counted 1 registered, 0 released). The release is deferred again.

Panel round 4 (2026-11-29), agy, re-checking that fix and tracing all ten return paths of `ingest.RunOnce` and those of `record.Run` for anything left running, registered or open: no findings. The review closed clean. One point agy could not verify was checked afterwards: in `gortsplib` v5.7.0 `Client.Start` can fail only on option validation (`client.go` lines 664 and 669), before its goroutine starts on line 766, so a failed `Start` leaves nothing behind.

### Stand-downs

- REJECTED (round 2): "calling the client's `Close` from the cancellation hook, the watchdog and the deferred call at once is unsafe". In `gortsplib` v5.7.0, `client.go` lines 808 to 811, `Close` is `c.ctxCancel()` followed by `<-c.done`: cancelling twice is harmless and any number of callers may wait on a closed channel.
- UNVERIFIED-ACCEPTED, accepted by the owner on 2026-11-29: streams that alternate between several picture parameter sets inside a keyframe group are not supported (see "What this plan covers, and what it leaves"). The container holds one. Whether any camera the owner cares about does this is not known.

---

## Later plans

These are outlines, not plans. Each is written at line level only when the code it builds on exists in the repository, after the plan before it has been executed.

- **Plan 2, persistence.** SQLite schema and migrations, data-folder lock, configuration store, segment index, storage marker, crash recovery of open segments, `reindex`, `reset-admin`, several cameras from configuration. Audio recording (decision 0002). Changes to the segment format if decision 0001 requires them.
- **Plan 3, motion, fallback and retention.** `framesource` with the FFmpeg child, motion maths and zones, motion-mode recording with pre-trigger, fallback recording, the six-step retention task. Measures motion CPU cost and lag.
- **Plan 4, live view, API and web UI.** WebRTC live view, administrator account and sessions, the `/api/v1` routes, the embedded pages.
- **Plan 5, faults and coverage.** The remaining fault tests of spec section 9, browser tests, and the complete rule-to-test table of spec section 10.
