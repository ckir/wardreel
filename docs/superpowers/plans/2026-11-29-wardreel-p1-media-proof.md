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

**Commands** are written for Git Bash on Windows and work unchanged on Linux and macOS. Run them from the repository root.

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
| `internal/tools/seekcheck/main.go` | Experiment tool: serves a recorded file and a page that seeks in it, and logs what the browser requests |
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

// Every parameter set counts: a camera that changes resolution sends a new
// SPS (and, for H.265, VPS) while the PPS may stay the same.
func TestParamsEqualComparesEverySet(t *testing.T) {
	a := Params{Codec: H265, VPS: []byte{1}, SPS: []byte{2}, PPS: []byte{3}}
	for name, b := range map[string]Params{
		"VPS": {Codec: H265, VPS: []byte{9}, SPS: []byte{2}, PPS: []byte{3}},
		"SPS": {Codec: H265, VPS: []byte{1}, SPS: []byte{9}, PPS: []byte{3}},
		"PPS": {Codec: H265, VPS: []byte{1}, SPS: []byte{2}, PPS: []byte{9}},
	} {
		if a.Equal(b) {
			t.Errorf("a different %s reported as equal", name)
		}
	}
}

func TestParamsCompleteNeedsEverySet(t *testing.T) {
	for name, p := range map[string]Params{
		"h264 without sps": {Codec: H264, PPS: []byte{2}},
		"h265 without sps": {Codec: H265, VPS: []byte{1}, PPS: []byte{3}},
		"h265 without pps": {Codec: H265, VPS: []byte{1}, SPS: []byte{2}},
	} {
		if p.Complete() {
			t.Errorf("%s reported as complete", name)
		}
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

// Over the byte cap, old groups go until one closed group is left; that one
// stays even when it and the open group together exceed the cap.
func TestByteCapKeepsExactlyOneClosedGroup(t *testing.T) {
	b := New(time.Hour, 100)
	pushGroups(b, 0, 10, 20) // 40 bytes per group; the tenth is still open
	if s := b.Stats(); s.Groups != 1 || s.Bytes != 80 {
		t.Fatalf("after many small groups: %d closed groups, %d bytes; want 1 and 80", s.Groups, s.Bytes)
	}

	b = New(time.Hour, 100)
	pushGroups(b, 0, 2, 30) // 60 bytes per group: one closed and one open exceed the cap
	if s := b.Stats(); s.Groups != 1 || s.Bytes != 120 {
		t.Fatalf("one closed group and the open one: %d closed groups, %d bytes; want 1 and 120", s.Groups, s.Bytes)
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

// Only coded slices are pictures: a unit holding just supplemental data or a
// delimiter is not one.
func TestHasPictureIgnoresUnitsWithoutSlices(t *testing.T) {
	if hasPicture([][]byte{{0x06, 1}}, media.H264) {
		t.Fatal("supplemental data alone reported as a picture")
	}
	if hasPicture([][]byte{{0x09, 0xf0}}, media.H264) {
		t.Fatal("a delimiter alone reported as a picture")
	}
}

// A camera may send an empty unit; it is skipped, not read.
func TestEmptyNALUsAreSkipped(t *testing.T) {
	if !hasPicture([][]byte{{}, {0x65, 2}}, media.H264) {
		t.Fatal("a picture after an empty unit was not found")
	}
	if hasPicture([][]byte{{}}, media.H264) {
		t.Fatal("an empty unit reported as a picture")
	}
	p, changed := mergeParams(media.Params{Codec: media.H264}, [][]byte{{}, {0x67, 1}})
	if !changed || !bytes.Equal(p.SPS, []byte{0x67, 1}) {
		t.Fatalf("params = %+v, changed = %v", p, changed)
	}
	sets := media.Params{Codec: media.H264, SPS: []byte{0x67, 1}, PPS: []byte{0x68, 2}}
	if got := withParams(sets, [][]byte{{}, {0x65, 3}}); len(got) != 4 {
		t.Fatalf("got %x", got)
	}
}

// An H.265 picture needs all three parameter sets in front of it.
func TestWithParamsAddsAllThreeForH265(t *testing.T) {
	p := media.Params{Codec: media.H265, VPS: []byte{32 << 1, 0}, SPS: []byte{33 << 1, 0}, PPS: []byte{34 << 1, 0}}
	idr := []byte{19 << 1, 0}
	got := withParams(p, [][]byte{idr})
	if len(got) != 4 || !bytes.Equal(got[0], p.VPS) || !bytes.Equal(got[1], p.SPS) || !bytes.Equal(got[2], p.PPS) || !bytes.Equal(got[3], idr) {
		t.Fatalf("got %x", got)
	}
	if got = withParams(p, [][]byte{{33 << 1, 9}, idr}); len(got) != 2 {
		t.Fatalf("parameter sets added although the unit has its own: %x", got)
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
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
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
	if len(*infos) != 1 || !(*infos)[0].Damaged || (*infos)[0].Err == nil {
		t.Fatalf("infos = %+v, want one file marked damaged, with the cause", *infos)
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

// parts reads the fragments of a segment file.
func parts(t *testing.T, path string) fmp4.Parts {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	off := 0
	for off+8 <= len(b) && string(b[off+4:off+8]) != "moof" {
		off += int(binary.BigEndian.Uint32(b[off:]))
	}
	var ps fmp4.Parts
	if err = ps.Unmarshal(b[off:]); err != nil {
		t.Fatal(err)
	}
	return ps
}

// Each fragment says where on the file's timeline it starts and how long each
// picture lasts. A player seeks by these, so they are checked in the file.
func TestFragmentsCarryTheirTimes(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	p := testParams(t)
	if err := w.WriteGOP(p, gop(0, 10), 135000, true); err != nil { // next keyframe at 1.5 s
		t.Fatal(err)
	}
	put(t, w, p, gop(135000, 10))
	closeWriter(t, w)
	ps := parts(t, (*infos)[0].Path)
	if len(ps) != 2 || len(ps[0].Tracks) != 1 || len(ps[1].Tracks) != 1 {
		t.Fatalf("fragments = %d", len(ps))
	}
	if b := ps[0].Tracks[0].BaseTime; b != 0 {
		t.Errorf("first fragment starts at %d, want 0", b)
	}
	if b := ps[1].Tracks[0].BaseTime; b != 135000 {
		t.Errorf("second fragment starts at %d, want 135000", b)
	}
	s := ps[0].Tracks[0].Samples
	if len(s) != 10 || s[0].Duration != 9000 || s[9].Duration != 54000 {
		t.Errorf("first fragment: %d pictures, durations %d and %d, want 10, 9000 and 54000", len(s), s[0].Duration, s[9].Duration)
	}
	if s[0].IsNonSyncSample || !s[1].IsNonSyncSample {
		t.Errorf("keyframe flags: first %v, second %v", !s[0].IsNonSyncSample, !s[1].IsNonSyncSample)
	}
}

func TestRotatesWhenCameraClockRunsFast(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	p := testParams(t)
	put(t, w, p, shift(gop(0, 10), 2*time.Second))
	put(t, w, p, shift(gop(media.ClockRate, 10), 2*time.Second-900*time.Millisecond))    // within the limit
	put(t, w, p, shift(gop(2*media.ClockRate, 10), 2*time.Second-1100*time.Millisecond)) // beyond it
	closeWriter(t, w)
	if len(*infos) != 2 {
		t.Fatalf("files = %d, want 2", len(*infos))
	}
	if d := (*infos)[0].Duration; d != 2*time.Second {
		t.Errorf("first file lasts %s, want 2s", d)
	}
}

// A next keyframe that is not later than the group's last picture comes from
// a restarted clock and says nothing about how long that picture lasts.
func TestNextKeyframeBeforeLastPictureIsIgnored(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	if err := w.WriteGOP(testParams(t), gop(0, 10), 81000, true); err != nil {
		t.Fatal(err)
	}
	closeWriter(t, w)
	if d := (*infos)[0].Duration; d != time.Second {
		t.Fatalf("duration = %s, want 1s", d)
	}
}

// Nor does one that is a minute or more away: the camera's clock jumped.
func TestNextKeyframeFarAheadIsIgnored(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	if err := w.WriteGOP(testParams(t), gop(0, 10), 600*media.ClockRate, true); err != nil {
		t.Fatal(err)
	}
	closeWriter(t, w)
	if d := (*infos)[0].Duration; d != time.Second {
		t.Fatalf("duration = %s, want 1s", d)
	}
}

func filesIn(t *testing.T, dir string) (n int) {
	t.Helper()
	err := filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRejectsDecodeTimesThatJump(t *testing.T) {
	w, _ := newWriter(t, time.Minute)
	units := gop(0, 3)
	units[2].DTS += 60 * media.ClockRate
	units[2].PTS = units[2].DTS
	if err := w.WriteGOP(testParams(t), units, 0, false); err == nil {
		t.Fatal("no error for a picture a minute after the one before")
	}
	if n := filesIn(t, w.Dir); n != 0 {
		t.Fatalf("%d file(s) created for a rejected group", n)
	}
}

func TestRejectsPictureWithoutData(t *testing.T) {
	w, _ := newWriter(t, time.Minute)
	units := gop(0, 3)
	units[1].NALUs = nil
	if err := w.WriteGOP(testParams(t), units, 0, false); err == nil {
		t.Fatal("no error for a picture with no data")
	}
	if n := filesIn(t, w.Dir); n != 0 {
		t.Fatalf("%d file(s) created for a rejected group", n)
	}
}

// When the file that is due to end cannot be closed, the group that starts
// the next file must still be written: the old file is reported as damaged
// and the video goes on.
func TestGroupIsKeptWhenClosingTheOldFileFails(t *testing.T) {
	w, infos := newWriter(t, time.Second)
	p := testParams(t)
	put(t, w, p, gop(0, 10))
	w.f.Close() // closing the file again will fail, as on a lost drive
	put(t, w, p, gop(media.ClockRate, 10))
	closeWriter(t, w)
	if len(*infos) != 2 || !(*infos)[0].Damaged || (*infos)[1].Damaged {
		t.Fatalf("infos = %+v, want a damaged file and then a good one", *infos)
	}
	if d := (*infos)[1].Duration; d != time.Second {
		t.Fatalf("second file lasts %s, want 1s", d)
	}
}

// shortFile fails a write part-way, once, as a disc that fills up does.
type shortFile struct {
	file
	left       int  // bytes still accepted before the failure; negative once it has happened
	noTruncate bool // the file cannot be cut back either
	noRewind   bool // nor can writing be moved back to an earlier place
}

func (s *shortFile) Seek(offset int64, whence int) (int64, error) {
	if s.noRewind && s.left < 0 && whence == io.SeekStart {
		return 0, errors.New("cannot seek")
	}
	return s.file.Seek(offset, whence)
}

func (s *shortFile) Truncate(size int64) error {
	if s.noTruncate {
		return errors.New("cannot truncate")
	}
	return s.file.Truncate(size)
}

func (s *shortFile) Write(b []byte) (int, error) {
	if s.left < 0 || len(b) <= s.left {
		if s.left >= 0 {
			s.left -= len(b)
		}
		return s.file.Write(b)
	}
	n, _ := s.file.Write(b[:s.left])
	s.left = -1
	return n, errors.New("no space left")
}

// A fragment that could not be written whole is taken out again, so the file
// still ends on a complete one and can go on being written.
func TestPartlyWrittenFragmentIsRemoved(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	p := testParams(t)
	put(t, w, p, gop(0, 10))
	before, err := os.Stat(w.info.Path)
	if err != nil {
		t.Fatal(err)
	}
	w.f = &shortFile{file: w.f, left: 20}
	if err = w.WriteGOP(p, gop(media.ClockRate, 10), 0, false); err == nil {
		t.Fatal("no error for a write that failed part-way")
	}
	after, err := os.Stat(w.info.Path)
	if err != nil {
		t.Fatal(err)
	}
	if after.Size() != before.Size() {
		t.Fatalf("file is %d bytes after the failed write, want the %d it had before", after.Size(), before.Size())
	}
	put(t, w, p, gop(media.ClockRate, 10))
	closeWriter(t, w)
	if len(*infos) != 1 || (*infos)[0].Damaged {
		t.Fatalf("infos = %+v, want one undamaged file", *infos)
	}
	ps := parts(t, (*infos)[0].Path)
	if len(ps) != 2 || ps[1].Tracks[0].BaseTime != media.ClockRate {
		t.Fatalf("fragments = %d, want 2 with the second at 1 s", len(ps))
	}
	if d := (*infos)[0].Duration; d != 2*time.Second {
		t.Fatalf("duration = %s, want 2s", d)
	}
}

// When the partly written fragment cannot be taken out, the file ends in a
// broken one and must be reported as damaged, although closing it succeeds.
func TestDamageIsReportedWhenAFragmentCannotBeRemoved(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	p := testParams(t)
	put(t, w, p, gop(0, 10))
	w.f = &shortFile{file: w.f, left: 20, noTruncate: true}
	if err := w.WriteGOP(p, gop(media.ClockRate, 10), 0, false); err == nil {
		t.Fatal("no error for a write that failed part-way")
	}
	closeWriter(t, w)
	if len(*infos) != 1 || !(*infos)[0].Damaged || (*infos)[0].Err == nil {
		t.Fatalf("infos = %+v, want one file marked damaged, with the cause", *infos)
	}
}

func TestLonePictureIsAssumedToLastATwentyFifthOfASecond(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	put(t, w, testParams(t), gop(0, 1))
	closeWriter(t, w)
	if d := (*infos)[0].Duration; d != 40*time.Millisecond {
		t.Fatalf("duration = %s, want 40ms", d)
	}
}

// A group must start where the one before it ended, or later. One that starts
// earlier, even after the last picture's own decode time, would lie on top of
// video already in the file.
func TestGroupStartingBeforeTheLastEndedStartsANewFile(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	p := testParams(t)
	if err := w.WriteGOP(p, gop(0, 3), media.ClockRate, true); err != nil { // lasts until 1 s
		t.Fatal(err)
	}
	put(t, w, p, gop(media.ClockRate/2, 2)) // starts at 0.5 s
	closeWriter(t, w)
	if len(*infos) != 2 {
		t.Fatalf("files = %d, want 2", len(*infos))
	}
	if d := (*infos)[0].Duration; d != time.Second {
		t.Errorf("first file lasts %s, want 1s", d)
	}
}

// An empty file that cannot be deleted still exists, so it is reported.
func TestEmptyFileThatCannotBeDeletedIsReported(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	if err := w.open(testParams(t), gop(0, 1)[0]); err != nil {
		t.Fatal(err)
	}
	// Point the writer at something that cannot be removed: a folder that is not empty.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	w.info.Path = dir
	if err := w.Close(); err == nil {
		t.Fatal("no error when the empty file could not be deleted")
	}
	if len(*infos) != 1 || !(*infos)[0].Damaged || (*infos)[0].Err == nil {
		t.Fatalf("infos = %+v, want the file reported as damaged, with the cause", *infos)
	}
}

// The limit on a step between pictures does not depend on how long a file may
// be: one picture a second is a real stream, also with one-second files.
func TestSlowStreamIsAcceptedWhateverTheFileLength(t *testing.T) {
	w, infos := newWriter(t, time.Second)
	p := testParams(t)
	units := gop(0, 2)
	units[1].DTS, units[1].PTS = media.ClockRate, media.ClockRate
	units[1].Arrival = time.Second
	if err := w.WriteGOP(p, units, 2*media.ClockRate, true); err != nil {
		t.Fatal(err)
	}
	closeWriter(t, w)
	if d := (*infos)[0].Duration; d != 2*time.Second {
		t.Fatalf("duration = %s, want 2s", d)
	}
}

func TestTicksDoesNotOverflowOnLongSpans(t *testing.T) {
	if d := ticks(200 * 3600 * media.ClockRate); d != 200*time.Hour {
		t.Fatalf("200 hours of ticks = %s", d)
	}
	if d := ticks(media.ClockRate/2 + 1); d != 500*time.Millisecond+time.Second/media.ClockRate {
		t.Fatalf("half a second and one tick = %s", d)
	}
}

// The fragment was taken out, but writing could not be moved back to where it
// began: the next write would land in the wrong place, so the file is damaged.
func TestDamageIsReportedWhenWritingCannotBeMovedBack(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	p := testParams(t)
	put(t, w, p, gop(0, 10))
	w.f = &shortFile{file: w.f, left: 20, noRewind: true}
	if err := w.WriteGOP(p, gop(media.ClockRate, 10), 0, false); err == nil {
		t.Fatal("no error for a write that failed part-way")
	}
	closeWriter(t, w)
	if len(*infos) != 1 || !(*infos)[0].Damaged || (*infos)[0].Err == nil {
		t.Fatalf("infos = %+v, want one file marked damaged, with the cause", *infos)
	}
}

// Files are named and filed by UTC whatever zone the clock function answers in.
func TestFileIsNamedInUTC(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	zone := time.FixedZone("east", 3*3600)
	w.Wall = func(arrival time.Duration) time.Time { return epoch.Add(arrival).In(zone) }
	put(t, w, testParams(t), gop(0, 10))
	closeWriter(t, w)
	i := (*infos)[0]
	if !strings.Contains(filepath.ToSlash(i.Path), "/cam1/2026/11/29/14/20261129T140510Z-") {
		t.Errorf("path = %s, want the UTC date and hour", i.Path)
	}
	if i.Start.Location() != time.UTC || !i.Start.Equal(epoch) {
		t.Errorf("start = %s, want %s in UTC", i.Start, epoch)
	}
}

// Parameter sets the muxer cannot use must not leave a file behind.
func TestUnusableParametersLeaveNoFile(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	p := testParams(t)
	p.SPS = []byte{0x67}
	if err := w.WriteGOP(p, gop(0, 3), 0, false); err == nil {
		t.Fatal("no error for parameter sets that cannot be parsed")
	}
	if n := filesIn(t, w.Dir); n != 0 || len(*infos) != 0 {
		t.Fatalf("%d file(s) left, %d reported; want none", n, len(*infos))
	}

	// If the file cannot be taken away again, it exists and is reported.
	remove = func(string) error { return errors.New("cannot delete") }
	defer func() { remove = os.Remove }()
	if err := w.WriteGOP(p, gop(0, 3), 0, false); err == nil {
		t.Fatal("no error for parameter sets that cannot be parsed")
	}
	if len(*infos) != 1 || !(*infos)[0].Damaged || (*infos)[0].Err == nil || filesIn(t, w.Dir) != 1 {
		t.Fatalf("infos = %+v, want the leftover file reported as damaged", *infos)
	}
}

// The limit on the distance to the next keyframe is MaxStep exactly: one tick
// less is still believed, the limit itself is not.
func TestNextKeyframeIsBelievedUpToMaxStep(t *testing.T) {
	const last = 9 * media.ClockRate / 10 // decode time of the last picture of gop(0, 10)
	w, infos := newWriter(t, time.Hour)
	if err := w.WriteGOP(testParams(t), gop(0, 10), last+maxStep-1, true); err != nil {
		t.Fatal(err)
	}
	closeWriter(t, w)
	if d, want := (*infos)[0].Duration, ticks(last+maxStep-1); d != want {
		t.Fatalf("one tick under the limit: duration = %s, want %s", d, want)
	}

	w, infos = newWriter(t, time.Hour)
	if err := w.WriteGOP(testParams(t), gop(0, 10), last+maxStep, true); err != nil {
		t.Fatal(err)
	}
	closeWriter(t, w)
	if d := (*infos)[0].Duration; d != time.Second {
		t.Fatalf("at the limit: duration = %s, want 1s (the estimate)", d)
	}
}

// Fragments are numbered in the order they were written.
func TestFragmentsAreNumberedInOrder(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	p := testParams(t)
	for i := int64(0); i < 3; i++ {
		put(t, w, p, gop(i*media.ClockRate, 10))
	}
	closeWriter(t, w)
	ps := parts(t, (*infos)[0].Path)
	if len(ps) != 3 {
		t.Fatalf("fragments = %d, want 3", len(ps))
	}
	for i := 1; i < len(ps); i++ {
		if ps[i].SequenceNumber != ps[i-1].SequenceNumber+1 {
			t.Fatalf("fragment %d is numbered %d after %d", i, ps[i].SequenceNumber, ps[i-1].SequenceNumber)
		}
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
	"errors"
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

// MaxStep is the longest time one picture may last. A longer step between
// decode times is a jump of the camera's clock, not a picture. It is far
// above any real frame interval and far below what the duration fields can
// hold. A smaller jump is not caught here: it shows as one long picture, and
// the drift check starts a new file at the next group.
const MaxStep = time.Minute

// maxStep is MaxStep in clock ticks.
const maxStep = int64(MaxStep/time.Second) * media.ClockRate

// Info describes a segment file.
type Info struct {
	Path     string
	Start    time.Time     // wall clock, UTC, when the file's first picture arrived
	Duration time.Duration // media time written
	Bytes    int64
	Fallback bool
	Damaged  bool  // a write or close failed; the file may end in a broken fragment
	Err      error // what failed, when Damaged is set
}

// remove deletes a file. Tests replace it to make a deletion fail.
var remove = os.Remove

// file is what the writer needs of the open segment file. It is an *os.File
// except in tests that make a write fail.
type file interface {
	io.WriteSeeker
	Truncate(size int64) error
	Close() error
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

	f            file
	info         Info
	params       media.Params
	startArrival time.Duration
	startDTS     int64
	endDTS       int64 // decode time at which the last picture written ends
	seq          uint32
	damaged      bool
	failure      error // what set damaged
}

// WriteGOP appends one keyframe group as one fragment. nextDTS is the decode
// time of the keyframe that follows the group, which fixes how long its last
// picture lasts; pass hasNext false when that is not known.
//
// A new file is started when none is open, when MaxLen is reached, when the
// parameters change, when the camera's clock restarts, or when it has drifted
// more than MaxDrift from the server's.
//
// A group that is refused for its pictures or their decode times leaves the
// writer as it was. Parameter sets that cannot be used are found only when
// the next file is opened, by which time the file before it has been ended.
// After a failed write the file stays open and the caller decides whether to
// Close it: the partly written fragment has been removed, or, where even
// that failed, the file will be reported as damaged when it is closed.
func (w *Writer) WriteGOP(p media.Params, units []media.Unit, nextDTS int64, hasNext bool) error {
	if len(units) == 0 || !units[0].Keyframe {
		return fmt.Errorf("segment: a group must start with a keyframe")
	}
	if !p.Complete() {
		return fmt.Errorf("segment: incomplete parameter sets")
	}
	for i, u := range units {
		if len(u.NALUs) == 0 {
			return fmt.Errorf("segment: picture %d of the group has no data", i)
		}
		if i == 0 {
			continue
		}
		if u.DTS <= units[i-1].DTS {
			return fmt.Errorf("segment: decode times do not increase (%d after %d)", u.DTS, units[i-1].DTS)
		}
		if u.DTS-units[i-1].DTS >= maxStep {
			return fmt.Errorf("segment: decode times jump (%d after %d)", u.DTS, units[i-1].DTS)
		}
	}
	last := len(units) - 1
	if hasNext && nextDTS <= units[last].DTS {
		hasNext = false // a restarted clock: fall back to the estimate
	}
	if hasNext && nextDTS-units[last].DTS >= maxStep {
		hasNext = false // a clock that jumped ahead: likewise
	}

	if w.f != nil {
		// Decode times never go backwards within a session, so a group that
		// starts before the last picture written has ended is a new camera
		// session.
		restarted := units[0].DTS < w.endDTS
		// Media time comes from the camera's clock, the timeline from the
		// server's. When they have drifted apart by more than MaxDrift since
		// the file began, a new file re-anchors them.
		drift := (units[0].Arrival - w.startArrival) - ticks(units[0].DTS-w.startDTS)
		drifted := drift > MaxDrift || drift < -MaxDrift
		if restarted || drifted || !p.Equal(w.params) || ticks(units[0].DTS-w.startDTS) >= w.MaxLen {
			// A failure to close the old file has been reported through
			// OnClose, with the file marked damaged. It must not cost the
			// group in hand, which belongs to the next file.
			_ = w.Close()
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
		w.damaged, w.failure = true, err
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
			w.damaged, w.failure = true, errors.Join(err, terr)
		} else if _, serr := w.f.Seek(offset, io.SeekStart); serr != nil {
			w.damaged, w.failure = true, errors.Join(err, serr)
		}
		return fmt.Errorf("segment: %w", err)
	}
	w.seq++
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
		if rerr := remove(path); rerr != nil && w.OnClose != nil {
			// The file could not be taken away again: it exists, so it is reported.
			w.OnClose(Info{Path: path, Start: start, Fallback: w.Fallback, Damaged: true, Err: errors.Join(err, rerr)})
		}
		return fmt.Errorf("segment: %w", err)
	}
	w.f, w.params, w.seq, w.damaged, w.failure = f, p, 0, false, nil
	w.startArrival = first.Arrival
	w.startDTS, w.endDTS = first.DTS, first.DTS
	w.info = Info{Path: path, Start: start, Fallback: w.Fallback}
	return nil
}

// Close finishes the current file, if any. A file that holds no video is
// deleted and not reported. OnClose is called even when closing fails, or
// when an empty file could not be deleted, with Damaged and Err set, so a
// caller never loses track of a file that exists.
func (w *Writer) Close() error {
	if w.f == nil {
		return nil
	}
	f, empty := w.f, w.seq == 0
	w.f = nil
	size, serr := f.Seek(0, io.SeekEnd)
	cerr := f.Close()
	if empty {
		if rerr := remove(w.info.Path); rerr != nil {
			w.info.Bytes, w.info.Damaged, w.info.Err = size, true, rerr
			if w.OnClose != nil {
				w.OnClose(w.info)
			}
			return fmt.Errorf("segment: %w", rerr)
		}
		return nil
	}
	w.info.Bytes = size
	w.info.Duration = ticks(w.endDTS - w.startDTS)
	w.info.Damaged = w.damaged || serr != nil || cerr != nil
	w.info.Err = errors.Join(w.failure, serr, cerr)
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

// ticks converts clock ticks to a duration. Whole seconds are converted
// apart from the rest so that long spans do not overflow.
func ticks(n int64) time.Duration {
	return time.Duration(n/media.ClockRate)*time.Second + time.Duration(n%media.ClockRate)*time.Second/media.ClockRate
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
	"bytes"
	"context"
	"log/slog"
	"os/exec"
	"regexp"
	"strings"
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
		"too long a name": {URL: "rtsp://h/s", Dir: "x", Camera: strings.Repeat("a", 65)},
		"device name":     {URL: "rtsp://h/s", Dir: "x", Camera: "NUL"},
		"numbered device": {URL: "rtsp://h/s", Dir: "x", Camera: "com3"},
	}
	for name, o := range cases {
		// Options that are wrongly accepted would start recording; the time
		// limit turns that into a failure and not a hang.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if err := Run(ctx, o); err == nil {
			t.Errorf("%s: no error", name)
		}
		cancel()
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
	var logged bytes.Buffer // written only by Run, read only after it has returned
	go func() {
		done <- Run(ctx, Options{
			URL: url, Dir: t.TempDir(), Camera: "cam1", SegmentLen: time.Minute,
			Log:      slog.New(slog.NewTextHandler(&logged, nil)),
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
	// The log tells an operator what happened: video twice, and its end once
	// before the reconnect.
	if n := strings.Count(logged.String(), "receiving video"); n != 2 {
		t.Errorf("\"receiving video\" logged %d times, want 2", n)
	}
	if !strings.Contains(logged.String(), "stream ended; reconnecting") {
		t.Errorf("the end of the first session is not in the log")
	}
}

func TestDefaults(t *testing.T) {
	o := Options{URL: "rtsp://h/s", Dir: "x", Camera: "cam1"}
	if err := o.defaults(); err != nil {
		t.Fatal(err)
	}
	if o.SegmentLen != time.Minute || o.BufferSpan != 15*time.Second || o.BufferBytes != 64<<20 ||
		o.RetryMin != time.Second || o.RetryMax != time.Minute || o.Log == nil {
		t.Fatalf("defaults = %+v", o)
	}
	o = Options{URL: "rtsp://h/s", Dir: "x", Camera: "cam1", RetryMin: 2 * time.Second, RetryMax: 5 * time.Second}
	if err := o.defaults(); err != nil || o.RetryMin != 2*time.Second || o.RetryMax != 5*time.Second {
		t.Fatalf("given delays not kept: %+v, %v", o, err)
	}
}

// A file is dated by when its first picture arrived, not by when it is written.
func TestWallClockDatesByArrival(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 10, 0, time.UTC)
	wall := wallClock(func() time.Time { return now }, func() time.Duration { return 10 * time.Second })
	if got, want := wall(4*time.Second), now.Add(-6*time.Second); !got.Equal(want) {
		t.Fatalf("something that arrived 6 s ago is dated %s, want %s", got, want)
	}
}

func TestSessionAnnouncesItsFirstPictureOnce(t *testing.T) {
	n := 0
	s := &session{Buffer: ringbuf.New(time.Second, 1<<20), onFirst: func() { n++ }}
	s.Push(media.Unit{Arrival: time.Second, Keyframe: true, NALUs: [][]byte{{0x65}}})
	s.Push(media.Unit{Arrival: 2 * time.Second, NALUs: [][]byte{{0x41}}})
	if n != 1 {
		t.Fatalf("announced %d times, want once", n)
	}
}

// A camera that was never reached has not had a stream that could end.
func TestLogSaysWhenNoVideoWasReceived(t *testing.T) {
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	err := Run(ctx, Options{URL: "rtsp://127.0.0.1:1/none", Dir: t.TempDir(), Camera: "cam1",
		Log: slog.New(slog.NewTextHandler(&out, nil)), RetryMin: 100 * time.Millisecond, RetryMax: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "no video received") || strings.Contains(got, "stream ended") || strings.Contains(got, "receiving video") {
		t.Fatalf("log = %s", got)
	}
}

// lockedBuffer is a log destination that can be read while Run is writing.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// A camera that stays unreachable is tried less and less often.
func TestRunWaitsLongerAfterEachFailure(t *testing.T) {
	var out lockedBuffer
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{URL: "rtsp://127.0.0.1:1/none", Dir: t.TempDir(), Camera: "cam1",
			Log: slog.New(slog.NewTextHandler(&out, nil)), RetryMin: 50 * time.Millisecond, RetryMax: 150 * time.Millisecond})
	}()
	retry := regexp.MustCompile(`retry_in=(\S+)`)
	var waits []string
	waitFor(t, 30*time.Second, "four failed attempts", func() bool {
		waits = waits[:0]
		for _, m := range retry.FindAllStringSubmatch(out.String(), -1) {
			waits = append(waits, m[1])
		}
		return len(waits) >= 4
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(waits[:4], " "), "50ms 100ms 150ms 150ms"; got != want {
		t.Fatalf("waits = %s, want %s", got, want)
	}
}

func TestAcceptsEveryAllowedCameraName(t *testing.T) {
	for _, name := range []string{strings.Repeat("a", 64), "front-door_2", "console", "com10", "A"} {
		o := Options{URL: "rtsp://h/s", Dir: "x", Camera: name}
		if err := o.defaults(); err != nil {
			t.Errorf("%q refused: %v", name, err)
		}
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

// deviceName matches the names Windows reserves for devices. The camera name
// becomes a folder, and a storage folder may be moved between systems, so
// they are refused everywhere.
var deviceName = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9]|lpt[0-9])$`)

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
	if deviceName.MatchString(o.Camera) {
		return fmt.Errorf("record: camera name %q is a device name on Windows and cannot be a folder", o.Camera)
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

	onFirst func() // called once, when the first unit arrives; may be nil
}

func (s *session) Push(u media.Unit) {
	at := int64(u.Arrival) + 1
	if s.first.CompareAndSwap(0, at) && s.onFirst != nil {
		s.onFirst()
	}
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

// wallClock returns the function that gives the wall-clock time of something
// that arrived at monotonic time a. now and clock read the two clocks at the
// same moment.
func wallClock(now func() time.Time, clock func() time.Duration) func(time.Duration) time.Time {
	return func(a time.Duration) time.Time { return now().Add(a - clock()) }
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
		Wall: wallClock(time.Now, clock)}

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
		s := &session{Buffer: buf, onFirst: func() { log.Info("receiving video") }}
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
		if s.first.Load() == 0 {
			log.Warn("no video received; trying again", "err", err, "retry_in", wait)
		} else {
			log.Warn("stream ended; reconnecting", "err", err, "retry_in", wait)
		}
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
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/rtsptest"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/testclip"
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

// Being told to stop is not a failure: the command exits with 0 even when the
// camera was never reached.
func TestStopRequestExitsCleanly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	var stderr bytes.Buffer
	code := run(ctx, []string{"record", "--url", "rtsp://127.0.0.1:1/none", "--out", t.TempDir()}, &stderr)
	if code != 0 {
		t.Fatalf("exit code %d, want 0; stderr: %s", code, stderr.String())
	}
}

func TestOptionsComeFromTheCommandLine(t *testing.T) {
	var stderr bytes.Buffer
	o, ok := options([]string{"record", "--url", "rtsp://h/s", "--out", "d", "--camera", "yard", "--segment", "90s", "--udp"}, &stderr)
	if !ok {
		t.Fatalf("not accepted: %s", stderr.String())
	}
	if o.URL != "rtsp://h/s" || o.Dir != "d" || o.Camera != "yard" || o.SegmentLen != 90*time.Second || !o.UDP {
		t.Fatalf("options = %+v", o)
	}
	o, ok = options([]string{"record", "--url", "rtsp://h/s", "--out", "d"}, &stderr)
	if !ok || o.Camera != "camera" || o.SegmentLen != time.Minute || o.UDP {
		t.Fatalf("defaults = %+v", o)
	}
}

func TestReportSaysWhatHappenedToASegment(t *testing.T) {
	var out bytes.Buffer
	log := slog.New(slog.NewTextHandler(&out, nil))
	report(log, "yard", segment.Info{Path: "a.mp4", Duration: 5 * time.Second, Bytes: 1234})
	good := out.String()
	for _, want := range []string{"level=INFO", "segment closed", "camera=yard", "path=a.mp4", "duration=5s", "bytes=1234"} {
		if !strings.Contains(good, want) {
			t.Errorf("good segment: %q not in %s", want, good)
		}
	}
	out.Reset()
	report(log, "yard", segment.Info{Path: "b.mp4", Duration: 3 * time.Second, Bytes: 99, Damaged: true, Err: errors.New("disc gone")})
	bad := out.String()
	for _, want := range []string{"level=ERROR", "camera=yard", "path=b.mp4", "duration=3s", "bytes=99", "disc gone"} {
		if !strings.Contains(bad, want) {
			t.Errorf("damaged segment: %q not in %s", want, bad)
		}
	}
}

// The command tells the operator about every file it closes.
func TestRecordingLogsItsClosedSegments(t *testing.T) {
	clip := testclip.Make(t, media.H264)
	srv, err := rtsptest.Start(clip, media.H264, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var stderr bytes.Buffer
	code := run(ctx, []string{"record", "--url", srv.URL(), "--out", t.TempDir(), "--camera", "yard"}, &stderr)
	if code != 0 {
		t.Fatalf("exit code %d; stderr: %s", code, stderr.String())
	}
	if got := stderr.String(); !strings.Contains(got, "segment closed") || !strings.Contains(got, "camera=yard") || !strings.Contains(got, ".mp4") {
		t.Fatalf("no closed segment in the log: %s", got)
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

// options reads the command line. ok is false when it is not a usable record
// command; the usage text has then been printed.
func options(args []string, stderr io.Writer) (o record.Options, ok bool) {
	if len(args) == 0 || args[0] != "record" {
		fmt.Fprint(stderr, usage)
		return o, false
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
		return o, false
	}
	if *url == "" || *out == "" || fs.NArg() != 0 {
		fmt.Fprint(stderr, usage)
		return o, false
	}
	return record.Options{URL: *url, UDP: *udp, Dir: *out, Camera: *camera, SegmentLen: *seg}, true
}

// report logs a segment file that has been closed.
func report(log *slog.Logger, camera string, i segment.Info) {
	if i.Damaged {
		log.Error("segment closed with errors; it may be incomplete", "camera", camera, "path", i.Path,
			"duration", i.Duration, "bytes", i.Bytes, "err", i.Err)
		return
	}
	log.Info("segment closed", "camera", camera, "path", i.Path, "duration", i.Duration, "bytes", i.Bytes)
}

// run is main without the process-wide parts, so it can be tested.
func run(ctx context.Context, args []string, stderr io.Writer) int {
	o, ok := options(args, stderr)
	if !ok {
		return 2
	}
	log := slog.New(slog.NewTextHandler(stderr, nil))
	o.Log = log
	o.OnSegment = func(i segment.Info) { report(log, o.Camera, i) }
	err := record.Run(ctx, o)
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

Two small programs for trying things by hand. Neither is part of the product. `testcam` is a thin wrapper over `rtsptest` and has no tests of its own. `seekcheck` is the instrument for the experiment in Task 12: it serves one recorded file and a page that seeks in it, and it logs every request the browser makes together with how much video had been sent before each seek. Its server side is tested; what the page does in a browser is exercised by Task 12 itself.

`seekcheck` was rewritten while this plan was being executed, because its first version could not have failed (see "Review record"). What follows is the version in the repository.

**Files:**
- Create: `internal/tools/testcam/main.go`, `internal/tools/seekcheck/main.go`
- Test: `internal/tools/seekcheck/main_test.go`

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

- [ ] **Step 2: Write the failing tests for `seekcheck`**

Create `internal/tools/seekcheck/main_test.go`:

```go
package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// log is a buffer the server may write to while the test reads it.
type log struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *log) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *log) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// waitFor polls the log for a line containing want. A handler writes its line
// after the response has been sent, so the client can be ahead of the log.
func (l *log) waitFor(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(l.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("log never showed %q; log is:\n%s", want, l.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// content is a file of 1000 bytes whose value at each position is known.
func content() []byte {
	b := make([]byte, 1000)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

func start(t *testing.T) (*server, *httptest.Server, *log) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "segment.mp4")
	if err := os.WriteFile(file, content(), 0o644); err != nil {
		t.Fatal(err)
	}
	out := &log{}
	s, err := newServer(file, 60, out)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.handler())
	t.Cleanup(ts.Close)
	return s, ts, out
}

func get(t *testing.T, url, rangeHeader string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, body
}

func TestPageNamesTheVideoAndItsLength(t *testing.T) {
	s, ts, _ := start(t)
	status, body := get(t, ts.URL+"/", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if !strings.Contains(string(body), `src="`+s.videoPath()+`"`) {
		t.Fatalf("the page does not point at %s", s.videoPath())
	}
	if !strings.Contains(string(body), "const EXPECT = 60;") {
		t.Fatal("the page does not carry the file's length")
	}
	if status, _ = get(t, ts.URL+"/something-else", ""); status != http.StatusNotFound {
		t.Fatalf("an unknown address returned %d, want 404", status)
	}
}

func TestVideoHonoursRangeRequestsAndLogsThem(t *testing.T) {
	s, ts, out := start(t)
	status, body := get(t, ts.URL+s.videoPath(), "bytes=10-19")
	if status != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", status)
	}
	if !bytes.Equal(body, content()[10:20]) {
		t.Fatalf("body = %v, want bytes 10 to 19 of the file", body)
	}
	out.waitFor(t, "VIDEO GET range=bytes=10-19 status=206 sent=10 total_sent=10 of 1000")
}

// Every start serves the video at an address of its own, so a browser cannot
// answer from a file it fetched during an earlier run.
func TestEachStartServesTheVideoAtItsOwnAddress(t *testing.T) {
	first, _, _ := start(t)
	second, ts, _ := start(t)
	if first.videoPath() == second.videoPath() {
		t.Fatalf("two servers share the address %s", first.videoPath())
	}
	if status, _ := get(t, ts.URL+first.videoPath(), ""); status != http.StatusNotFound {
		t.Fatalf("an earlier run's address returned %d, want 404", status)
	}
}

// A mark from the page is printed with how much video had been sent when it
// arrived. That is what shows whether a seek was answered from data the
// browser already held.
func TestMarksArePrintedWithTheBytesSentSoFar(t *testing.T) {
	s, ts, out := start(t)
	if status, body := get(t, ts.URL+s.videoPath(), ""); status != http.StatusOK || len(body) != 1000 {
		t.Fatalf("whole file: status %d, %d bytes", status, len(body))
	}
	out.waitFor(t, "VIDEO GET range=none status=200 sent=1000 total_sent=1000 of 1000")

	resp, err := http.Post(ts.URL+"/mark", "text/plain", strings.NewReader("seek 1: to 31.2 s\n"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", resp.StatusCode)
	}
	out.waitFor(t, "PAGE seek 1: to 31.2 s | video bytes sent so far: 1000 of 1000")
}

func TestMarkAcceptsOnlyPost(t *testing.T) {
	_, ts, _ := start(t)
	if status, _ := get(t, ts.URL+"/mark", ""); status != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mark returned %d, want 405", status)
	}
}

func TestMissingFileIsAnError(t *testing.T) {
	if _, err := newServer(filepath.Join(t.TempDir(), "absent.mp4"), 60, io.Discard); err == nil {
		t.Fatal("no error for a file that does not exist")
	}
}
```

- [ ] **Step 3: Run the tests to verify they fail**

Run: `go test ./internal/tools/seekcheck/`

Expected: the build fails with `undefined: server` and `undefined: newServer`.

- [ ] **Step 4: Create `internal/tools/seekcheck/main.go`**

```go
// Command seekcheck serves one recorded segment and a page that tests whether
// a browser can seek inside it, and logs what the browser asked for. It
// answers an open question of the design and is not part of the product.
//
//	go run ./internal/tools/seekcheck <file.mp4> <seconds>
//
// <seconds> is how long the file lasts. The page seeks to four fixed places
// in it, forwards and backwards, and records where the browser actually
// lands. The places come from <seconds>, not from the length the browser
// reports, because a browser that cannot index the file may report a length
// of a second or two, or an infinite one. Each seek is given 20 seconds, so a
// browser that can get there only by downloading everything before that
// point has the chance to, and the log shows how much it downloaded.
//
// Use a file of realistic size: tens of megabytes. A browser that already
// holds the whole file can seek inside it without any index, so a small file
// passes whatever the format. The log printed here shows, for every seek, how
// much video had been sent when the seek was issued; a result means something
// only when that is well short of the whole file.
//
// The video is served at an address that is new on every start, so a browser
// cannot answer from a file it fetched during an earlier run.
package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

const page = `<!doctype html>
<meta charset="utf-8">
<title>seekcheck: running</title>
<video id="v" src="VIDEO_URL" muted playsinline controls width="640"></video>
<pre id="out">running...</pre>
<script>
const EXPECT = EXPECT_SECONDS;
// Fractions of the file's real length to seek to, in this order: forwards
// and backwards. They are chosen so that no two land on the same picture of
// a short clip played in a loop.
const TARGETS = [0.52, 0.11, 0.87, 0.27];
const SEEK_LIMIT = 20000; // milliseconds allowed for one seek
const v = document.getElementById('v'), out = document.getElementById('out');
const r = {userAgent: navigator.userAgent, seeks: []};

// mark tells the server what the page is about to do. The server prints it
// with the amount of video sent so far. Each mark is awaited, so the server
// has recorded it before the page acts.
function mark(text) {
  return fetch('/mark', {method: 'POST', body: text}).catch(() => {});
}
function once(name) {
  return new Promise(resolve => v.addEventListener(name, resolve, {once: true}));
}
function sleep(ms) {
  return new Promise(resolve => setTimeout(resolve, ms));
}
function seekableEnd() {
  return v.seekable.length ? v.seekable.end(v.seekable.length - 1) : 0;
}

let finished = false;
async function done(pass, why) {
  if (finished) return;
  finished = true;
  r.pass = pass; r.why = why;
  r.durationAtEnd = String(v.duration);
  out.textContent = JSON.stringify(r, null, 2);
  await mark('result: ' + JSON.stringify(r));
  document.title = 'seekcheck: ' + (pass ? 'PASS' : 'FAIL');
}
setTimeout(() => done(false, 'timed out after 100 s'), 100000);
v.addEventListener('error', () => done(false, 'media error ' + (v.error && v.error.code)));

async function run() {
  if (v.readyState < 1) await once('loadedmetadata');
  // What the browser believes about the file before any seek. Kept as text
  // because the length may be reported as Infinity.
  r.duration = String(v.duration);
  r.seekableEnd = String(seekableEnd());
  await mark('metadata: duration ' + v.duration + ' s, seekable to ' + seekableEnd() + ' s');
  for (let i = 0; i < TARGETS.length; i++) {
    if (finished) return;
    const want = EXPECT * TARGETS[i];
    await mark('seek ' + (i + 1) + ': to ' + want.toFixed(1) + ' s');
    const began = performance.now();
    v.currentTime = want;
    const finishedSeek = await Promise.race([once('seeked').then(() => true), sleep(SEEK_LIMIT).then(() => false)]);
    if (finished) return;
    const s = {want: +want.toFixed(1), got: +v.currentTime.toFixed(1), readyState: v.readyState,
               ms: Math.round(performance.now() - began), finished: finishedSeek};
    // readyState 2 or more means the picture at the new position is available.
    s.ok = finishedSeek && Math.abs(v.currentTime - want) < 1.5 && v.readyState >= 2;
    r.seeks.push(s);
    await mark('seeked ' + (i + 1) + ': ' + (finishedSeek ? 'at ' : 'NOT FINISHED after ' + SEEK_LIMIT / 1000 + ' s, at ') +
               s.got + ' s, readyState ' + s.readyState + ', after ' + s.ms + ' ms');
    if (!s.ok) {
      return done(false, 'seek ' + (i + 1) + ': asked for ' + s.want + ' s, ' +
                  (finishedSeek ? 'landed at ' + s.got + ' s' : 'did not finish in ' + SEEK_LIMIT / 1000 + ' s') +
                  ', readyState ' + s.readyState);
    }
  }
  done(true, 'all ' + TARGETS.length + ' seeks landed and showed a picture');
}
run();
</script>
`

// server serves one file and records what the browser does with it.
type server struct {
	file   string
	size   int64
	expect float64 // the file's length in seconds
	token  string  // makes the video's address unique to this start
	out    io.Writer
	mu     sync.Mutex   // serialises lines written to out
	sent   atomic.Int64 // video bytes written to browsers so far
}

func newServer(file string, expect float64, out io.Writer) (*server, error) {
	st, err := os.Stat(file)
	if err != nil {
		return nil, err
	}
	if st.IsDir() {
		return nil, fmt.Errorf("%s is a folder", file)
	}
	var b [8]byte
	if _, err = rand.Read(b[:]); err != nil {
		return nil, err
	}
	return &server{file: file, size: st.Size(), expect: expect, token: hex.EncodeToString(b[:]), out: out}, nil
}

// videoPath is the address the video is served at for this start only.
func (s *server) videoPath() string { return "/video-" + s.token + ".mp4" }

func (s *server) logf(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fmt.Fprintf(s.out, format+"\n", args...)
}

// countingWriter counts the bytes of one response as they are written, and
// adds them to the server's running total as it goes, so a mark that arrives
// during a long response sees what has been sent up to that moment.
type countingWriter struct {
	http.ResponseWriter
	total  *atomic.Int64
	n      int64
	status int
}

func (c *countingWriter) WriteHeader(status int) {
	c.status = status
	c.ResponseWriter.WriteHeader(status)
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	c.n += int64(n)
	c.total.Add(int64(n))
	return n, err
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/" {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		html := strings.NewReplacer(
			"VIDEO_URL", s.videoPath(),
			"EXPECT_SECONDS", strconv.FormatFloat(s.expect, 'f', -1, 64),
		).Replace(page)
		_, _ = io.WriteString(w, html)
	})
	mux.HandleFunc(s.videoPath(), func(w http.ResponseWriter, req *http.Request) {
		cw := &countingWriter{ResponseWriter: w, total: &s.sent, status: http.StatusOK}
		http.ServeFile(cw, req, s.file) // ServeFile handles range requests
		asked := req.Header.Get("Range")
		if asked == "" {
			asked = "none"
		}
		s.logf("VIDEO %s range=%s status=%d sent=%d total_sent=%d of %d",
			req.Method, asked, cw.status, cw.n, s.sent.Load(), s.size)
	})
	mux.HandleFunc("/mark", func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		body, _ := io.ReadAll(io.LimitReader(req.Body, 8192))
		s.logf("PAGE %s | video bytes sent so far: %d of %d", strings.TrimSpace(string(body)), s.sent.Load(), s.size)
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: seekcheck <file.mp4> <seconds>")
		os.Exit(2)
	}
	expect, err := strconv.ParseFloat(os.Args[2], 64)
	if err != nil || expect <= 0 {
		fmt.Fprintln(os.Stderr, "usage: seekcheck <file.mp4> <seconds>   (seconds is how long the file lasts)")
		os.Exit(2)
	}
	file, err := filepath.Abs(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	s, err := newServer(file, expect, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	const addr = "127.0.0.1:8711"
	fmt.Printf("serving %s (%d bytes)\n", file, s.size)
	fmt.Println("open http://" + addr + "/ in each browser; the page title ends in PASS or FAIL, and the result is printed here")
	if err = http.ListenAndServe(addr, s.handler()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
```

- [ ] **Step 5: Run the tests to verify they pass**

Run: `go test ./internal/tools/seekcheck/ -count=1`

Expected: `ok  	github.com/ckir/wardreel/internal/tools/seekcheck`

- [ ] **Step 6: Build, then try the recorder by hand**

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

That last line is the point of this step: an interrupt must close the file being written, not abandon it. A recorder that is killed outright (by `timeout`, by a task manager) leaves its last file without that line, so ending it that way does not test this.

- [ ] **Step 7: Commit**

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

The race detector has been run locally on Windows (see "Review record") and reported nothing. The workflow's race step is the first time it runs on Linux. A data race reported there is a real defect: fix it, do not disable the step.

---

### Task 12: Experiment — do browsers seek in the recorded files?

Spec section 6.7 requires seeking inside a segment to work in current Chrome, Firefox and Safari, and section 12 lists it as unverified. This task finds out and records the answer. It writes no product code. If the answer is "no", the fix is a design decision for the owner, not something to improvise here.

**This task has been carried out.** Its result is `docs/decisions/0001-segment-seeking.md`: the files as written seek in Chrome and Edge and do not seek in Firefox. The owner has since chosen the fix (the record's "Chosen" section). The steps below are the method that was used, kept so it can be repeated, in particular for Safari on a Mac, which has not been tested. They replace the first version of this task, which used a 180 KB file and one seek and so could not have failed (see "Review record").

Two things decide whether a result means anything:

- **The file must be large.** A browser that already holds the whole file can seek inside it without any index. Use a 60-second recording of about 30 MB, and check in the log that the browser had been sent well under the whole file when the first seek was issued.
- **Run the control first.** The control is the same recording rewritten as an ordinary MP4. If the control fails in a browser, that browser cannot play the codec, and nothing can be concluded about seeking.

Three programs are used, each in its own shell, each stopped with Ctrl+C: the test camera (port 8554), the recorder, and the page server (port 8711). Only one camera and one page server can run at a time.

**Files:**
- Create or extend: `docs/decisions/0001-segment-seeking.md`

- [ ] **Step 1: Make clips that look like a camera's video**

```bash
mkdir -p /tmp/wardreel-try && cd /tmp/wardreel-try
ffmpeg -v error -y -f lavfi -i "testsrc2=d=8:r=10:s=1920x1080" -vf "noise=alls=30:allf=t+u" -c:v libx264 -b:v 4M -maxrate 4M -bufsize 4M -g 20 -keyint_min 20 -bf 0 -x264-params scenecut=0 -pix_fmt yuv420p -bsf:v h264_metadata=aud=insert -f h264 big.h264
ffmpeg -v error -y -f lavfi -i "testsrc2=d=8:r=10:s=1920x1080" -vf "noise=alls=30:allf=t+u" -c:v libx265 -b:v 4M -maxrate 4M -bufsize 4M -x265-params keyint=20:min-keyint=20:bframes=0:scenecut=0:log-level=error -pix_fmt yuv420p -bsf:v hevc_metadata=aud=insert -f hevc big.hevc
ffprobe -v error -show_entries stream=pix_fmt,width,height -of default=nw=1:nk=1 big.h264
ffprobe -v error -show_entries stream=pix_fmt,width,height -of default=nw=1:nk=1 big.hevc
```

Expected: each clip is about 4 MB, and each `ffprobe` prints `1920`, `1080` and `yuv420p`. The noise is there so the encoder really uses 4 Mbit/s; a clean test pattern compresses to almost nothing.

- [ ] **Step 2: Record a 60-second file for each codec**

Run the next commands from the repository root. Shell A, start the camera:

```bash
go run ./internal/tools/testcam /tmp/wardreel-try/big.h264 h264
```

Expected: `camera running at rtsp://127.0.0.1:8554/stream - press Ctrl+C to stop`

Shell B, record with the default one-minute segment length:

```bash
rm -rf /tmp/wardreel-try/rec-h264
go run ./cmd/wardreel record --url rtsp://127.0.0.1:8554/stream --out /tmp/wardreel-try/rec-h264 --camera demo
```

Wait a little over a minute for the first `segment closed` line, which reads `duration=1m0s` and `bytes=` about 29 million. Press Ctrl+C in shell B, then in shell A. Copy that first file to `/tmp/wardreel-try/test-h264.mp4`.

Repeat with `big.hevc`, `h265` and `rec-h265`, giving `test-h265.mp4`.

Check each: `ffmpeg -v error -i /tmp/wardreel-try/test-h264.mp4 -f null -` must print nothing (no decode errors).

- [ ] **Step 3: Make the controls**

```bash
cd /tmp/wardreel-try
ffmpeg -v error -y -i test-h264.mp4 -c copy -movflags +faststart control-h264.mp4
ffmpeg -v error -y -i test-h265.mp4 -c copy -movflags +faststart control-h265.mp4
LC_ALL=C grep -a -o moof test-h264.mp4 | wc -l
LC_ALL=C grep -a -o moof control-h264.mp4 | wc -l
```

Expected: `30` for the recording (one fragment per 2-second keyframe group) and `0` for the control. Same pictures, same size; only the layout differs.

Optional variants, used in the recorded experiment to see whether an index alone is enough and whether the index must come first:

```bash
ffmpeg -v error -y -i test-h264.mp4 -c copy -movflags +frag_keyframe+empty_moov+default_base_moof v-mfra.mp4
ffmpeg -v error -y -i test-h264.mp4 -c copy -movflags +frag_keyframe+empty_moov+default_base_moof+global_sidx v-sidx.mp4
ffmpeg -v error -y -i test-h264.mp4 -c copy v-moovend.mp4
```

- [ ] **Step 4: Run each file in each browser, the control first**

For each file, and again for each browser, start the page server afresh, so its byte counts belong to one browser and one file. From the repository root, shell C:

```bash
go run ./internal/tools/seekcheck /tmp/wardreel-try/control-h264.mp4 60
```

Expected: `serving ... (29... bytes)` and `open http://127.0.0.1:8711/ in each browser; the page title ends in PASS or FAIL, and the result is printed here`

Open `http://127.0.0.1:8711/` in the browser, in a new private window or a new empty profile so nothing from an earlier run is reused. Within about 100 seconds the page title becomes `seekcheck: PASS` or `seekcheck: FAIL`, and shell C prints a line beginning `PAGE result:`. Press Ctrl+C in shell C and keep its output.

The page seeks to 31.2, 6.6, 52.2 and 16.2 seconds, in that order, and allows 20 seconds for each. These are fixed times taken from the file's real length, not from the length the browser reports.

Do this for `control-h264.mp4` then `test-h264.mp4`, then the two H.265 files, in every browser available. Safari runs only on macOS; if there is no Mac, record Safari as not tested.

- [ ] **Step 5: Read each log**

From each run's output take:

- the `PAGE metadata:` line: the length the browser reported before any seek;
- the number of `VIDEO` lines above it: requests the browser completed before it reported a length;
- on the `PAGE seek 1:` line, `video bytes sent so far: N of SIZE`: how much had been sent when the first seek was issued. **If N is close to SIZE, the run proves nothing: the browser had the whole file.** Record it as inconclusive;
- each `PAGE seeked` line: where the seek landed and how long it took;
- the `PAGE result:` line.

A `media error` in the control means the browser cannot play that codec: record "not supported by this browser", which is different from "plays but cannot seek", and draw no conclusion about seeking for that codec.

- [ ] **Step 6: Write the result into `docs/decisions/0001-segment-seeking.md`**

The record already exists; follow its structure. For a browser not yet in it, add one row per file to the "Results" tables, with the same columns, remove the browser from "Not tested", and state its version. Do not record a result for a browser you did not run, and say that the seeks were scripted unless a person also dragged the seek bar.

Set the status by this rule:

- **"Accepted"** only if seeking works in Chrome, Firefox and Safari for the layout wardreel writes.
- **"Open - owner decision needed"** if it fails in any of them. The recorder or the player must change, and that is a design decision for the owner.

- [ ] **Step 7: Commit**

```bash
git add docs/decisions/0001-segment-seeking.md && git commit -m "Record browser seeking experiment"
```

- [ ] **Step 8: Unless the status is "Accepted", stop and ask**

Report the results to the owner. While the status is "Open", plan 2 must not be written, because the answer may change the segment file format.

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
MPEG-4 Audio (AAC), Opus, LPCM, AC-3, E-AC-3, FLAC and MPEG-1 Audio
(`internal/mp4/codec_info.go`). There is no type for G.711 (PCMA or PCMU).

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
ok  	github.com/ckir/wardreel/internal/tools/seekcheck
?   	github.com/ckir/wardreel/internal/tools/testcam	[no test files]
```

If a C compiler is installed (see `.claude/recommended-tools.json`), also run the suite under the race detector: `CGO_ENABLED=1 go test -race ./... -count=1`. Expected: every package `ok` and no `WARNING: DATA RACE`.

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
- **Anything on Linux or macOS.** First exercised by Task 11's workflow. (The race detector has been run on Windows; see "Review record".)
- **Shutdown on an interrupt, as an automated test.** The tests stop the recorder by ending its context. That a real console interrupt reaches that path and closes the file was checked by hand (see "Review record"), not by a test. Plan 5.

- [ ] **Step 5: Report**

Report to the owner: the output of Step 1; the decision status of Task 12; whether Task 11 Step 4 (push and CI) was done; and the six items above that have no automated test yet.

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

### During execution (2026-11-29)

Tasks 1 to 11 were carried out one at a time by subagents working from this plan's text. Each result was compared byte for byte with the prototype the code blocks came from, and the tests were run again independently. Tasks 12 to 14 were carried out by the driver. What changed or was learned on the way:

- **The race detector was run.** A C compiler turned out to be installed already. `CGO_ENABLED=1 go test -race ./... -count=1` on the repository after Task 9: 60 tests passed, none skipped, no data race reported. `gcc` is now listed in `.claude/recommended-tools.json`.
- **Shutdown on a real interrupt was checked.** The recorder built from the repository was sent a console break event, which the Go runtime delivers through the same handler and as the same signal as Ctrl+C. It exited within a tenth of a second with exit code 0 and logged `segment closed` for every file, including the partial last one. An earlier hand run that had been ended by killing the process showed one closed line fewer than files, which is why this was checked.
- **Task 5's dispatch carried a wrong expectation**, added by the driver and not in this plan: that `mediacommon` would be a direct dependency at that point. Nothing imports it until Task 6. The subagent stopped and reported instead of adapting; `go.mod` was correct as `go mod tidy` left it.
- **`seekcheck` and Task 12 were redone**, on the advice of a second reviewer, because as first written the experiment could not fail. A 180 KB file is held whole by the browser, which can then seek without any index, and the single seek was aimed at the middle of whatever length the browser reported. The tool was rewritten test-first: it serves the video at an address that is new on every start, seeks to four fixed times taken from the file's real length, allows 20 seconds for each, and logs every request and how much video had been sent before each seek. The test files became 60-second, 29 MB recordings, and the control became the same recording rewritten as an ordinary MP4.
- **The experiment's answer is that the files as written do not meet spec section 6.7.** They seek in Chrome and Edge and not in Firefox; an index added to the fragmented file does not change that; an ordinary MP4 seeks in all three. H.265 could not be played by any browser on the test machine, and Safari was not tested. The figures are in `docs/decisions/0001-segment-seeking.md`. The choice of fix was the owner's.
- **The fix was chosen on 2026-11-30.** A segment stays fragmented while it is written, with a slot reserved in front of its first index, and is turned into an ordinary MP4 in place when it closes, by three small writes; it is rewritten whole only if the index does not fit the slot. The layout was measured in Chrome, Edge and Firefox, with and without B-frames, on files assembled by a throwaway program, and its wording was agreed with a second reviewer over two rounds. The full text and what it does not claim are in the "Chosen" section of `docs/decisions/0001-segment-seeking.md`. No recorder code does this yet.
- **`seekcheck` passed a file it should have failed.** A file with an empty keyframe table was reported as a pass in all three browsers: Chrome and Edge took 8 to 12 seconds a seek, decoding from the start, and Firefox reported seeks done in 16 ms with 8% of the file sent. A pass from the tool means the browser reported the seek done at the right time, no more. Every pass in the record was checked again against the byte counts. The tool is to be strengthened in plan 2 before it is used to accept files the recorder writes.
- **No test sends B-frames through ingest and the recorder.** `rtsptest` stamps packets in decode order, so it cannot play a B-frame clip correctly. The spec promises that B-frame display offsets are preserved, and no test checks it: every test clip has display time equal to decode time.
- **A final review of the code changed it (2026-11-30).** A code review and the first round of the closing review by a second reviewer were each checked by running what they claimed. Fixed, each with a test that fails without the fix: when the file due to end could not be closed, the group that should have started the next file was dropped (`segment.Writer.WriteGOP`); a next keyframe a whole file's length ahead, from a camera clock that jumped, made the last picture of a file last that long; a step between two pictures of 28 hours or more made a file's duration negative; a picture with no data was written as an empty sample; a camera named after a Windows device (`nul` fails on Windows 11; `con`, `aux`, `com1` did not when tried) was accepted. Tests added for behaviour that had none: the times and keyframe flags inside the fragments, a camera clock that runs fast, a next keyframe that is not later than the last picture, removal of a fragment that was only partly written, and exit code 0 when told to stop. The code blocks of Tasks 7, 8 and 9 in this plan show the code after these changes. Three claims were measured and found false and changed nothing.
- **The second round of the closing review changed it again (2026-11-30).** It found the bound chosen for clock jumps in the first round to be the wrong quantity: tied to the length of a file, it refused a stream of one picture a second when files were one second long, and overflowed for very long files. By the owner's decision the bound is now a fixed minute between two pictures (`segment.MaxStep`). A smaller jump inside a group is not caught: it shows as one long picture, and the drift check starts a new file at the next group; comparing each step with the arrival time is left to plan 2, to be tuned against a real camera. Also changed: a segment's report now carries the error that damaged it (`segment.Info.Err`), and an empty file that cannot be deleted is reported; a group that starts before the previous one has ended starts a new file; the conversion from clock ticks no longer overflows on long spans; `main` reads its flags in a function of its own so that they are tested. Tests added for the damaged flag when a fragment cannot be removed, a lone picture, a camera name of 65 valid characters, and the flags. The code blocks of Tasks 7, 8 and 9 show the code after these changes.
- **The third round (2026-11-30)** found no fault in how video is written and several in what an operator is told. The log now says "receiving video" when a session's first picture arrives and "no video received" when a camera was never reached, where it used to say "stream ended" for both; a damaged segment's line carries its duration, size and cause. A file left behind because its parameter sets could not be used and it could not be deleted again is reported. Tests added for file names in UTC whatever the clock's zone, the default settings, dating a file by arrival time, a failed reposition after a failed write, and these log lines.
- **An audit of the tests followed the closing review (2026-11-30).** A second reviewer named twelve ways of breaking the code that the tests would not notice; each was tried, and all twelve were real. Seven were closed with tests alone, each of which fails when the code is broken in that way: the limit on the distance to the next keyframe at exactly one minute; the buffer's byte cap leaving exactly one closed group; every parameter set counting when two sets are compared, and when a set is checked for completeness; camera names of 64 characters and with `-` and `_`; empty units and units without a picture from the network; the wait before reconnecting growing inside `record.Run`; and the command logging each file it closes. Fragment sequence numbers are now checked too. Five need the test camera to do things it cannot do yet and are listed under plan 2.
- **Continuous integration passed on the first push.** Run 46297335561 on GitHub: Linux, Windows and macOS with Go 1.26.0, 66 tests passed and none skipped on each, and the race detector ran on Linux over 9 packages.
- **Firefox updated itself** from 151.0.2 to 161.0 while the experiment was running. The record's final figures are from 161.0; an earlier round on 151.0.2 gave the same outcome.

### Stand-downs

- REJECTED (round 2): "calling the client's `Close` from the cancellation hook, the watchdog and the deferred call at once is unsafe". In `gortsplib` v5.7.0, `client.go` lines 808 to 811, `Close` is `c.ctxCancel()` followed by `<-c.done`: cancelling twice is harmless and any number of callers may wait on a closed channel.
- UNVERIFIED-ACCEPTED, accepted by the owner on 2026-11-29: streams that alternate between several picture parameter sets inside a keyframe group are not supported (see "What this plan covers, and what it leaves"). The container holds one. Whether any camera the owner cares about does this is not known.

---

## Later plans

These are outlines, not plans. Each is written at line level only when the code it builds on exists in the repository, after the plan before it has been executed.

- **Plan 2, persistence.** SQLite schema and migrations, data-folder lock, configuration store, segment index, storage marker, crash recovery of open segments, `reindex`, `reset-admin`, several cameras from configuration. Audio recording (decision 0002). The segment format chosen in decision 0001: the reserved slot, the recorder's own index, finalising in place, the rewrite when the index does not fit, the `unfinalised` state, and recovery by file layout, with a test that a repaired file has the same index as one closed normally and a test of what each interrupted write leaves behind. Before any of it is accepted: `seekcheck` made to check the picture actually presented and how long a seek takes, and `rtsptest` made able to play B-frames so that they are tested through ingest. Spec section 6 was amended for the chosen format on 2026-11-30 (section 6.8). Also for this plan: when the last group cannot be written as the recorder stops, `record.Run` logs the failure and still returns as for a clean stop, because the helper that writes a group drops the error of the close that follows (`internal/record/record.go`, `write`); the writer loop is rebuilt for finalising in this plan and must return that error. A jump of the camera's clock inside a keyframe group that is shorter than a minute is written as one long picture; detect it by comparing the step in camera time with the step in arrival time, with a tolerance measured on a real camera (network bursts delay healthy video too). Tests the audit of plan 1 found missing and that need `rtsptest` extended first: a stream that offers no H.264 or H.265 video (`ingest.ErrNoVideo`); a decode-time error in mid-stream, the count of discarded pictures and the wait for the next keyframe (`ingest.go`, `OnDrop`); a keyframe that arrives before the parameter sets are complete; a session over UDP (`--udp` today only leaves the transport to the library's choice, and nothing runs it); and, in `record.Run`, a write that fails while recording (the file must be closed and the failure logged). Breaking the code in each of these ways leaves all tests passing today.
- **Plan 3, motion, fallback and retention.** `framesource` with the FFmpeg child, motion maths and zones, motion-mode recording with pre-trigger, fallback recording, the six-step retention task. Measures motion CPU cost and lag.
- **Plan 4, live view, API and web UI.** WebRTC live view, administrator account and sessions, the `/api/v1` routes, the embedded pages.
- **Plan 5, faults and coverage.** The remaining fault tests of spec section 9, browser tests, and the complete rule-to-test table of spec section 10.
