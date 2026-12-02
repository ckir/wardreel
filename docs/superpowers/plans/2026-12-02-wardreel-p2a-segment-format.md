# wardreel Plan 2a: Segment Format — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Every segment the recorder closes becomes an ordinary MP4 that browsers seek in, and any segment file can be classified and repaired from its contents alone, as spec section 6.8 describes.

**Architecture:** The segment writer keeps the fragmented layout while writing, with a slot reserved in front of the first index, and keeps its own record of what it wrote. When a file closes, `record` hands it to a one-at-a-time finaliser off the recording path, which builds an ordinary `moov` from the record and writes it into the slot in three synced writes, or rewrites the file when the index does not fit. A classifier reads any segment file by a strict grammar of the boxes the recorder writes and decides, by content and never by length limits, whether to delete, cut, finalise again or keep it. The test tools are made able to prove all this: clips whose pictures carry their own number, a test server that sends B-frames with their presentation times, and a seek test that checks the picture a browser shows.

**Tech Stack:** Go 1.26 or newer, `github.com/bluenviron/gortsplib/v5` v5.7.0, `github.com/bluenviron/mediacommon/v2` v2.10.0 (MIT), and two dependencies that become direct in this plan: `github.com/abema/go-mp4` v1.7.4 (MIT, tests only: a third-party MP4 parser used as an oracle) and `golang.org/x/sys` v0.50.0 (BSD-3-Clause, free disc space). FFmpeg and ffprobe for tests. Chrome, Edge and Firefox on Windows for Task 10.

**Spec:** `docs/superpowers/specs/2026-11-29-wardreel-core-engine-design.md` at commit `549aeb4`, sections 6.7, 6.8, 9 and 10. Plan 1 is `docs/superpowers/plans/2026-11-29-wardreel-p1-media-proof.md`. This plan is the first of three that replace plan 1's "Plan 2" outline; see "Later plans" at the end.

---

## Read this first

**Every code block in this plan was built and run.** The code was prototyped outside the repository, on a copy of commit `14aab75` (the code is the same at `549aeb4`, which changed only the spec). Before this plan was written the tasks were replayed in order onto a clean export of `549aeb4`: after each task's tests were added the build failed with the errors this plan lists, after its code was added `go build`, `go vet` and the task's tests passed, and after Task 9 the whole suite passed and the tree was byte for byte the prototype. Windows 11, Go 1.27.4, FFmpeg 8.0.1.

**Stop and report instead of adapting** in these cases:

- `STATE_MISMATCH`: the repository is not in the state a task describes (for example a file this plan creates already exists, or `git log -1` is not the commit named in Task 1).
- A library call does not exist or has a different signature. Report `[plan] -> [reality]` and stop.
- A test fails after you have typed the code exactly. The tests are the oracle: do not edit a test to make it pass.
- Making the code compile would change the shape, type or encoding of any value in the code given (a byte layout, a box size, a field type, a constant). Report `[plan] -> [yours] because <reason>`. File layouts here are a format other programs read.

**Prerequisites.** Check before Task 1:

```bash
go version      # go1.26 or newer
ffmpeg -hide_banner -encoders | grep -cE '^ \S+ libx26[45] '   # 2: libx264 and libx265 are both built in
ffprobe -version
git log -1 --format=%h   # 549aeb4
git status --short       # nothing
```

On Windows, Go installs to `C:\Program Files\Go\bin`; in Git Bash run `export PATH="/c/Program Files/Go/bin:$PATH"` if `go` is not found.

**Commands** are written for Git Bash on Windows and work unchanged on Linux and macOS, except Task 10, which drives Windows browsers. Run them from the repository root.

**"Expected: the build fails with ..."** lists what the compiler reported when the task's tests were added before its code. Go stops after ten errors and `go vet` after the first, so you may see only some of them. Any error from the list is the expected failure; an error of another kind is not.

**Whole files.** Every file a task creates or replaces is given whole. A replaced file is replaced entirely: copy the block over the old file, do not merge. Each file is given exactly once, in the task where it reaches its final form.

**Tests that need FFmpeg skip themselves** when `ffmpeg` or `ffprobe` is not on `PATH`. A skipped test is not a passed test.

**Commits.** One commit per task, on `main`, with the message given, ending with the attribution line the executing session is told to use. Do not push: pushing is the owner's decision (Task 11).

**Facts that shaped this code** (each was measured, not assumed):

- `mediacommon` v2.10.0 sets an fMP4 sample's sync flag itself from its own keyframe test (`IsNonSyncSample = !IsRandomAccess`). That test also accepts an H.264 recovery-point SEI and does not accept an H.265 BLA picture, which differs from spec 6.8. The recorder therefore decides keyframes by one rule of its own, `media.IsKeyframe` (H.264: IDR; H.265: IDR, CRA or BLA), used by ingest, the test server and recovery alike.
- A raw Annex-B stream has no presentation times: `ffprobe` reports `N/A`, and muxing it again gives presentation time equal to decode time. A clip with B-frames is therefore encoded straight to MP4 with `-video_track_timescale 90000`, cut to Annex-B with `-bsf h264_mp4toannexb` (the access units stay in the same order), and the presentation times are read from the MP4's packets with `ffprobe -show_entries packet=pts,dts`. A packet line from `ffprobe` may end with a comma.
- `mediacommon`'s `fmp4.Init` leaves the creation and modification times in `mvhd`, `tkhd` and `mdhd` at 0, and writes the open file's `ftyp` with minor version 1. Spec 6.8 keeps minor version 1 in the finished file.
- `gortsplib`'s decode-time extractor gives the first picture of a session decode time equal to its presentation time, so the first segment of a B-frame camera session has a squeezed lead (one sample of 90 ticks, then one of 8910) and no edit list. FFmpeg and Firefox seek in such a file correctly; Chrome, Edge and Opera show one picture late at one group boundary. Later segments of the same session have the normal lead and pass in all four. This is left to plan 2b (see "What this plan leaves").
- In a browser on the same machine, Firefox fetches a whole file with one `bytes=0-` request, so a seek can pass without using the index at all. `seekcheck` therefore sends video no faster than 2 MB/s, which forces a browser to ask for the part of the file it seeks to. Chrome and Edge, and Firefox unless told otherwise, slow down a window they believe hidden; Task 10's runner starts each browser with the settings that stop this.
- An index with an empty keyframe table made Chrome and Edge take 7,959 ms or more for one seek of a 60-second 1080p file, decoding from the start, and made Firefox report seeks done in 16 ms although the picture it showed carried no readable number. Seeks in correct files took at most 2,424 ms. `seekcheck` fails a seek over 5,000 ms and fails a seek that shows the wrong picture, and it was shown to fail both negative controls in every browser before it was used to accept anything.
- No browser on the test machine (Chrome, Edge, Firefox, Opera) plays H.265 in MP4: media error 4, or 3 in Firefox. Seeking in H.265 files stays unmeasured, as spec section 12 says.

## What this plan covers, and what it leaves

Covered from spec section 6.8 and the segment-format items of section 10:

| Spec rule | Test(s) | Task |
|---|---|---|
| One keyframe rule for the recorder and recovery (H.264 IDR; H.265 IDR, CRA, BLA) | `TestIsKeyframeFollowsTheSpecRule`, `TestIsKeyframeSkipsEmptyUnits`, `TestNALUType` | 1 |
| While open: `ftyp`, slot of size `S`, 16-byte `free`, `moov` with `mvex`, fragments; slot written as zeros | `TestOpenFileReservesTheSlot` | 6 |
| `S`: default, range 64 KiB to 16 MiB, rounding to 4 KiB and to a multiple of 16 with `F` | `TestDefaultSlot`, `TestSlotOutsideItsRangeIsRefused` | 6 |
| Final index from the recorder's own record: chunks, `stco`/`co64`, `stss` always, `ctts` v0 shifted, `elst`, late track and gap, zero times, same index every time | `TestIndexPlacesALateTrackAndCarriesItsGap`, `TestIndexShiftsNegativeOffsets`, `TestIndexUsesCo64AboveFourGiB`, `TestIndexIsTheSameEveryTime`, `TestIndexRefusesVideoWithoutAKeyframe` | 6 |
| Three synced writes; `M == S` or `M <= S - 8`; finished `ftyp` (brands, minor version 1); repeatable | `TestFinaliseInPlace`, `TestFinaliseTwiceChangesNothing`, `TestIndexFitsTheSlotExactlyOrWithRoomForAFreeHeader`, `TestFinaliseLeavesTheFileWhenTheIndexDoesNotFit`, `TestFinaliseRefusesAFileOfAnotherSize` | 6 |
| Rewrite when the index does not fit: `.tmp`, sync, rename, free space checked first, cancellable, temporary file removed on error; a try that fails for lack of space succeeds later; a rewrite stopped part-way leaves the original as it was (a crash during a rewrite leaves a `.tmp` beside it, which plan 2c deletes at start-up) | `TestRewriteWhenTheIndexDoesNotFit`, `TestRewriteNeedsFreeSpace`, `TestCancelledRewriteLeavesTheFileAsItWas` | 7 |
| A rewritten file, also one in which every picture is a keyframe, is classified as closed | `TestRewrittenFileIsClosed` | 8 |
| Rule 1, finished; lookalikes are not | `TestFinishedFileIsClosed`, `TestFinishedLookalikesAreDamaged` | 8 |
| Rule 2, creation stub: every cut of the head; content, not length | `TestCreationStubs`, `TestEveryCutOfTheHeadIsAStub`, `TestHugeFirstMoovSizeIsNotAStub`, `TestUngrammaticalFirstMoovAloneIsNotDeleted`, `TestHeadFollowedByZerosAlone` | 8 |
| Rule 3, open layout: rebuild equals the normal index; cut-short fragment removed, and only it; zero tail removed; zeros at the end of an `mdat` kept; zeros in place of a fragment are damage; partial headers; index built before any cut; no complete fragment means deleted | `TestOpenFileIsRebuiltToTheNormalIndex`, `TestFragmentCutShortIsRemoved`, `TestEveryCutOfAFragmentRemovesOnlyThatFragment`, `TestCutHeaderThatBeginsNoAllowedBoxIsDamage`, `TestZeroTailIsRemoved`, `TestZerosAtTheEndOfAnMdatAreKept`, `TestZerosInPlaceOfAFragmentAreDamage`, `TestIndexIsBuiltBeforeTheCut`, `TestRepairActsOnEachClass` | 8 |
| Rule 4, interrupted finalising: a crash before, during and after each write; the `mvhd` guard and the 16-byte box guard; a finished file with a damaged index area restored exactly | `TestEveryCrashPointDuringFinalisingIsRecovered`, `TestRuleFourGuards`, `TestDamagedFinalIndexIsRestored` | 8 |
| Rule 5, damaged, never modified: damage in the middle; a plain fragmented file as plan 1 wrote; one changed size field anywhere, in a file short enough that a length limit would not have protected it | `TestDamageInTheMiddleIsKept`, `TestPlainFragmentedFileIsDamaged`, `TestOneChangedSizeFieldIsDamage`, `TestGrownMoofInASmallFileIsDamage`, `TestGrownMoofWithMuchAfterItIsDamage` | 8 |
| The grammar of the boxes recovery reads, including cut headers | `TestGrammar`, `TestHeaderBegins`, `TestCutHeadHeaderMustBeginTheRecordersHeader` | 8 |
| Keyframe flag that disagrees with its picture: the picture decides, counted | `TestKeyframeFlagThatDisagreesWithThePicture` | 8 |
| A read error is not a classification (the file is left, "not yet classified") | `TestReadErrorIsNotAClassification` | 8 |
| The rule that applied is reported (for the log of deletions and cuts) | `TestClassificationNamesItsRule`, `ExampleClassification` | 8 |
| An index with audio rebuilt from the file | `TestFileWithAudioIsRebuilt` | 8 |
| A repaired file has the same index, byte for byte, as one closed normally, for real H.264 and H.265 video with B-frames | `TestRebuiltIndexEqualsTheNormalOneForRealVideo` | 8 |
| Finalising off the recording path, one at a time; queue of twice the cameras, overflow becomes unfinalised; damaged segments not finalised; a failed try leaves the segment unfinalised; 10-second shutdown limit leaves the rest open | `TestFinalisedSegmentIsReportedClosed`, `TestOverflowingTheQueueLeavesSegmentsUnfinalised`, `TestDamagedSegmentIsNotFinalised`, `TestFailedTryLeavesTheSegmentUnfinalised`, `TestShutdownLimitLeavesUnfinishedSegmentsOpen` | 9 |
| `record.Run` returns a write that failed at the end, not one recovered from (plan 1's carried item) | `TestRunReportsAWriteThatFailsAtTheEnd`, `TestRunRecoversFromAWriteThatFailsMidRun` | 9 |
| B-frames carried from the camera through to the finished file, shown in the right order and starting at time 0 | `TestBFramesReachTheFinishedFile` | 9 |
| Seeking in a finished file of the default length, too large to hold whole, checking the picture shown and the seek time | Task 10 (browser run, not automated) | 10 |

What this plan leaves, and where it goes:

- **Plan 2b:** the five `rtsptest` abilities and the tests plan 1's audit found missing (no H.264/H.265 video, a decode-time error mid-stream, a keyframe before complete parameter sets, a session over UDP, a write that fails inside `record.Run` at the writer); calibration against the real camera (clock jumps inside a group, default slot size); audio from end to end; the B-frame session-start segment that Chromium-family browsers show one picture late (above).
- **Plan 2c:** the database and everything that holds a segment's state across runs: rows, the storage marker, the recovery list and queue at start-up, retries of unfinalised segments, deletion of `.tmp` files at start-up, `reindex`, `reset-admin`, the lock, several cameras. This plan builds `segment.Classify` and `segment.Repair` and tests them on files; nothing calls them at start-up yet. **There is no user-facing repair in this plan:** a file left open by a crash stays in the open layout until plan 2c.
- **Section 10 items that need later plans:** a fallback segment waiting to be finalised when the free-space floor is reached (plan 3); a file finalised or rewritten between two range requests of one playback (plan 4); storage that disappears while segments wait (plan 2c).
- **Files written by plan 1's recorder** are plain fragmented files with no slot. By rule 5 they classify as `damaged`: kept, never modified, and in later plans not offered for playback. Nothing converts them.
- **The `record` command's log** says "segment closed" for every file once its state is settled, whatever that state is; a file that could not be finalised, or was left open at the shutdown limit, has a warning line of its own just before. The state is not yet a field of that line.
- **Open questions for the plan review** (behaviour is pinned by tests, the spec's wording is not exact): (1) a head followed by 1 to 3 zero bytes is a creation stub and is deleted, by 4 or more zero bytes `damaged` and kept (`TestHeadFollowedByZerosAlone`); (2) the grammar requires the one sample description in `stsd` to fill the `stsd`, which is stricter than the spec's "holds one sample description".

## File structure

| File | Responsibility |
|---|---|
| `internal/media/keyframe.go` | `NALUType` and `IsKeyframe`: the one keyframe rule |
| `internal/testclip/coded.go` | Test clips whose pictures carry their number; reading the numbers back with FFmpeg |
| `internal/rtsptest/server.go` | Test server, now also sending each access unit at its own presentation time |
| `internal/tools/testcam/main.go` | Manual tool: an MP4 played as a camera, with its presentation times |
| `internal/tools/seekcheck/main.go` | Seek test: picture shown, seek ceiling, first number, rate cap |
| `internal/tools/seekcheck/matrix.ps1` | Windows runner: each file in each browser, one at a time, throwaway profiles |
| `internal/tools/mkneg/main.go` | Negative controls for the seek test: empty keyframe table, edit list two pictures late |
| `internal/segment/box.go` | Reading and writing box headers |
| `internal/segment/record.go` | `Record`, `Track`, `Run`, `Sample`: what the writer wrote, kept in memory |
| `internal/segment/writer.go` | Open layout with the slot; keeps the record; `State` and `Info.Record` |
| `internal/segment/index.go` | `BuildIndex`: the final `moov` from a record |
| `internal/segment/finalise.go` | `Finalise`: the three synced writes |
| `internal/segment/rewrite.go` | `Rewrite`, `FinaliseOrRewrite`, free-space check |
| `internal/segment/freespace_unix.go`, `freespace_windows.go` | `DiskFree` |
| `internal/segment/frag.go` | The recorder's own reader of `moof`/`traf`/`trun` |
| `internal/segment/grammar.go` | The grammar of the boxes recovery accepts |
| `internal/segment/classify.go` | `Classify`: rules 1 and 5, and the order of the rules |
| `internal/segment/recover.go` | Rules 2 to 4, rebuilding the record, `Repair` |
| `internal/record/finalise.go` | The one-at-a-time finaliser with its queue and shutdown limit |
| `internal/record/record.go` | Wires the finaliser in; `Run`'s return contract |

---

### Task 1: One keyframe rule

The recorder, the test server and (from Task 8) recovery must agree on what a keyframe is, and `mediacommon`'s own test is not the spec's rule. This task adds `media.IsKeyframe` and makes ingest use it.

**Files:**
- Create: `internal/media/keyframe.go`, `internal/media/keyframe_test.go`
- Replace: `internal/ingest/ingest.go`

- [ ] **Step 1: Write the tests**

`internal/media/keyframe_test.go`:

```go
package media

import "testing"

// nal makes a NAL unit whose header carries the given type.
func nal(codec Codec, typ byte) []byte {
	if codec == H265 {
		return []byte{typ << 1, 1, 0xAA}
	}
	return []byte{0x60 | typ, 0xAA}
}

// The rule of spec section 6.8: an H.264 picture is a keyframe if it is an
// IDR picture; an H.265 picture if it is an IDR, CRA or BLA picture. The
// recorder, ingest and recovery must all apply this one rule, or a rebuilt
// index differs from the one written at close.
func TestIsKeyframeFollowsTheSpecRule(t *testing.T) {
	cases := []struct {
		name  string
		codec Codec
		types []byte
		want  bool
	}{
		{"H.264 IDR slice", H264, []byte{5}, true},
		{"H.264 IDR after SPS, PPS and SEI", H264, []byte{7, 8, 6, 5}, true},
		{"H.264 non-IDR slice", H264, []byte{1}, false},
		// A recovery-point SEI makes mediacommon's IsRandomAccess say yes;
		// the spec counts only IDR pictures.
		{"H.264 non-IDR slice after an SEI", H264, []byte{6, 1}, false},
		{"H.264 parameter sets only", H264, []byte{7, 8}, false},
		{"H.265 BLA_W_LP", H265, []byte{16}, true},
		{"H.265 BLA_W_RADL", H265, []byte{17}, true},
		{"H.265 BLA_N_LP", H265, []byte{18}, true},
		{"H.265 IDR_W_RADL", H265, []byte{19}, true},
		{"H.265 IDR_N_LP", H265, []byte{20}, true},
		{"H.265 CRA", H265, []byte{21}, true},
		{"H.265 reserved IRAP 22", H265, []byte{22}, false},
		{"H.265 trailing picture", H265, []byte{1}, false},
		{"H.265 RASL picture", H265, []byte{8}, false},
		{"H.265 parameter sets then CRA", H265, []byte{32, 33, 34, 21}, true},
		{"H.265 parameter sets only", H265, []byte{32, 33, 34}, false},
	}
	for _, c := range cases {
		au := make([][]byte, len(c.types))
		for i, typ := range c.types {
			au[i] = nal(c.codec, typ)
		}
		if got := IsKeyframe(c.codec, au); got != c.want {
			t.Errorf("%s: IsKeyframe = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestIsKeyframeSkipsEmptyUnits(t *testing.T) {
	if IsKeyframe(H264, [][]byte{{}, nal(H264, 5)}) != true {
		t.Fatal("an empty NAL unit before the IDR slice hid it")
	}
	if IsKeyframe(H264, [][]byte{{}}) {
		t.Fatal("an empty NAL unit counted as a keyframe")
	}
}

func TestNALUType(t *testing.T) {
	if got := NALUType(H264, []byte{0x65}); got != 5 {
		t.Errorf("H.264 0x65: type %d, want 5", got)
	}
	if got := NALUType(H265, []byte{0x2A, 0x01}); got != 21 {
		t.Errorf("H.265 0x2A: type %d, want 21", got)
	}
}
```

- [ ] **Step 2: Run them and see the build fail**

```bash
go vet ./internal/media/
```

Expected: the build fails with `undefined: IsKeyframe`, `undefined: NALUType`.

- [ ] **Step 3: Write the code**

`internal/media/keyframe.go`:

```go
package media

// NALUType returns the type of a NAL unit for the codec. The unit must not be
// empty.
func NALUType(codec Codec, n []byte) byte {
	if codec == H265 {
		return (n[0] >> 1) & 0x3f
	}
	return n[0] & 0x1f
}

// IsKeyframe reports whether an access unit is a keyframe: for H.264 a unit
// holding an IDR slice (NAL unit type 5), for H.265 one holding a BLA, IDR or
// CRA slice (types 16 to 21). This is the one rule the recorder, ingest and
// recovery all apply (spec section 6.8). It is stricter than mediacommon's
// IsRandomAccess, which also accepts an H.264 picture after a recovery-point
// SEI and does not accept H.265 BLA pictures.
func IsKeyframe(codec Codec, au [][]byte) bool {
	for _, n := range au {
		if len(n) == 0 {
			continue
		}
		t := NALUType(codec, n)
		if codec == H265 {
			if t >= 16 && t <= 21 {
				return true
			}
		} else if t == 5 {
			return true
		}
	}
	return false
}
```

Replace `internal/ingest/ingest.go` with:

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
	)
	var f264 *format.H264
	var f265 *format.H265
	medi := desc.FindFormat(&f264)
	if medi != nil {
		forma = f264
		dec, err = f264.CreateDecoder()
		dts = h264.NewDTSExtractor()
		sps, pps := f264.SafeParams()
		params = media.Params{Codec: media.H264, SPS: sps, PPS: pps}
	} else if medi = desc.FindFormat(&f265); medi != nil {
		forma = f265
		dec, err = f265.CreateDecoder()
		dts = h265.NewDTSExtractor()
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
		key := picture && media.IsKeyframe(params.Codec, au)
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

// hasPicture reports whether an access unit contains coded picture data.
func hasPicture(au [][]byte, codec media.Codec) bool {
	for _, n := range au {
		if len(n) == 0 {
			continue
		}
		t := media.NALUType(codec, n)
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
		if len(n) > 0 && media.NALUType(p.Codec, n) == spsType {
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
		t := media.NALUType(p.Codec, n)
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

- [ ] **Step 4: Run the tests**

```bash
go build ./... && go vet ./... && test -z "$(gofmt -l .)"
go test ./internal/media/ ./internal/ingest/ ./internal/rtsptest/ -count=1
```

Expected:

```
ok  	github.com/ckir/wardreel/internal/media
ok  	github.com/ckir/wardreel/internal/ingest
ok  	github.com/ckir/wardreel/internal/rtsptest
```

- [ ] **Step 5: Commit**

```bash
git add internal/media/keyframe.go internal/media/keyframe_test.go internal/ingest/ingest.go
git commit -m "Decide keyframes by one shared rule"
```

---

### Task 2: Test clips whose pictures carry their number

A seek test, and a test that B-frames arrive in the right order, both need to know which picture they are looking at. Every picture of a coded clip carries its number in a strip across the top ninth: 16 cells, cell 0 always white, cell 15 always black, cells 1 to 14 the bits of the number, lowest first. FFmpeg reads the numbers back.

**Files:**
- Create: `internal/testclip/coded.go`, `internal/testclip/coded_test.go`

- [ ] **Step 1: Write the tests**

`internal/testclip/coded_test.go`:

```go
package testclip

import (
	"path/filepath"
	"testing"

	"github.com/ckir/wardreel/internal/media"
)

func checkCoded(t *testing.T, codec media.Codec, bframes int) {
	t.Helper()
	c := MakeCoded(t, codec, CodedOptions{Seconds: 2, BFrames: bframes})
	const want = 20
	nums := Numbers(t, filepath.Join(filepath.Dir(c.Path), "clip.mp4"))
	if len(nums) != want {
		t.Fatalf("pictures = %d, want %d", len(nums), want)
	}
	for i, n := range nums {
		if n != i {
			t.Fatalf("picture %d carries number %d; numbers = %v", i, n, nums)
		}
	}
	if len(c.Times) != want {
		t.Fatalf("times = %d, want one per access unit (%d)", len(c.Times), want)
	}
	reordered := false
	for _, x := range c.Times {
		if x.PTS != x.DTS {
			reordered = true
		}
	}
	if reordered != (bframes > 0) {
		t.Errorf("PTS differs from DTS somewhere = %v with %d B-frames; times = %v", reordered, bframes, c.Times)
	}
}

func TestCodedClipWithoutBFramesIsNumberedFromZero(t *testing.T)  { checkCoded(t, media.H264, 0) }
func TestCodedH264ClipWithBFramesIsNumberedFromZero(t *testing.T) { checkCoded(t, media.H264, 2) }
func TestCodedH265ClipWithBFramesIsNumberedFromZero(t *testing.T) { checkCoded(t, media.H265, 2) }
```

- [ ] **Step 2: Run them and see the build fail**

```bash
go vet ./internal/testclip/
```

Expected: the build fails with `undefined: MakeCoded`, `undefined: CodedOptions`, `undefined: Numbers`.

- [ ] **Step 3: Write the code**

`internal/testclip/coded.go`:

```go
package testclip

import (
	"bytes"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ckir/wardreel/internal/media"
)

// AUTime is the presentation and decode time of one access unit, in 90 kHz ticks.
type AUTime struct{ PTS, DTS int64 }

// Coded is a clip whose pictures carry their own number, so a test can tell
// which pictures a recording holds and in what order.
type Coded struct {
	Path  string   // Annex-B file, an access unit delimiter before every picture; numbered from 0
	MP4   string   // the MP4 the Annex-B file was cut from, as FFmpeg wrote it
	Times []AUTime // one per access unit, in decode order, as ffprobe lists the MP4's packets
}

// CodedOptions describe the clip. A zero field takes its default.
type CodedOptions struct {
	Seconds, FPS, Width, Height, GOP, BFrames int // defaults 4 s, 10 fps, 320x180, GOP 10, no B-frames
}

// codeStrip draws the picture number into the top ninth of every picture:
// 16 equal cells, the first always white, the last always black, and cells 1
// to 14 holding bits 0 to 13 of the number, lowest first, white for 1.
const codeStrip = `format=gray,geq=lum='if(eq(X\,0)\,255\,if(eq(X\,15)\,0\,255*mod(floor(N/pow(2\,X-1))\,2)))'`

// MakeCoded encodes a numbered clip. B-frames are only possible if the clip is
// encoded straight to MP4: a raw Annex-B stream carries no presentation times,
// so muxing it afterwards would give every picture a presentation time equal
// to its decode time and lose the B-frame order. The Annex-B file is then cut
// from the MP4, and its access units are in the same order as the MP4's packets.
func MakeCoded(t *testing.T, codec media.Codec, o CodedOptions) Coded {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not found; skipping")
		}
	}
	def := func(v *int, d int) {
		if *v == 0 {
			*v = d
		}
	}
	def(&o.Seconds, 4)
	def(&o.FPS, 10)
	def(&o.Width, 320)
	def(&o.Height, 180)
	def(&o.GOP, 10)

	dir := t.TempDir()
	mp4 := filepath.Join(dir, "clip.mp4")
	bin := filepath.Join(dir, "clip.bin")
	graph := fmt.Sprintf("[1]%s,scale=%d:%d:flags=neighbor[s];[0][s]overlay=0:0,format=yuv420p",
		codeStrip, o.Width, o.Height/9)
	args := []string{"-v", "error", "-y",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=d=%d:r=%d:s=%dx%d", o.Seconds, o.FPS, o.Width, o.Height),
		"-f", "lavfi", "-i", fmt.Sprintf("color=c=black:s=16x1:r=%d:d=%d", o.FPS, o.Seconds),
		"-filter_complex", graph}
	annexB := "h264_mp4toannexb,h264_metadata=aud=insert"
	format := "h264"
	if codec == media.H265 {
		args = append(args, "-c:v", "libx265", "-x265-params",
			fmt.Sprintf("keyint=%d:min-keyint=%d:bframes=%d:scenecut=0:log-level=error", o.GOP, o.GOP, o.BFrames))
		annexB = "hevc_mp4toannexb,hevc_metadata=aud=insert"
		format = "hevc"
	} else {
		args = append(args, "-c:v", "libx264", "-g", strconv.Itoa(o.GOP), "-keyint_min", strconv.Itoa(o.GOP),
			"-bf", strconv.Itoa(o.BFrames), "-x264-params", "scenecut=0")
	}
	args = append(args, "-pix_fmt", "yuv420p", "-video_track_timescale", "90000", mp4)
	run(t, "ffmpeg", args...)
	run(t, "ffmpeg", "-v", "error", "-y", "-i", mp4, "-c", "copy", "-bsf:v", annexB, "-f", format, bin)

	out := run(t, "ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "packet=pts,dts", "-of", "csv=p=0", mp4)
	var times []AUTime
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r", ""), "\n") {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		p, d, ok := strings.Cut(line, ",")
		pts, err1 := strconv.ParseInt(p, 10, 64)
		dts, err2 := strconv.ParseInt(strings.TrimRight(d, ","), 10, 64)
		if !ok || err1 != nil || err2 != nil {
			t.Fatalf("ffprobe packet line %q is not pts,dts", line)
		}
		times = append(times, AUTime{PTS: pts, DTS: dts})
	}
	return Coded{Path: bin, MP4: mp4, Times: times}
}

// Numbers returns the number drawn on every picture of a file, in display
// order. A picture whose strip cannot be read is -1. FFmpeg is told to pass
// pictures through unchanged: its default constant-rate output duplicates and
// drops pictures around a gap in the timestamps, which would hide the very
// gaps a test looks for.
func Numbers(t *testing.T, path string) []int {
	t.Helper()
	return readNumbers(t, path, false)
}

// FirstInDecodeOrder returns the number on the first picture a decoder
// outputs for the file, ignoring the MP4 edit list that normally hides the
// pictures a B-frame delay puts before time zero.
func FirstInDecodeOrder(t *testing.T, path string) int {
	t.Helper()
	n := readNumbers(t, path, true)
	if len(n) != 1 {
		t.Fatalf("first picture of %s: got %d pictures", path, len(n))
	}
	return n[0]
}

func readNumbers(t *testing.T, path string, first bool) []int {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found; skipping")
	}
	var args []string
	args = append(args, "-v", "error")
	if first {
		args = append(args, "-ignore_editlist", "1")
	}
	args = append(args, "-i", path, "-fps_mode", "passthrough")
	if first {
		args = append(args, "-frames:v", "1")
	}
	args = append(args, "-vf", "crop=iw:ih/9:0:0,scale=16:1:flags=area,format=gray", "-f", "rawvideo", "-")
	raw := run(t, "ffmpeg", args...)
	var nums []int
	for off := 0; off+16 <= len(raw); off += 16 {
		row := raw[off : off+16]
		n := -1
		if row[0] > 128 && row[15] < 128 {
			n = 0
			for i := 1; i <= 14; i++ {
				if row[i] > 128 {
					n |= 1 << (i - 1)
				}
			}
		}
		nums = append(nums, n)
	}
	return nums
}

// run executes a tool and returns its standard output, failing the test with
// its error output if it does not succeed.
func run(t *testing.T, name string, args ...string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s: %v\n%s", name, err, stderr.String())
	}
	return stdout.String()
}
```

- [ ] **Step 4: Run the tests**

```bash
go build ./... && go vet ./... && test -z "$(gofmt -l .)"
go test ./internal/testclip/ -count=1
```

Expected: `ok  	github.com/ckir/wardreel/internal/testclip`

- [ ] **Step 5: Commit**

```bash
git add internal/testclip/coded.go internal/testclip/coded_test.go
git commit -m "Add test clips whose pictures carry their number"
```

---

### Task 3: The test server sends presentation times

Plan 1's test server stamped every packet in decode order, so it could not play a B-frame clip the way a camera does. With `Options.PTS` each access unit carries its own presentation time, and the times keep rising across the clip's loop.

**Files:**
- Replace: `internal/rtsptest/server.go`
- Create: `internal/rtsptest/pts_test.go`

- [ ] **Step 1: Write the tests**

`internal/rtsptest/pts_test.go`:

```go
package rtsptest_test

import (
	"context"
	"errors"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/ingest"
	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/rtsptest"
	"github.com/ckir/wardreel/internal/testclip"
)

type sink struct {
	mu    sync.Mutex
	units []media.Unit
}

func (s *sink) SetParams(media.Params) {}
func (s *sink) Push(u media.Unit) {
	s.mu.Lock()
	s.units = append(s.units, u)
	s.mu.Unlock()
}
func (s *sink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.units)
}

func ptsOf(c testclip.Coded) []int64 {
	out := make([]int64, len(c.Times))
	for i, x := range c.Times {
		out[i] = x.PTS
	}
	return out
}

func TestPresentationTimesReachTheClientOutOfOrder(t *testing.T) {
	c := testclip.MakeCoded(t, media.H264, testclip.CodedOptions{Seconds: 2, BFrames: 2})
	srv, err := rtsptest.StartWith(rtsptest.Options{
		Addr: "127.0.0.1:0", Path: c.Path, Codec: media.H264, FPS: 10, PTS: ptsOf(c),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	got := &sink{}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	go func() {
		for got.count() < len(c.Times) && ctx.Err() == nil {
			time.Sleep(50 * time.Millisecond)
		}
		cancel()
	}()
	start := time.Now()
	err = ingest.RunOnce(ctx, ingest.Config{URL: srv.URL(), Clock: func() time.Duration { return time.Since(start) }}, got)
	if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RunOnce = %v", err)
	}
	// The first pass of the clip is the first len(Times) units; the loop that
	// follows would add pictures whose neighbours in presentation order have
	// not arrived yet.
	if len(got.units) < len(c.Times) {
		t.Fatalf("units = %d, want at least %d", len(got.units), len(c.Times))
	}
	first := got.units[:len(c.Times)]
	constant, pts := true, make([]int64, len(first))
	for i, u := range first {
		pts[i] = u.PTS
		if u.PTS-u.DTS != first[0].PTS-first[0].DTS {
			constant = false
		}
	}
	if constant {
		t.Errorf("PTS - DTS is the same for every unit; B-frames were not delivered out of order")
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i] < pts[j] })
	for i := 1; i < len(pts); i++ {
		if pts[i]-pts[i-1] != media.ClockRate/10 {
			t.Fatalf("sorted presentation times step by %d at %d, want %d: %v", pts[i]-pts[i-1], i, media.ClockRate/10, pts)
		}
	}
}

func TestPresentationTimesMustMatchTheClip(t *testing.T) {
	c := testclip.MakeCoded(t, media.H264, testclip.CodedOptions{Seconds: 1})
	short := ptsOf(c)[1:]
	if srv, err := rtsptest.StartWith(rtsptest.Options{Addr: "127.0.0.1:0", Path: c.Path, Codec: media.H264, FPS: 10, PTS: short}); err == nil {
		srv.Close()
		t.Error("a PTS list one entry short was accepted")
	}
	if srv, err := rtsptest.StartWith(rtsptest.Options{Addr: "127.0.0.1:0", Path: c.Path, Codec: media.H264, FPS: 10, PTS: ptsOf(c), SkipKeyframes: true}); err == nil {
		srv.Close()
		t.Error("PTS together with SkipKeyframes was accepted")
	}
}
```

- [ ] **Step 2: Run them and see the build fail**

```bash
go vet ./internal/rtsptest/
```

Expected: the build fails with `unknown field PTS in struct literal of type rtsptest.Options`.

- [ ] **Step 3: Write the code**

Replace `internal/rtsptest/server.go` with:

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

	// PTS gives each access unit's presentation time in 90 kHz ticks, one per
	// access unit of the clip in file (decode) order, as ffprobe lists them
	// for an MP4 of the same clip. Units are still sent in file order, but each
	// carries its own presentation time as its RTP timestamp, so a clip with
	// B-frames reaches the client the way a camera's does: timestamps that do
	// not rise with every packet. When nil, timestamps rise by one frame
	// period per unit. It cannot be combined with SkipKeyframes, which removes
	// units and would leave the times pointing at the wrong ones.
	PTS []int64
}

// frame is one access unit to send. together marks a unit sent in the same
// tick and with the same timestamp as the one after it.
type frame struct {
	au       [][]byte
	together bool
	rel      int64 // RTP timestamp within one pass of the clip; used only with Options.PTS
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

	if o.PTS != nil {
		if o.SkipKeyframes {
			return nil, fmt.Errorf("rtsptest: PTS cannot be combined with SkipKeyframes")
		}
		if len(o.PTS) != len(aus) {
			return nil, fmt.Errorf("rtsptest: %d presentation times for %d access units in %s", len(o.PTS), len(aus), o.Path)
		}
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
		if o.PTS != nil && len(o.PTS) != len(aus) {
			return nil, fmt.Errorf("rtsptest: removing parameter sets left %d access units, but %d presentation times were given", len(aus), len(o.PTS))
		}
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

	var minPTS int64
	var clipTicks int64
	if o.PTS != nil {
		minPTS = o.PTS[0]
		for _, p := range o.PTS {
			minPTS = min(minPTS, p)
		}
		clipTicks = int64(len(aus)) * int64(media.ClockRate/o.FPS)
	}
	frames := make([]frame, 0, len(aus))
	for n, au := range aus {
		var rel int64
		if o.PTS != nil {
			rel = o.PTS[n] - minPTS
		}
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
				frames = append(frames, frame{au: params, together: true, rel: rel}, frame{au: rest, rel: rel})
				continue
			}
		}
		frames = append(frames, frame{au: au, rel: rel})
	}

	s.wg.Add(1)
	go s.play(enc, desc.Medias[0], frames, o.FPS, o.PTS != nil, clipTicks)
	return s, nil
}

func (s *Server) play(enc encoder, medi *description.Media, frames []frame, fps int, stamped bool, clipTicks int64) {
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
				if stamped {
					// Each pass of the clip starts one clip length after the last,
					// so the times keep rising across the loop as a camera's do.
					p.Timestamp = uint32(int64(i/len(frames))*clipTicks + f.rel)
				}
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

// isKeyframeNALU reports whether a NAL unit is a slice of a keyframe, by the
// rule the recorder applies.
func isKeyframeNALU(n []byte, codec media.Codec) bool {
	return media.IsKeyframe(codec, [][]byte{n})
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

- [ ] **Step 4: Run the tests**

```bash
go build ./... && go vet ./... && test -z "$(gofmt -l .)"
go test ./internal/rtsptest/ -count=1
```

Expected: `ok  	github.com/ckir/wardreel/internal/rtsptest`

- [ ] **Step 5: Commit**

```bash
git add internal/rtsptest/server.go internal/rtsptest/pts_test.go
git commit -m "Let the test server send B-frame clips with their presentation times"
```

---

### Task 4: The test camera plays an MP4

Task 10 records from `testcam`. Given an MP4, it now cuts it to Annex-B and sends the presentation times `ffprobe` lists, so a B-frame clip reaches the recorder as from a camera.

**Files:**
- Replace: `internal/tools/testcam/main.go`
- Create: `internal/tools/testcam/main_test.go`

- [ ] **Step 1: Write the tests**

`internal/tools/testcam/main_test.go`:

```go
package main

import "testing"

func TestParsePTSReadsOneTimePerLine(t *testing.T) {
	got, err := parsePTS("0\r\n27000,\n9000\n\n18000\n")
	if err != nil {
		t.Fatal(err)
	}
	want := []int64{0, 27000, 9000, 18000}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestParsePTSRefusesWhatIsNotATime(t *testing.T) {
	for _, in := range []string{"", "\n\n", "0\nN/A\n"} {
		if _, err := parsePTS(in); err == nil {
			t.Errorf("%q: no error", in)
		}
	}
}
```

- [ ] **Step 2: Run them and see the build fail**

```bash
go vet ./internal/tools/testcam/
```

Expected: the build fails with `undefined: parsePTS`.

- [ ] **Step 3: Write the code**

Replace `internal/tools/testcam/main.go` with:

```go
// Command testcam plays a clip as an RTSP camera, for trying wardreel by
// hand without real hardware. It is not part of the product.
//
//	go run ./internal/tools/testcam <clip> <h264|h265>
//
// The clip is an Annex-B file, or an MP4. An Annex-B file carries no
// presentation times, so it is played as if every picture were shown when it
// is decoded, which is wrong for a clip with B-frames. From an MP4 the
// presentation time of every picture is taken and sent, as a camera does.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/rtsptest"
)

const usage = "usage: testcam <clip.h264|clip.hevc|clip.mp4> <h264|h265>"

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	codec := media.H264
	switch os.Args[2] {
	case "h264":
	case "h265":
		codec = media.H265
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	o := rtsptest.Options{Addr: "127.0.0.1:8554", Path: os.Args[1], Codec: codec, FPS: 10}
	if strings.EqualFold(filepath.Ext(os.Args[1]), ".mp4") {
		dir, err := os.MkdirTemp("", "testcam")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer os.RemoveAll(dir)
		if o.Path, o.PTS, err = fromMP4(os.Args[1], dir, codec); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	srv, err := rtsptest.StartWith(o)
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

// fromMP4 cuts the Annex-B stream out of an MP4, with an access unit
// delimiter before every picture, and reads every picture's presentation
// time, in the file's (decode) order.
func fromMP4(clip, dir string, codec media.Codec) (string, []int64, error) {
	bsf, format := "h264_mp4toannexb,h264_metadata=aud=insert", "h264"
	if codec == media.H265 {
		bsf, format = "hevc_mp4toannexb,hevc_metadata=aud=insert", "hevc"
	}
	out := filepath.Join(dir, "clip."+format)
	if b, err := exec.Command("ffmpeg", "-v", "error", "-y", "-i", clip, "-map", "0:v:0", "-c", "copy",
		"-bsf:v", bsf, "-f", format, out).CombinedOutput(); err != nil {
		return "", nil, fmt.Errorf("ffmpeg: %v\n%s", err, b)
	}
	b, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "packet=pts", "-of", "csv=p=0", clip).Output()
	if err != nil {
		return "", nil, fmt.Errorf("ffprobe: %v", err)
	}
	pts, err := parsePTS(string(b))
	return out, pts, err
}

// parsePTS reads ffprobe's list of packet presentation times, one per line.
// ffprobe may end a line with a comma for a field it has no value for.
func parsePTS(s string) ([]int64, error) {
	var out []int64
	for _, line := range strings.Split(strings.ReplaceAll(s, "\r", ""), "\n") {
		line = strings.TrimRight(strings.TrimSpace(line), ",")
		if line == "" {
			continue
		}
		v, err := strconv.ParseInt(line, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("ffprobe line %q is not a presentation time", line)
		}
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("ffprobe listed no packets")
	}
	return out, nil
}
```

- [ ] **Step 4: Run the tests**

```bash
go build ./... && go vet ./... && test -z "$(gofmt -l .)"
go test ./internal/tools/testcam/ -count=1
```

Expected: `ok  	github.com/ckir/wardreel/internal/tools/testcam`

- [ ] **Step 5: Commit**

```bash
git add internal/tools/testcam/main.go internal/tools/testcam/main_test.go
git commit -m "Let testcam play an MP4 with its presentation times"
```

---

### Task 5: The seek test checks the picture shown

Plan 1's `seekcheck` passed a file with an empty keyframe table (see "Facts" above). It now reads the number of the picture the browser shows, fails a seek that shows the wrong one or takes over 5 seconds, takes the number the first picture must carry from the command line, and sends video at no more than 2 MB/s. `mkneg` makes the two negative controls it must fail, and `matrix.ps1` runs files in browsers for Task 10.

**Files:**
- Replace: `internal/tools/seekcheck/main.go`, `internal/tools/seekcheck/main_test.go`
- Create: `internal/tools/seekcheck/matrix.ps1`, `internal/tools/mkneg/main.go`, `internal/tools/mkneg/main_test.go`
- Modify: `go.mod` (by `go mod tidy`)

- [ ] **Step 1: Write the tests**

Replace `internal/tools/seekcheck/main_test.go` with:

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
	s, err := newServer(file, 60, 10, -1, out)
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
	// The page works out which picture each seek must show from the frame
	// rate, and fails a seek that takes longer than the ceiling.
	if !strings.Contains(string(body), "const FPS = 10;") {
		t.Fatal("the page does not carry the frame rate")
	}
	if !strings.Contains(string(body), "const SEEK_CEILING = 5000;") {
		t.Fatal("the page does not carry the seek time ceiling")
	}
	if !strings.Contains(string(body), "const FIRST = -1;") {
		t.Fatal("with no first number given, the page does not say so")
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
	if _, err := newServer(filepath.Join(t.TempDir(), "absent.mp4"), 60, 10, -1, io.Discard); err == nil {
		t.Fatal("no error for a file that does not exist")
	}
}

// When the number on the first picture is known from elsewhere, the page
// checks it, so that a file shown a fixed number of pictures late fails.
func TestPageCarriesTheFirstNumberWhenGiven(t *testing.T) {
	file := filepath.Join(t.TempDir(), "segment.mp4")
	if err := os.WriteFile(file, content(), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := newServer(file, 60, 10, 412, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.handler())
	defer ts.Close()
	_, body := get(t, ts.URL+"/", "")
	if !strings.Contains(string(body), "const FIRST = 412;") {
		t.Fatal("the page does not carry the first picture's number")
	}
}

// Video is sent no faster than the cap, so a browser cannot hold the whole
// file before its first seek and has to use the index to jump.
func TestVideoIsSentNoFasterThanTheRate(t *testing.T) {
	s, ts, _ := start(t)
	s.rate = 2000 // bytes per second: the 1000-byte file takes half a second
	began := time.Now()
	status, body := get(t, ts.URL+s.videoPath(), "")
	took := time.Since(began)
	if status != http.StatusOK || len(body) != 1000 {
		t.Fatalf("status %d, %d bytes", status, len(body))
	}
	if took < 450*time.Millisecond {
		t.Fatalf("1000 bytes at 2000 per second arrived in %v", took)
	}
}
```

`internal/tools/mkneg/main_test.go`:

```go
package main

import (
	"os"
	"path/filepath"
	"testing"

	amp4 "github.com/abema/go-mp4"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/testclip"
)

// The controls are checked with a third-party MP4 parser and FFmpeg, not
// with this tool's own box walker.
func TestControlsAreBrokenAsDescribed(t *testing.T) {
	c := testclip.MakeCoded(t, media.H264, testclip.CodedOptions{Seconds: 3})
	prefix := filepath.Join(t.TempDir(), "neg")
	if _, err := run(c.MP4, prefix); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(prefix + "-emptystss.mp4")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	stbl := amp4.BoxPath{amp4.BoxTypeMoov(), amp4.BoxTypeTrak(), amp4.BoxTypeMdia(), amp4.BoxTypeMinf(), amp4.BoxTypeStbl()}
	got, err := amp4.ExtractBoxWithPayload(f, nil, append(stbl, amp4.BoxTypeStss()))
	if err != nil || len(got) != 1 {
		t.Fatalf("stss: %d boxes, %v", len(got), err)
	}
	if n := got[0].Payload.(*amp4.Stss).EntryCount; n != 0 {
		t.Fatalf("keyframe table has %d entries, want 0", n)
	}
	if n := testclip.Numbers(t, prefix+"-emptystss.mp4"); len(n) != 30 || n[0] != 0 {
		t.Fatalf("empty keyframe table: %d pictures, first %v; want 30 pictures from 0", len(n), n[:1])
	}

	if n := testclip.Numbers(t, c.MP4); n[0] != 0 {
		t.Fatalf("input starts at picture %d, want 0", n[0])
	}
	if n := testclip.Numbers(t, prefix+"-elst2.mp4"); n[0] != 2 {
		t.Fatalf("late edit list: first picture shown is %d, want 2", n[0])
	}
}

func TestInputThatIsNotAnMP4IsRefused(t *testing.T) {
	in := filepath.Join(t.TempDir(), "x.mp4")
	if err := os.WriteFile(in, []byte("not an mp4 at all"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := run(in, in); err == nil {
		t.Fatal("no error for a file that is not an MP4")
	}
}
```

- [ ] **Step 2: Run them and see the build fail**

```bash
go vet ./internal/tools/seekcheck/ ; go vet ./internal/tools/mkneg/
```

Expected: `seekcheck` fails with `too many arguments in call to newServer` and `s.rate undefined (type *server has no field or method rate)`; `mkneg` fails with `undefined: run` (or with no Go files, before `main.go` exists).

- [ ] **Step 3: Write the code**

Replace `internal/tools/seekcheck/main.go` with:

```go
// Command seekcheck serves one recorded segment and a page that tests whether
// a browser can seek inside it, and logs what the browser asked for. It
// answers an open question of the design and is not part of the product.
//
//	go run ./internal/tools/seekcheck <file.mp4> <seconds> <pictures per second> [first number]
//
// The file must be made from a test clip whose pictures carry their own
// numbers (testclip.MakeCoded). The page seeks to four fixed places in it,
// forwards and backwards, reads back the number of the picture the browser
// shows, and passes a seek only if it is the right picture and the seek took
// no longer than a ceiling. The places come from <seconds>, not from the
// length the browser reports, because a browser that cannot index the file
// may report a length of a second or two, or an infinite one.
//
// A recording starts wherever the test camera's loop was, so the page reads
// the number on the file's first picture and expects each later picture to
// carry that number plus its place. Give [first number] whenever it is known
// from elsewhere (for a recorder's file: the number on the first picture in
// decode order, read by FFmpeg with the edit list ignored); without it a
// file shown a fixed number of pictures late would pass.
//
// A browser that lands on the wrong picture, or one that takes seconds to
// get there because it decodes from the start, used to pass this check: the
// position the browser reports is not evidence of what it shows.
//
// Chrome and Edge do not load video in a window they consider hidden or
// covered. Start them with --disable-backgrounding-occluded-windows,
// --disable-renderer-backgrounding and --disable-background-media-suspend,
// or keep the window in front.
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
	"time"
)

// defaultRate is how fast video is sent: 2 MB/s, about four times the bit
// rate of the 1080p test clips. A browser on the same machine otherwise
// fetches the whole file in seconds and seeks inside what it already holds,
// which shows nothing about the file's index. Capped, it can reach a seek
// point quickly only by asking for that part of the file.
const defaultRate = 2 << 20

const page = `<!doctype html>
<meta charset="utf-8">
<title>seekcheck: running</title>
<video id="v" src="VIDEO_URL" muted playsinline controls width="640"></video>
<pre id="out">running...</pre>
<script>
const EXPECT = EXPECT_SECONDS;
const FPS = FRAME_RATE;
const FIRST = FIRST_NUMBER;   // number the first picture must carry; -1 when not given
// Fractions of the file's real length to seek to, in this order: forwards
// and backwards.
const TARGETS = [0.52, 0.11, 0.87, 0.27];
const SEEK_LIMIT = 20000;   // milliseconds a seek is waited for
// A seek that takes longer than this fails even if it lands. Measured on
// 60-second 1080p files (decision 0001): seeks in files with a keyframe
// table took at most 2,246 ms; with an empty table, which makes the browser
// decode from the start, Chrome and Edge took 7,959 ms or more.
const SEEK_CEILING = 5000;
const v = document.getElementById('v'), out = document.getElementById('out');
const r = {userAgent: navigator.userAgent, seeks: []};

// Every picture of a test clip carries its own number in a strip across the
// top ninth of the picture: 16 cells of equal width, cell 0 always white,
// cell 15 always black, cells 1 to 14 the bits of the number, lowest first.
// The page reads the picture the browser is showing back from a canvas.
const CELL = 8, canvas = document.createElement('canvas');
canvas.width = 16 * CELL; canvas.height = CELL;
const g = canvas.getContext('2d', {willReadFrequently: true});
function shownPicture() {
  g.drawImage(v, 0, 0, v.videoWidth, Math.floor(v.videoHeight / 9), 0, 0, canvas.width, canvas.height);
  const d = g.getImageData(0, 0, canvas.width, canvas.height).data;
  const cell = i => {   // mean brightness of the middle of cell i
    let sum = 0, n = 0;
    for (let y = 2; y < CELL - 2; y++) for (let x = i * CELL + 2; x < (i + 1) * CELL - 2; x++) {
      const p = (y * canvas.width + x) * 4; sum += (d[p] + d[p + 1] + d[p + 2]) / 3; n++;
    }
    return sum / n;
  };
  if (!(cell(0) > 128 && cell(15) < 128)) return -1;   // no strip: not a test clip, or no picture
  let n = 0;
  for (let i = 1; i <= 14; i++) if (cell(i) > 128) n += 1 << (i - 1);
  return n;
}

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
  const last = Math.round(EXPECT * FPS) - 1;
  // A recording starts wherever the test camera's loop happened to be, so
  // the number on its first picture is read first and every later picture
  // is expected to carry that number plus its place in the file. A file
  // that contains the loop's restart fails, which is the right outcome:
  // its numbers no longer say which picture is which.
  v.currentTime = 0.5 / FPS;
  if (!(await Promise.race([once('seeked').then(() => true), sleep(SEEK_LIMIT).then(() => false)]))) {
    return done(false, 'the seek to the first picture did not finish');
  }
  const base = shownPicture();
  r.base = base;
  if (base < 0) return done(false, 'no picture number could be read on the first picture');
  // Reading the base from the file alone would excuse a file whose every
  // picture is shown a fixed number of places late (a wrong edit list). When
  // the number the first picture must carry is known from elsewhere, it is
  // checked.
  if (FIRST >= 0 && base !== FIRST) {
    return done(false, 'the first picture carries number ' + base + ', expected ' + FIRST);
  }
  await mark('first picture carries number ' + base);
  for (let i = 0; i < TARGETS.length; i++) {
    if (finished) return;
    // Aim at the middle of a picture, so that rounding cannot make the
    // neighbouring picture the right answer.
    const frame = Math.min(last, Math.max(0, Math.round(EXPECT * TARGETS[i] * FPS)));
    const want = (frame + 0.5) / FPS;
    await mark('seek ' + (i + 1) + ': to ' + want.toFixed(2) + ' s, picture ' + frame);
    const began = performance.now();
    v.currentTime = want;
    const finishedSeek = await Promise.race([once('seeked').then(() => true), sleep(SEEK_LIMIT).then(() => false)]);
    if (finished) return;
    const ms = Math.round(performance.now() - began);
    const shown = finishedSeek ? shownPicture() : -1;
    const s = {frame: frame, want: +want.toFixed(2), expected: base + frame, shown: shown, ms: ms, finished: finishedSeek, readyState: v.readyState};
    s.ok = finishedSeek && shown === base + frame && ms <= SEEK_CEILING;
    r.seeks.push(s);
    await mark('seeked ' + (i + 1) + ': ' + (finishedSeek ? 'showing picture ' + shown : 'NOT FINISHED after ' + SEEK_LIMIT / 1000 + ' s') +
               ', after ' + ms + ' ms');
    if (!s.ok) {
      let why = 'did not finish in ' + SEEK_LIMIT / 1000 + ' s';
      if (finishedSeek && shown < 0) why = 'no picture number could be read';
      else if (finishedSeek && shown !== base + frame) why = 'showed number ' + shown;
      else if (finishedSeek) why = 'took ' + ms + ' ms, over the ' + SEEK_CEILING + ' ms ceiling';
      return done(false, 'seek ' + (i + 1) + ': asked for picture ' + frame + ' (number ' + (base + frame) + '), ' + why);
    }
  }
  done(true, 'all ' + TARGETS.length + ' seeks showed the right picture within ' + SEEK_CEILING + ' ms');
}
run();
</script>
`

// server serves one file and records what the browser does with it.
type server struct {
	file   string
	size   int64
	expect float64 // the file's length in seconds
	fps    float64 // pictures per second
	first  int     // number the first picture must carry, or -1
	token  string  // makes the video's address unique to this start
	out    io.Writer
	mu     sync.Mutex   // serialises lines written to out
	sent   atomic.Int64 // video bytes written to browsers so far

	// rate caps how fast each response sends video, in bytes per second;
	// 0 means no cap. See defaultRate.
	rate int64
}

func newServer(file string, expect, fps float64, first int, out io.Writer) (*server, error) {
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
	return &server{file: file, size: st.Size(), expect: expect, fps: fps, first: first, token: hex.EncodeToString(b[:]), out: out}, nil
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
	rate   int64 // bytes per second; 0 for no cap
	began  time.Time
}

func (c *countingWriter) WriteHeader(status int) {
	c.status = status
	c.ResponseWriter.WriteHeader(status)
}

func (c *countingWriter) Write(p []byte) (int, error) {
	if c.rate <= 0 {
		n, err := c.ResponseWriter.Write(p)
		c.n += int64(n)
		c.total.Add(int64(n))
		return n, err
	}
	// Send in pieces of a twentieth of a second each, waiting whenever the
	// response is ahead of the rate.
	written := 0
	for len(p) > 0 {
		piece := min(int64(len(p)), max(c.rate/20, 1))
		n, err := c.ResponseWriter.Write(p[:piece])
		c.n += int64(n)
		c.total.Add(int64(n))
		written += n
		if err != nil {
			return written, err
		}
		p = p[piece:]
		if ahead := time.Duration(c.n)*time.Second/time.Duration(c.rate) - time.Since(c.began); ahead > 0 {
			time.Sleep(ahead)
		}
	}
	return written, nil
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
			"FRAME_RATE", strconv.FormatFloat(s.fps, 'f', -1, 64),
			"FIRST_NUMBER", strconv.Itoa(s.first),
		).Replace(page)
		_, _ = io.WriteString(w, html)
	})
	mux.HandleFunc(s.videoPath(), func(w http.ResponseWriter, req *http.Request) {
		cw := &countingWriter{ResponseWriter: w, total: &s.sent, status: http.StatusOK, rate: s.rate, began: time.Now()}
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
	const usage = "usage: seekcheck <file.mp4> <seconds> <pictures per second> [number on the first picture]"
	if len(os.Args) != 4 && len(os.Args) != 5 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	expect, err := strconv.ParseFloat(os.Args[2], 64)
	if err != nil || expect <= 0 {
		fmt.Fprintln(os.Stderr, usage+"   (seconds is how long the file lasts)")
		os.Exit(2)
	}
	fps, err := strconv.ParseFloat(os.Args[3], 64)
	if err != nil || fps <= 0 {
		fmt.Fprintln(os.Stderr, usage+"   (the frame rate of the test clip)")
		os.Exit(2)
	}
	first := -1
	if len(os.Args) == 5 {
		if first, err = strconv.Atoi(os.Args[4]); err != nil || first < 0 {
			fmt.Fprintln(os.Stderr, usage+"   (the number the file's first picture carries)")
			os.Exit(2)
		}
	}
	file, err := filepath.Abs(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	s, err := newServer(file, expect, fps, first, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	s.rate = defaultRate
	const addr = "127.0.0.1:8711"
	fmt.Printf("serving %s (%d bytes)\n", file, s.size)
	fmt.Println("open http://" + addr + "/ in each browser; the page title ends in PASS or FAIL, and the result is printed here")
	if err = http.ListenAndServe(addr, s.handler()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
```

`internal/tools/mkneg/main.go`:

```go
// Command mkneg makes the negative controls for the seek test (seekcheck)
// from an ordinary MP4 with one video track. Every change is made in place,
// so no sample moves and the chunk offsets stay right:
//
//	mkneg <in.mp4> <out-prefix>
//
// writes <out-prefix>-emptystss.mp4, whose keyframe table has no entries (the
// freed bytes become a free box inside the sample table), and
// <out-prefix>-elst2.mp4, whose presentation starts two pictures late (the
// edit list's media time moved on by two picture durations). A browser that
// seeks correctly in the input must fail the seek test on both.
package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: mkneg <in.mp4> <out-prefix>")
		os.Exit(2)
	}
	msg, err := run(os.Args[1], os.Args[2])
	if err != nil {
		fmt.Fprintln(os.Stderr, "mkneg:", err)
		os.Exit(1)
	}
	fmt.Println(msg)
}

// find returns the offset and size of the box at path inside buf[start:end].
func find(buf []byte, start, end int, path ...string) (int, int, error) {
	for p := start; p+8 <= end; {
		size := int(binary.BigEndian.Uint32(buf[p:]))
		hdr := 8
		if size == 1 {
			if p+16 > end {
				return 0, 0, fmt.Errorf("box at %d is cut short", p)
			}
			size, hdr = int(binary.BigEndian.Uint64(buf[p+8:])), 16
		}
		if size < hdr || size > end-p {
			return 0, 0, fmt.Errorf("box at %d has size %d", p, size)
		}
		if string(buf[p+4:p+8]) == path[0] {
			if len(path) == 1 {
				return p, size, nil
			}
			return find(buf, p+hdr, p+size, path[1:]...)
		}
		p += size
	}
	return 0, 0, fmt.Errorf("no %s box", path[0])
}

func run(in, prefix string) (string, error) {
	buf, err := os.ReadFile(in)
	if err != nil {
		return "", err
	}
	stbl := []string{"moov", "trak", "mdia", "minf", "stbl"}

	// The picture duration, from the first stts entry, in media time units.
	at, size, err := find(buf, 0, len(buf), append(stbl, "stts")...)
	if err != nil {
		return "", err
	}
	if size < 24 || binary.BigEndian.Uint32(buf[at+12:]) == 0 {
		return "", errors.New("stts has no entries")
	}
	frame := binary.BigEndian.Uint32(buf[at+20:])

	a := append([]byte(nil), buf...)
	at, size, err = find(a, 0, len(a), append(stbl, "stss")...)
	if err != nil {
		return "", err
	}
	if size < 24 {
		return "", errors.New("stss too small to leave room for a free box")
	}
	binary.BigEndian.PutUint32(a[at:], 16)   // stss: header, version and flags, entry count
	binary.BigEndian.PutUint32(a[at+12:], 0) // no entries
	binary.BigEndian.PutUint32(a[at+16:], uint32(size-16))
	copy(a[at+20:], "free")
	if err = os.WriteFile(prefix+"-emptystss.mp4", a, 0o644); err != nil {
		return "", err
	}

	b := append([]byte(nil), buf...)
	at, _, err = find(b, 0, len(b), "moov", "trak", "edts", "elst")
	if err != nil {
		return "", err
	}
	if b[at+8] != 0 || binary.BigEndian.Uint32(b[at+12:]) != 1 {
		return "", errors.New("expected an elst of version 0 with one entry")
	}
	mt := binary.BigEndian.Uint32(b[at+20:])
	binary.BigEndian.PutUint32(b[at+20:], mt+2*frame)
	if err = os.WriteFile(prefix+"-elst2.mp4", b, 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("picture %d ticks; edit list media time %d -> %d; keyframe table emptied (%d bytes freed)",
		frame, mt, mt+2*frame, size-16), nil
}
```

`internal/tools/seekcheck/matrix.ps1`:

```powershell
# Runs seekcheck on each file in each installed browser, one at a time, each
# browser in a throwaway profile so the user's own sessions are untouched.
# Windows only. $Dir holds <file>.mp4 for every name in -Files, and the logs
# are written there as log-<file>-<browser>.txt. $Exe is a seekcheck binary.
# Run browsers one after another, never several at once: each run starts a
# full browser, and parallel runs have exhausted memory on a 16 GB machine.
param(
  [Parameter(Mandatory)][string]$Dir,
  [Parameter(Mandatory)][string]$Exe,
  [string[]]$Files = @('coded60-control', 'coded60-emptystss', 'coded60-elst2'),
  [string]$Seconds = '60',
  [string]$Fps = '10',
  [string]$First = '',
  [string[]]$Only = @('chrome', 'firefox', 'edge')
)

$url = 'http://127.0.0.1:8711/'
$browsers = @{
  chrome  = 'C:\Program Files\Google\Chrome\Application\chrome.exe'
  firefox = 'C:\Program Files\Mozilla Firefox\firefox.exe'
  edge    = 'C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe'
  opera   = "$env:LOCALAPPDATA\Programs\Opera Neon\opera.exe"
}

function Stop-ByCommandLine([string]$needle) {
  Get-CimInstance Win32_Process |
    Where-Object { $_.CommandLine -and $_.CommandLine.Contains($needle) } |
    ForEach-Object { try { Stop-Process -Id $_.ProcessId -Force -ErrorAction Stop } catch {} }
}

# One attempt. Returns 'result', 'no-contact' (the browser never asked the
# server for anything, which is a launch problem and not a finding) or
# 'no-result' (it loaded the page but never reported).
function Invoke-Run([string]$f, [string]$b, [int]$attempt) {
  $log  = Join-Path $Dir "log-$f-$b.txt"
  $prof = Join-Path $Dir "prof-$b-$f-$attempt"
  Remove-Item -Force $log, "$log.err" -ErrorAction SilentlyContinue
  Remove-Item -Recurse -Force $prof -ErrorAction SilentlyContinue
  New-Item -ItemType Directory -Force $prof | Out-Null

  if ($b -eq 'firefox') {
    # Keep a new profile from opening welcome pages or prompts over the test.
    @'
user_pref("browser.shell.checkDefaultBrowser", false);
user_pref("browser.aboutwelcome.enabled", false);
user_pref("datareporting.policy.dataSubmissionEnabled", false);
user_pref("toolkit.telemetry.reportingpolicy.firstRun", false);
user_pref("browser.startup.homepage_override.mstone", "ignore");
user_pref("startup.homepage_welcome_url", "");
user_pref("startup.homepage_welcome_url.additional", "");
// Like Chrome, Firefox throttles a window it thinks is hidden: timers fire
// late and video loads slowly. These keep the test window running at speed.
user_pref("widget.windows.window_occlusion_tracking.enabled", false);
user_pref("dom.min_background_timeout_value", 4);
user_pref("dom.timeout.enable_budget_timer_throttling", false);
user_pref("media.suspend-bkgnd-video.enabled", false);
user_pref("media.block-autoplay-until-in-foreground", false);
'@ | Set-Content -Encoding ascii (Join-Path $prof 'user.js')
    $browserArgs = @('-no-remote', '-profile', $prof, '-new-window', $url)
  } else {
    $browserArgs = @("--user-data-dir=$prof", '--no-first-run', '--no-default-browser-check', '--disable-backgrounding-occluded-windows', '--disable-renderer-backgrounding', '--disable-background-media-suspend', '--new-window', $url)
  }

  $srv = Start-Process -FilePath $Exe `
    -ArgumentList (@((Join-Path $Dir "$f.mp4"), $Seconds, $Fps) + $(if ($First) { @($First) } else { @() })) `
    -RedirectStandardOutput $log -RedirectStandardError "$log.err" -PassThru -WindowStyle Hidden
  Start-Sleep -Milliseconds 1000
  Start-Process -FilePath $browsers[$b] -ArgumentList $browserArgs | Out-Null

  $started  = Get-Date
  $outcome  = 'no-result'
  while (((Get-Date) - $started).TotalSeconds -lt 120) {
    Start-Sleep -Milliseconds 500
    if (Select-String -Path $log -Pattern '^PAGE result:' -Quiet) { $outcome = 'result'; break }
    $contact = Select-String -Path $log -Pattern '^(VIDEO|PAGE) ' -Quiet
    if (-not $contact -and ((Get-Date) - $started).TotalSeconds -gt 30) { $outcome = 'no-contact'; break }
  }
  # Let any response still in flight finish, so the log is complete.
  Start-Sleep -Milliseconds 1500

  Stop-ByCommandLine $prof
  try { Stop-Process -Id $srv.Id -Force -ErrorAction Stop } catch {}
  Start-Sleep -Milliseconds 800
  Remove-Item -Recurse -Force $prof -ErrorAction SilentlyContinue
  return $outcome
}

foreach ($f in $Files) {
  foreach ($b in $Only) {
    $outcome = 'no-contact'
    for ($attempt = 1; $attempt -le 3 -and $outcome -eq 'no-contact'; $attempt++) {
      $outcome = Invoke-Run $f $b $attempt
      "{0,-13} {1,-8} attempt {2}: {3}" -f $f, $b, $attempt, $outcome
    }
  }
}
'ALL RUNS FINISHED'
```

- [ ] **Step 4: Make the MP4 parser a direct dependency**

```bash
go mod tidy
git diff go.mod
```

Expected: `github.com/abema/go-mp4 v1.7.4` moves from the indirect block to the direct one, and nothing else changes. `go.sum` does not change.

- [ ] **Step 5: Run the tests**

```bash
go build ./... && go vet ./... && test -z "$(gofmt -l .)"
go test ./internal/tools/seekcheck/ ./internal/tools/mkneg/ -count=1
```

Expected:

```
ok  	github.com/ckir/wardreel/internal/tools/seekcheck
ok  	github.com/ckir/wardreel/internal/tools/mkneg
```

- [ ] **Step 6: Commit**

```bash
git add go.mod internal/tools/seekcheck internal/tools/mkneg
git commit -m "Make seekcheck check the picture shown and the time a seek takes"
```

---

### Task 6: Open layout, final index and finalising in place

The writer now creates `ftyp | free (slot) | free (16) | moov with mvex` in one write, then the fragments, and keeps its own `Record` of every fragment it wrote. `BuildIndex` turns a record into the final `moov`; `Finalise` writes it into the slot by the three synced writes of spec 6.8. Nothing calls `Finalise` from the recorder yet (Task 9). The writer's existing tests from plan 1 pass unchanged.

**Files:**
- Create: `internal/segment/box.go`, `record.go`, `index.go`, `finalise.go`, `helpers_test.go`, `index_test.go`, `finalise_test.go`
- Replace: `internal/segment/writer.go`

- [ ] **Step 1: Write the tests**

`internal/segment/helpers_test.go`:

```go
package segment

import (
	"os"
	"testing"
	"time"
)

// written records three groups into one file and returns the file's path,
// its bytes as written and the index a normal close builds.
func written(t *testing.T) (string, []byte, *Record, []byte) {
	t.Helper()
	w, infos := newWriter(t, time.Minute)
	info := recordOne(t, w, infos, 10, 10, 10)
	b, err := os.ReadFile(info.Path)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := BuildIndex(info.Record, 0)
	if err != nil {
		t.Fatal(err)
	}
	return info.Path, b, info.Record, idx
}
```

`internal/segment/index_test.go`:

```go
package segment

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	amp4 "github.com/abema/go-mp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
)

// firstMoov marshals the first moov the writer would write for a video
// track (ID 1, 90 kHz) and, with audio, an Opus track (ID 2, 48 kHz).
func firstMoov(t *testing.T, audio bool) []byte {
	t.Helper()
	p := testParams(t)
	init := fmp4.Init{Tracks: []*fmp4.InitTrack{{ID: 1, TimeScale: 90000, Codec: &codecs.H264{SPS: p.SPS, PPS: p.PPS}}}}
	if audio {
		init.Tracks = append(init.Tracks, &fmp4.InitTrack{ID: 2, TimeScale: 48000, Codec: &codecs.Opus{ChannelCount: 2}})
	}
	var buf seekablebuffer.Buffer
	if err := init.Marshal(&buf); err != nil {
		t.Fatal(err)
	}
	b := buf.Bytes()
	return append([]byte(nil), b[binary.BigEndian.Uint32(b):]...)
}

// pictures makes n video samples of 9000 ticks, the first a keyframe.
func pictures(n int, offsets ...int32) []Sample {
	out := make([]Sample, n)
	for i := range out {
		out[i] = Sample{Size: 100, Duration: 9000, Sync: i == 0}
		if i < len(offsets) {
			out[i].PTSOffset = offsets[i]
		}
	}
	return out
}

// parsed reads an index with go-mp4 and returns its boxes of one type, per
// track in order.
func parsed[T amp4.IBox](t *testing.T, moov []byte, path ...amp4.BoxType) []T {
	t.Helper()
	full := append(amp4.BoxPath{amp4.BoxTypeMoov(), amp4.BoxTypeTrak()}, path...)
	got, err := amp4.ExtractBoxWithPayload(bytes.NewReader(moov), nil, full)
	if err != nil {
		t.Fatal(err)
	}
	var out []T
	for _, g := range got {
		out = append(out, g.Payload.(T))
	}
	return out
}

func stblPath(typ amp4.BoxType) []amp4.BoxType {
	return []amp4.BoxType{amp4.BoxTypeMdia(), amp4.BoxTypeMinf(), amp4.BoxTypeStbl(), typ}
}

// A track that starts later than the segment is placed by an empty edit, and
// a gap inside it is carried by the duration of the sample before it (spec
// section 6.8). Audio needs no keyframe table when every sample is a sync
// sample.
func TestIndexPlacesALateTrackAndCarriesItsGap(t *testing.T) {
	audio := func(n int) []Sample {
		out := make([]Sample, n)
		for i := range out {
			out[i] = Sample{Size: 50, Duration: 960, Sync: true}
		}
		return out
	}
	r := &Record{FtypSize: 32, SlotSize: 1 << 16, Moov: firstMoov(t, true), Tracks: []Track{
		{ID: 1, Runs: []Run{{BaseTime: 0, Offset: 70000, Samples: pictures(20)}}},
		{ID: 2, Runs: []Run{
			{BaseTime: 24000, Offset: 80000, Samples: audio(10)},               // starts 0.5 s late
			{BaseTime: 24000 + 9600 + 4800, Offset: 90000, Samples: audio(10)}, // after a 0.1 s gap
		}},
	}}
	moov, err := BuildIndex(r, 0)
	if err != nil {
		t.Fatal(err)
	}
	elsts := parsed[*amp4.Elst](t, moov, amp4.BoxTypeEdts(), amp4.BoxTypeElst())
	if len(elsts) != 1 {
		t.Fatalf("%d edit lists, want 1 (only the late track)", len(elsts))
	}
	e := elsts[0].Entries
	if len(e) != 2 || e[0].MediaTimeV0 != -1 || e[0].SegmentDurationV0 != 500 || e[1].MediaTimeV0 != 0 {
		t.Fatalf("edits %+v, want an empty edit of 500 ms then the track from media time 0", e)
	}
	stts := parsed[*amp4.Stts](t, moov, stblPath(amp4.BoxTypeStts())...)
	a := stts[1].Entries
	if len(a) != 3 || a[0] != (amp4.SttsEntry{SampleCount: 9, SampleDelta: 960}) ||
		a[1] != (amp4.SttsEntry{SampleCount: 1, SampleDelta: 960 + 4800}) || a[2] != (amp4.SttsEntry{SampleCount: 10, SampleDelta: 960}) {
		t.Fatalf("audio stts %+v", a)
	}
	if stss := parsed[*amp4.Stss](t, moov, stblPath(amp4.BoxTypeStss())...); len(stss) != 1 {
		t.Fatalf("%d keyframe tables, want only the video track's", len(stss))
	}
	mdhd := parsed[*amp4.Mdhd](t, moov, amp4.BoxTypeMdia(), amp4.BoxTypeMdhd())
	if mdhd[1].DurationV0 != 20*960+4800 {
		t.Fatalf("audio media duration %d", mdhd[1].DurationV0)
	}
}

// Display offsets are written as ctts version 0: when any is negative all are
// shifted up by the same amount, and an edit list starts the presentation at
// the first picture shown (spec section 6.8).
func TestIndexShiftsNegativeOffsets(t *testing.T) {
	r := &Record{FtypSize: 32, SlotSize: 1 << 16, Moov: firstMoov(t, false), Tracks: []Track{
		{ID: 1, Runs: []Run{{BaseTime: 0, Offset: 70000, Samples: pictures(4, -9000, 18000, -9000, 0)}}},
	}}
	moov, err := BuildIndex(r, 0)
	if err != nil {
		t.Fatal(err)
	}
	ctts := parsed[*amp4.Ctts](t, moov, stblPath(amp4.BoxTypeCtts())...)
	if len(ctts) != 1 || ctts[0].GetVersion() != 0 {
		t.Fatal("no version 0 ctts")
	}
	var offs []uint32
	for _, e := range ctts[0].Entries {
		for range e.SampleCount {
			offs = append(offs, e.SampleOffsetV0)
		}
	}
	if !equalU32(offs, []uint32{0, 27000, 0, 9000}) {
		t.Fatalf("offsets %v, want 0 27000 0 9000", offs)
	}
	// Display times: 0, 36000, 18000, 36000; the first shown is at 0, so no
	// edit list is needed here. Shift the decode times instead:
	r.Tracks[0].Runs[0].Samples = pictures(4, 9000, 27000, 0, 0)
	moov, err = BuildIndex(r, 0)
	if err != nil {
		t.Fatal(err)
	}
	elst := parsed[*amp4.Elst](t, moov, amp4.BoxTypeEdts(), amp4.BoxTypeElst())
	if len(elst) != 1 || len(elst[0].Entries) != 1 || elst[0].Entries[0].MediaTimeV0 != 9000 {
		t.Fatalf("edit list %+v, want one edit from media time 9000", elst)
	}
}

// Offsets above 4 GiB use co64, given to the builder directly with no file of
// that size (spec section 10).
func TestIndexUsesCo64AboveFourGiB(t *testing.T) {
	r := &Record{FtypSize: 32, SlotSize: 1 << 16, Moov: firstMoov(t, false), Tracks: []Track{
		{ID: 1, Runs: []Run{
			{BaseTime: 0, Offset: 70000, Samples: pictures(2)},
			{BaseTime: 18000, Offset: 5 << 30, Samples: pictures(2)},
		}},
	}}
	moov, err := BuildIndex(r, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := parsed[*amp4.Stco](t, moov, stblPath(amp4.BoxTypeStco())...); len(got) != 0 {
		t.Fatal("stco written for an offset above 4 GiB")
	}
	co := parsed[*amp4.Co64](t, moov, stblPath(amp4.BoxTypeCo64())...)
	if len(co) != 1 || len(co[0].ChunkOffset) != 2 || co[0].ChunkOffset[1] != 5<<30 {
		t.Fatalf("co64 %+v", co)
	}
}

// The same record always gives the same bytes, and the index carries no
// creation or modification time.
func TestIndexIsTheSameEveryTime(t *testing.T) {
	r := &Record{FtypSize: 32, SlotSize: 1 << 16, Moov: firstMoov(t, false), Tracks: []Track{
		{ID: 1, Runs: []Run{{BaseTime: 0, Offset: 70000, Samples: pictures(10)}}},
	}}
	a, _ := BuildIndex(r, 0)
	b, _ := BuildIndex(r, 0)
	if !bytes.Equal(a, b) {
		t.Fatal("two builds differ")
	}
	got, _ := amp4.ExtractBoxWithPayload(bytes.NewReader(a), nil, amp4.BoxPath{amp4.BoxTypeMoov(), amp4.BoxTypeMvhd()})
	m := got[0].Payload.(*amp4.Mvhd)
	if m.CreationTimeV0 != 0 || m.ModificationTimeV0 != 0 {
		t.Fatal("the index carries a creation or modification time")
	}
}

func TestIndexRefusesVideoWithoutAKeyframe(t *testing.T) {
	s := pictures(3)
	s[0].Sync = false
	r := &Record{FtypSize: 32, SlotSize: 1 << 16, Moov: firstMoov(t, false), Tracks: []Track{
		{ID: 1, Runs: []Run{{BaseTime: 0, Offset: 70000, Samples: s}}},
	}}
	if _, err := BuildIndex(r, 0); !errors.Is(err, ErrNoKeyframe) {
		t.Fatalf("err = %v, want ErrNoKeyframe", err)
	}
}
```

`internal/segment/finalise_test.go`:

```go
package segment

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"testing"
	"time"

	amp4 "github.com/abema/go-mp4"
)

// topLevel lists the top-level boxes of a file, with their sizes and offsets.
func topLevel(t *testing.T, b []byte) []box {
	t.Helper()
	var out []box
	for at := int64(0); at < int64(len(b)); {
		bx, err := readBox(b, 0, at, int64(len(b)))
		if err != nil {
			t.Fatalf("box at %d: %v", at, err)
		}
		if bx.end() > int64(len(b)) {
			t.Fatalf("%s at %d ends at %d, beyond the end of the file (%d)", bx.typ, at, bx.end(), len(b))
		}
		out = append(out, bx)
		at = bx.end()
	}
	return out
}

func types(bs []box) []string {
	var out []string
	for _, b := range bs {
		out = append(out, b.typ)
	}
	return out
}

// recordOne writes groups of the given sizes into one file and returns its
// Info.
func recordOne(t *testing.T, w *Writer, infos *[]Info, sizes ...int) Info {
	t.Helper()
	p := testParams(t)
	dts := int64(0)
	for _, n := range sizes {
		put(t, w, p, gop(dts, n))
		dts += int64(n) * (90000 / 10)
	}
	closeWriter(t, w)
	if len(*infos) != 1 {
		t.Fatalf("%d files written, want 1", len(*infos))
	}
	return (*infos)[0]
}

// A file being written is laid out with room for the final index before the
// first one (spec section 6.8, "While open").
func TestOpenFileReservesTheSlot(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	info := recordOne(t, w, infos, 10, 10)
	b, err := os.ReadFile(info.Path)
	if err != nil {
		t.Fatal(err)
	}
	top := topLevel(t, b)
	want := []string{"ftyp", "free", "free", "moov", "moof", "mdat", "moof", "mdat"}
	if got := types(top); !equalStrings(got, want) {
		t.Fatalf("boxes %v, want %v", got, want)
	}
	r := info.Record
	if r == nil {
		t.Fatal("no record for a file that is not damaged")
	}
	if top[1].size != r.SlotSize || top[2].size != 16 || r.FtypSize != top[0].size {
		t.Fatalf("slot %d, then %d; record says F=%d S=%d", top[1].size, top[2].size, r.FtypSize, r.SlotSize)
	}
	if r.SlotSize != DefaultSlot(time.Minute) || (r.FtypSize+r.SlotSize)%16 != 0 {
		t.Fatalf("slot %d bytes after an ftyp of %d: want %d and a multiple of 16", r.SlotSize, r.FtypSize, DefaultSlot(time.Minute))
	}
	if !bytes.Equal(b[top[1].start+8:top[1].end()], make([]byte, r.SlotSize-8)) {
		t.Fatal("the slot's payload is not zero bytes")
	}
	if !bytes.Equal(b[top[3].start:top[3].end()], r.Moov) || r.MoovAt() != top[3].start {
		t.Fatal("the record's first moov is not the one in the file")
	}
	if r.End != int64(len(b)) {
		t.Fatalf("record ends at %d, file at %d", r.End, len(b))
	}
	// The record says where each fragment's samples lie: just after the
	// moof and the mdat header.
	for i, run := range r.Tracks[0].Runs {
		moof, mdat := top[4+2*i], top[5+2*i]
		if run.Offset != mdat.start+8 || mdat.start != moof.end() {
			t.Fatalf("fragment %d: samples recorded at %d, mdat payload at %d", i, run.Offset, mdat.start+8)
		}
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// After the three writes the file is an ordinary MP4: ftyp, an index, the
// rest of the slot as a free box, and one mdat holding everything that was
// written, unmoved (spec section 6.8).
func TestFinaliseInPlace(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	info := recordOne(t, w, infos, 10, 10, 10)
	before, err := os.ReadFile(info.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err = Finalise(info.Path, info.Record); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(info.Path)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) != len(before) {
		t.Fatalf("finalising changed the size from %d to %d", len(before), len(b))
	}
	r := info.Record
	top := topLevel(t, b)
	if got := types(top); !equalStrings(got, []string{"ftyp", "moov", "free", "mdat"}) {
		t.Fatalf("boxes %v, want ftyp, moov, free, mdat", got)
	}
	mdat := top[3]
	if mdat.start != r.FtypSize+r.SlotSize || mdat.hdr != 16 || mdat.end() != int64(len(b)) {
		t.Fatalf("mdat at %d with a %d-byte header ends at %d; want at %d, 16, %d", mdat.start, mdat.hdr, mdat.end(), r.FtypSize+r.SlotSize, len(b))
	}
	if !bytes.Equal(b[mdat.start+16:], before[mdat.start+16:]) {
		t.Fatal("the first moov and the fragments did not stay as they were written")
	}
	if top[0].size != r.FtypSize || string(b[8:12]) != "isom" || binary.BigEndian.Uint32(b[12:]) != ftypMinor {
		t.Fatalf("ftyp %q minor %d", b[8:12], binary.BigEndian.Uint32(b[12:]))
	}
	for i, want := range []string{"isom", "iso2", "mp41", "mp42"} {
		if got := string(b[16+4*i : 20+4*i]); got != want {
			t.Fatalf("compatible brand %d is %q, want %q", i, got, want)
		}
	}
	if top[1].size+top[2].size != r.SlotSize {
		t.Fatal("index and filler do not fill the slot exactly")
	}

	// Read the index with a parser that is not ours.
	rd := bytes.NewReader(b)
	if mvex, _ := amp4.ExtractBox(rd, nil, amp4.BoxPath{amp4.BoxTypeMoov(), amp4.BoxTypeMvex()}); len(mvex) != 0 {
		t.Fatal("the final index still has an mvex")
	}
	stbl := amp4.BoxPath{amp4.BoxTypeMoov(), amp4.BoxTypeTrak(), amp4.BoxTypeMdia(), amp4.BoxTypeMinf(), amp4.BoxTypeStbl()}
	got, err := amp4.ExtractBoxesWithPayload(rd, nil, []amp4.BoxPath{
		append(append(amp4.BoxPath{}, stbl...), amp4.BoxTypeStss()),
		append(append(amp4.BoxPath{}, stbl...), amp4.BoxTypeStco()),
		append(append(amp4.BoxPath{}, stbl...), amp4.BoxTypeStsz()),
	})
	if err != nil || len(got) != 3 {
		t.Fatalf("%d of stss, stco, stsz found: %v", len(got), err)
	}
	// go-mp4 returns the boxes in file order, not in the order asked for.
	var stss *amp4.Stss
	var stco *amp4.Stco
	var stsz *amp4.Stsz
	for _, g := range got {
		switch p := g.Payload.(type) {
		case *amp4.Stss:
			stss = p
		case *amp4.Stco:
			stco = p
		case *amp4.Stsz:
			stsz = p
		}
	}
	if want := []uint32{1, 11, 21}; !equalU32(stss.SampleNumber, want) {
		t.Fatalf("keyframes %v, want %v", stss.SampleNumber, want)
	}
	for i, run := range r.Tracks[0].Runs {
		if int64(stco.ChunkOffset[i]) != run.Offset {
			t.Fatalf("chunk %d at %d, samples written at %d", i, stco.ChunkOffset[i], run.Offset)
		}
	}
	if n := stsz.SampleCount; n != 30 {
		t.Fatalf("%d samples, want 30", n)
	}
}

func equalU32(a, b []uint32) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// The three writes can be repeated: doing them again on a finished file
// leaves it byte for byte as it was (spec section 6.8).
func TestFinaliseTwiceChangesNothing(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	info := recordOne(t, w, infos, 10, 10)
	if err := Finalise(info.Path, info.Record); err != nil {
		t.Fatal(err)
	}
	once, _ := os.ReadFile(info.Path)
	if err := Finalise(info.Path, info.Record); err != nil {
		t.Fatal(err)
	}
	twice, _ := os.ReadFile(info.Path)
	if !bytes.Equal(once, twice) {
		t.Fatal("a second finalise changed the file")
	}
}

// When the index would not fit, the file is left untouched for the rewrite.
func TestFinaliseLeavesTheFileWhenTheIndexDoesNotFit(t *testing.T) {
	w, infos := newWriter(t, time.Hour)
	w.Slot = MinSlot
	// 20 groups of 900 pictures: 18,000 sample sizes alone take 72,000 bytes.
	sizes := make([]int, 20)
	for i := range sizes {
		sizes[i] = 900
	}
	info := recordOne(t, w, infos, sizes...)
	before, _ := os.ReadFile(info.Path)
	if err := Finalise(info.Path, info.Record); !errors.Is(err, ErrNoFit) {
		t.Fatalf("err = %v, want ErrNoFit", err)
	}
	after, _ := os.ReadFile(info.Path)
	if !bytes.Equal(before, after) {
		t.Fatal("the file was changed")
	}
}

// A file that has changed since its record was made is not touched.
func TestFinaliseRefusesAFileOfAnotherSize(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	info := recordOne(t, w, infos, 10)
	f, err := os.OpenFile(info.Path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.Write([]byte{0})
	f.Close()
	before, _ := os.ReadFile(info.Path)
	if err = Finalise(info.Path, info.Record); err == nil {
		t.Fatal("no error")
	}
	after, _ := os.ReadFile(info.Path)
	if !bytes.Equal(before, after) {
		t.Fatal("the file was changed")
	}
}

func TestDefaultSlot(t *testing.T) {
	cases := []struct {
		seg  time.Duration
		want int64
	}{
		{time.Second, MinSlot},
		{60 * time.Second, 122880},                  // 2 KiB x 60 = 120 KiB, a multiple of 4 KiB
		{61 * time.Second, 126976},                  // 122 KiB rounded up to 124 KiB
		{60*time.Second + time.Millisecond, 126976}, // a part second counts as a second
		{3 * time.Hour, MaxSlot},
	}
	for _, c := range cases {
		if got := DefaultSlot(c.seg); got != c.want {
			t.Errorf("DefaultSlot(%v) = %d, want %d", c.seg, got, c.want)
		}
	}
}

func TestSlotOutsideItsRangeIsRefused(t *testing.T) {
	for _, slot := range []int64{MinSlot - 4096, MaxSlot + 4096} {
		w, _ := newWriter(t, time.Minute)
		w.Slot = slot
		if err := w.WriteGOP(testParams(t), gop(0, 10), 0, false); err == nil {
			t.Errorf("slot of %d bytes accepted", slot)
		}
	}
}

// The index fits the slot exactly, or with room for the 8-byte header of a
// free box after it; anything in between would leave bytes no box can cover
// (spec section 6.8).
func TestIndexFitsTheSlotExactlyOrWithRoomForAFreeHeader(t *testing.T) {
	const s = 1000
	for m, want := range map[int64]bool{1000: true, 999: false, 993: false, 992: true, 100: true, 1001: false} {
		if got := fits(m, s); got != want {
			t.Errorf("index of %d bytes in a slot of %d: fits = %v, want %v", m, s, got, want)
		}
	}
}
```

- [ ] **Step 2: Run them and see the build fail**

```bash
go vet ./internal/segment/
```

Expected: the build fails with errors from this list: `undefined: box`, `undefined: readBox`, `undefined: Record`, `undefined: Sample`, `undefined: Finalise`, `undefined: DefaultSlot`, `info.Record undefined (type Info has no field or method Record)`.

- [ ] **Step 3: Write the code**

`internal/segment/box.go`:

```go
package segment

import (
	"encoding/binary"
	"fmt"
)

// box is an ISO base media file box found in a byte slice.
type box struct {
	typ   string
	start int64 // offset of the box's first byte
	size  int64 // whole box, header included
	hdr   int64 // header size: 8, or 16 for a 64-bit size
}

func (b box) end() int64          { return b.start + b.size }
func (b box) payloadStart() int64 { return b.start + b.hdr }

// errBox reports a box whose header cannot be right.
type errBox struct {
	at  int64
	why string
}

func (e errBox) Error() string { return fmt.Sprintf("segment: box at %d: %s", e.at, e.why) }

// readBox reads the header of the box starting at buf[at-base:], where base
// is the file offset of buf[0] and limit the file offset the box must not
// pass. A size of 0 ("to the end") is refused: no box wardreel reads may use
// it.
func readBox(buf []byte, base, at, limit int64) (box, error) {
	i := at - base
	if i < 0 || i+8 > int64(len(buf)) || at+8 > limit {
		return box{}, errBox{at, "header cut short"}
	}
	size := int64(binary.BigEndian.Uint32(buf[i:]))
	hdr := int64(8)
	switch size {
	case 0:
		return box{}, errBox{at, "size 0"}
	case 1:
		if i+16 > int64(len(buf)) || at+16 > limit {
			return box{}, errBox{at, "64-bit header cut short"}
		}
		u := binary.BigEndian.Uint64(buf[i+8:])
		if u > 1<<62 {
			return box{}, errBox{at, "size out of range"}
		}
		size, hdr = int64(u), 16
	}
	if size < hdr {
		return box{}, errBox{at, "size smaller than its header"}
	}
	return box{typ: string(buf[i+4 : i+8]), start: at, size: size, hdr: hdr}, nil
}

// children lists the boxes inside parent, which must lie wholly in buf. It
// fails if they do not fill the parent exactly.
func children(buf []byte, base int64, parent box) ([]box, error) {
	var out []box
	for at := parent.payloadStart(); at < parent.end(); {
		b, err := readBox(buf, base, at, parent.end())
		if err != nil {
			return nil, err
		}
		if b.end() > parent.end() {
			return nil, errBox{at, "ends beyond its parent " + parent.typ}
		}
		out = append(out, b)
		at = b.end()
	}
	return out, nil
}

// child returns the only box of the given type among bs.
func child(bs []box, typ string) (box, error) {
	found := -1
	for i, b := range bs {
		if b.typ == typ {
			if found >= 0 {
				return box{}, fmt.Errorf("segment: more than one %s box", typ)
			}
			found = i
		}
	}
	if found < 0 {
		return box{}, fmt.Errorf("segment: no %s box", typ)
	}
	return bs[found], nil
}

// mk builds a box from its type and payload parts.
func mk(typ string, parts ...[]byte) []byte {
	n := 8
	for _, p := range parts {
		n += len(p)
	}
	out := make([]byte, 8, n)
	binary.BigEndian.PutUint32(out, uint32(n))
	copy(out[4:], typ)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// u32 encodes values as big-endian 32-bit words.
func u32(vals ...uint32) []byte {
	out := make([]byte, 4*len(vals))
	for i, v := range vals {
		binary.BigEndian.PutUint32(out[4*i:], v)
	}
	return out
}

// u64 encodes values as big-endian 64-bit words.
func u64(vals ...uint64) []byte {
	out := make([]byte, 8*len(vals))
	for i, v := range vals {
		binary.BigEndian.PutUint64(out[8*i:], v)
	}
	return out
}

// freeHeader is the 8-byte header of a free box of the given whole size.
func freeHeader(size int64) []byte {
	return append(u32(uint32(size)), "free"...)
}

// mdat64Header is the 16-byte header of an mdat box with a 64-bit size.
func mdat64Header(size int64) []byte {
	return append(append(u32(1), "mdat"...), u64(uint64(size))...)
}
```

`internal/segment/record.go`:

```go
package segment

// Sample is one sample as it was written into a fragment.
type Sample struct {
	Size      uint32
	Duration  uint32 // in the track's timescale
	PTSOffset int32  // presentation time minus decode time
	Sync      bool   // a keyframe, by media.IsKeyframe for video
}

// Run is one track's samples in one fragment. Their data lies one after
// another in the file, starting at Offset.
type Run struct {
	BaseTime uint64 // decode time of the first sample (tfdt), track timescale
	Offset   int64  // file offset of the first sample's data
	Samples  []Sample
}

// Track is everything written for one track of a segment.
type Track struct {
	ID   uint32
	Runs []Run
}

// Record is what the recorder knows about a segment file it has written: the
// layout of the file's head and, for each track, every sample. The index of
// the finished file is built from it (BuildIndex), and recovery builds the
// same record from the file itself, so that the two indexes can be compared
// byte for byte.
type Record struct {
	FtypSize int64  // F: size of the ftyp box at offset 0
	SlotSize int64  // S: size of the slot box that follows it
	Moov     []byte // the first moov, with mvex, exactly as written
	Tracks   []Track
	End      int64 // file size when writing stopped
}

// MoovAt is the file offset of the first moov.
func (r *Record) MoovAt() int64 { return r.FtypSize + r.SlotSize + 16 }
```

`internal/segment/index.go`:

```go
package segment

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// ErrNoKeyframe is returned when a video track holds no keyframe. Such a
// file cannot be indexed for seeking (spec section 6.8).
var ErrNoKeyframe = errors.New("segment: a video track holds no keyframe")

// BuildIndex builds the moov of the finished file from a record (spec
// section 6.8, "The final index"). shift is added to every sample offset:
// 0 when the file is finalised in place, where nothing moves, and the
// distance the data moves when the file is rewritten.
//
// The same record always gives the same bytes. The codec description and
// handler of each track are copied from the first moov; everything that
// depends on the samples is built from the record. Creation and
// modification times are 0.
func BuildIndex(r *Record, shift int64) ([]byte, error) {
	moov, err := readBox(r.Moov, 0, 0, int64(len(r.Moov)))
	if err != nil || moov.typ != "moov" || moov.size != int64(len(r.Moov)) {
		return nil, fmt.Errorf("segment: the first moov is not a single moov box")
	}
	top, err := children(r.Moov, 0, moov)
	if err != nil {
		return nil, err
	}
	var mvhd []byte
	traks := map[uint32]box{}
	var order []uint32
	for _, b := range top {
		switch b.typ {
		case "mvhd":
			mvhd = r.Moov[b.start:b.end()]
		case "trak":
			id, err := trakID(r.Moov, b)
			if err != nil {
				return nil, err
			}
			traks[id] = b
			order = append(order, id)
		case "mvex":
		default:
			return nil, fmt.Errorf("segment: unexpected %s box in the first moov", b.typ)
		}
	}
	if len(mvhd) == 0 || mvhd[8] != 0 {
		return nil, fmt.Errorf("segment: the first moov has no version 0 mvhd")
	}
	movieScale := binary.BigEndian.Uint32(mvhd[20:])

	byID := map[uint32]*Track{}
	for i := range r.Tracks {
		byID[r.Tracks[i].ID] = &r.Tracks[i]
	}
	var trakBoxes [][]byte
	var movieDur uint64
	video := false
	for _, id := range order {
		t := byID[id]
		if t == nil || sampleCount(t) == 0 {
			continue // a track that never received a sample is left out
		}
		b, dur, isVideo, err := buildTrak(r.Moov, traks[id], t, movieScale, shift)
		if err != nil {
			return nil, fmt.Errorf("segment: track %d: %w", id, err)
		}
		video = video || isVideo
		movieDur = max(movieDur, dur)
		trakBoxes = append(trakBoxes, b)
	}
	if !video {
		return nil, fmt.Errorf("segment: no video track holds a picture")
	}
	for id := range byID {
		if _, ok := traks[id]; !ok {
			return nil, fmt.Errorf("segment: samples recorded for track %d, which the first moov does not describe", id)
		}
	}
	mv, err := header(mvhd, 24, movieDur)
	if err != nil {
		return nil, err
	}
	return mk("moov", append([][]byte{mv}, trakBoxes...)...), nil
}

func sampleCount(t *Track) int {
	n := 0
	for _, run := range t.Runs {
		n += len(run.Samples)
	}
	return n
}

// trakID reads the track ID from a trak's tkhd.
func trakID(buf []byte, trak box) (uint32, error) {
	kids, err := children(buf, 0, trak)
	if err != nil {
		return 0, err
	}
	tkhd, err := child(kids, "tkhd")
	if err != nil {
		return 0, err
	}
	if buf[tkhd.start+8] != 0 || tkhd.size < 32 {
		return 0, fmt.Errorf("segment: tkhd is not version 0")
	}
	return binary.BigEndian.Uint32(buf[tkhd.start+20:]), nil
}

// header copies a version 0 mvhd, tkhd or mdhd with its creation and
// modification times set to 0 and the duration at durAt set.
func header(b []byte, durAt int, dur uint64) ([]byte, error) {
	if b[8] != 0 {
		return nil, fmt.Errorf("segment: %s is not version 0", b[4:8])
	}
	if dur > math.MaxUint32 {
		return nil, fmt.Errorf("segment: %s duration %d does not fit 32 bits", b[4:8], dur)
	}
	out := append([]byte(nil), b...)
	copy(out[12:20], make([]byte, 8)) // creation and modification time
	binary.BigEndian.PutUint32(out[durAt:], uint32(dur))
	return out, nil
}

// toMovie converts a duration in the media timescale to the movie
// timescale, rounding up so that the last picture is never cut short.
func toMovie(d uint64, mediaScale, movieScale uint32) uint64 {
	return (d*uint64(movieScale) + uint64(mediaScale) - 1) / uint64(mediaScale)
}

// buildTrak builds one track's trak and returns it with its duration in the
// movie timescale and whether it is a video track.
func buildTrak(buf []byte, trak box, t *Track, movieScale uint32, shift int64) ([]byte, uint64, bool, error) {
	kids, err := children(buf, 0, trak)
	if err != nil {
		return nil, 0, false, err
	}
	var tkhd, mdia box
	for _, b := range kids {
		switch b.typ {
		case "tkhd":
			tkhd = b
		case "mdia":
			mdia = b
		default:
			return nil, 0, false, fmt.Errorf("unexpected %s box in trak", b.typ)
		}
	}
	if tkhd.typ == "" || mdia.typ == "" {
		return nil, 0, false, fmt.Errorf("trak lacks tkhd or mdia")
	}
	mkids, err := children(buf, 0, mdia)
	if err != nil {
		return nil, 0, false, err
	}
	mdhd, err := child(mkids, "mdhd")
	if err != nil {
		return nil, 0, false, err
	}
	hdlr, err := child(mkids, "hdlr")
	if err != nil {
		return nil, 0, false, err
	}
	minf, err := child(mkids, "minf")
	if err != nil {
		return nil, 0, false, err
	}
	if len(mkids) != 3 {
		return nil, 0, false, fmt.Errorf("mdia holds boxes other than mdhd, hdlr and minf")
	}
	if buf[mdhd.start+8] != 0 {
		return nil, 0, false, fmt.Errorf("mdhd is not version 0")
	}
	mediaScale := binary.BigEndian.Uint32(buf[mdhd.start+20:])
	if mediaScale == 0 {
		return nil, 0, false, fmt.Errorf("mdhd timescale is 0")
	}
	if hdlr.size < 20 {
		return nil, 0, false, fmt.Errorf("hdlr too short")
	}
	isVideo := string(buf[hdlr.start+16:hdlr.start+20]) == "vide"

	ikids, err := children(buf, 0, minf)
	if err != nil {
		return nil, 0, false, err
	}
	var minfParts [][]byte
	var stsd []byte
	for _, b := range ikids {
		if b.typ != "stbl" {
			minfParts = append(minfParts, buf[b.start:b.end()])
			continue
		}
		skids, err := children(buf, 0, b)
		if err != nil {
			return nil, 0, false, err
		}
		sd, err := child(skids, "stsd")
		if err != nil {
			return nil, 0, false, err
		}
		stsd = buf[sd.start:sd.end()]
	}
	if stsd == nil {
		return nil, 0, false, fmt.Errorf("minf has no stbl")
	}

	tables, mediaDur, firstBase, earliest, err := sampleTables(t, isVideo, shift)
	if err != nil {
		return nil, 0, false, err
	}
	minfParts = append(minfParts, mk("stbl", append([][]byte{stsd}, tables...)...))

	// The edit list: an empty edit places a track that starts after the
	// segment does; a normal edit starts the presentation at the first
	// picture shown when that is not media time 0.
	var edits []byte
	n := uint32(0)
	trackDur := toMovie(mediaDur, mediaScale, movieScale)
	if firstBase > 0 {
		empty := toMovie(firstBase, mediaScale, movieScale)
		if empty > math.MaxUint32 {
			return nil, 0, false, fmt.Errorf("start offset does not fit 32 bits")
		}
		edits = append(edits, u32(uint32(empty), math.MaxUint32, 0x10000)...)
		n++
		trackDur += empty
	}
	if firstBase > 0 || earliest != 0 {
		d := toMovie(mediaDur, mediaScale, movieScale)
		if d > math.MaxUint32 || earliest > math.MaxInt32 {
			return nil, 0, false, fmt.Errorf("edit does not fit 32 bits")
		}
		edits = append(edits, u32(uint32(d), uint32(earliest), 0x10000)...)
		n++
	}

	tk, err := header(buf[tkhd.start:tkhd.end()], 28, trackDur)
	if err != nil {
		return nil, 0, false, err
	}
	md, err := header(buf[mdhd.start:mdhd.end()], 24, mediaDur)
	if err != nil {
		return nil, 0, false, err
	}
	parts := [][]byte{tk}
	if n > 0 {
		parts = append(parts, mk("edts", mk("elst", u32(0, n), edits)))
	}
	parts = append(parts, mk("mdia", md, buf[hdlr.start:hdlr.end()], mk("minf", minfParts...)))
	return mk("trak", parts...), trackDur, isVideo, nil
}

// sampleTables builds stts, ctts, stss, stsc, stsz and stco (or co64) for a
// track. It also returns the track's media duration, the decode time at
// which it starts and the media time of its first picture shown.
func sampleTables(t *Track, isVideo bool, shift int64) (tables [][]byte, mediaDur, firstBase, earliest uint64, err error) {
	type flat struct {
		Sample
		dts uint64
	}
	var all []flat
	firstBase = t.Runs[0].BaseTime
	for k, run := range t.Runs {
		if run.BaseTime < firstBase {
			return nil, 0, 0, 0, fmt.Errorf("fragment %d starts before the track does", k)
		}
		dts := run.BaseTime
		for _, s := range run.Samples {
			all = append(all, flat{s, dts})
			dts += uint64(s.Duration)
		}
	}
	// Every sample keeps its decode time. Where a fragment starts later than
	// the samples before it end, the gap is carried by the duration of the
	// sample before it.
	for i := 0; i+1 < len(all); i++ {
		if all[i+1].dts <= all[i].dts {
			return nil, 0, 0, 0, fmt.Errorf("decode times do not increase at sample %d", i+2)
		}
		d := all[i+1].dts - all[i].dts
		if d > math.MaxUint32 {
			return nil, 0, 0, 0, fmt.Errorf("gap after sample %d does not fit 32 bits", i+1)
		}
		all[i].Duration = uint32(d)
	}
	last := all[len(all)-1]
	mediaDur = last.dts + uint64(last.Duration) - firstBase

	// Display offsets are stored as version 0 (not negative): when any is
	// negative, all are shifted up by the same amount.
	minOff := int64(0)
	for _, s := range all {
		minOff = min(minOff, int64(s.PTSOffset))
	}
	up := -minOff
	earliest = math.MaxUint64
	needCtts := false
	for _, s := range all {
		off := int64(s.PTSOffset) + up
		if off > math.MaxUint32 {
			return nil, 0, 0, 0, fmt.Errorf("display offset does not fit 32 bits")
		}
		needCtts = needCtts || off != 0
		earliest = min(earliest, s.dts-firstBase+uint64(off))
	}

	var stts []byte
	runs := uint32(0)
	for i := 0; i < len(all); {
		j := i
		for j < len(all) && all[j].Duration == all[i].Duration {
			j++
		}
		stts = append(stts, u32(uint32(j-i), all[i].Duration)...)
		runs++
		i = j
	}
	tables = append(tables, mk("stts", u32(0, runs), stts))

	if needCtts {
		var ctts []byte
		n := uint32(0)
		for i := 0; i < len(all); {
			j := i
			for j < len(all) && all[j].PTSOffset == all[i].PTSOffset {
				j++
			}
			ctts = append(ctts, u32(uint32(j-i), uint32(int64(all[i].PTSOffset)+up))...)
			n++
			i = j
		}
		tables = append(tables, mk("ctts", u32(0, n), ctts))
	}

	var stss []byte
	nsync, allSync := uint32(0), true
	for i, s := range all {
		if s.Sync {
			stss = append(stss, u32(uint32(i+1))...)
			nsync++
		} else {
			allSync = false
		}
	}
	if isVideo && nsync == 0 {
		return nil, 0, 0, 0, ErrNoKeyframe
	}
	// A video track always has a keyframe table, even when every picture is
	// a keyframe. Another track needs one only when some sample is not a
	// sync sample.
	if isVideo || !allSync {
		tables = append(tables, mk("stss", u32(0, nsync), stss))
	}

	var stsc []byte
	nstsc, prev := uint32(0), -1
	for i, run := range t.Runs {
		if len(run.Samples) == 0 {
			return nil, 0, 0, 0, fmt.Errorf("fragment %d holds no sample", i)
		}
		if len(run.Samples) != prev {
			stsc = append(stsc, u32(uint32(i+1), uint32(len(run.Samples)), 1)...)
			nstsc++
			prev = len(run.Samples)
		}
	}
	tables = append(tables, mk("stsc", u32(0, nstsc), stsc))

	stsz := u32(0, 0, uint32(len(all)))
	for _, s := range all {
		stsz = append(stsz, u32(s.Size)...)
	}
	tables = append(tables, mk("stsz", stsz))

	wide := false
	for _, run := range t.Runs {
		o := run.Offset + shift
		if o < 0 {
			return nil, 0, 0, 0, fmt.Errorf("sample offset %d is negative", o)
		}
		wide = wide || o > math.MaxUint32
	}
	var offs []byte
	for _, run := range t.Runs {
		if wide {
			offs = append(offs, u64(uint64(run.Offset+shift))...)
		} else {
			offs = append(offs, u32(uint32(run.Offset+shift))...)
		}
	}
	if wide {
		tables = append(tables, mk("co64", u32(0, uint32(len(t.Runs))), offs))
	} else {
		tables = append(tables, mk("stco", u32(0, uint32(len(t.Runs))), offs))
	}
	return tables, mediaDur, firstBase, earliest, nil
}
```

`internal/segment/finalise.go`:

```go
package segment

import (
	"errors"
	"fmt"
	"os"
)

// ErrNoFit is returned by Finalise when the index does not fit the slot. The
// file is untouched; it has to be rewritten instead (Rewrite).
var ErrNoFit = errors.New("segment: the index does not fit the slot")

// ftypMinor is the minor version of both the open and the finished ftyp.
// Spec section 6.8 does not set the finished one; keeping the open file's
// value means the third write changes only the brands.
const ftypMinor = 1

// finishedBrands are the brands of a finished file's ftyp, in order, repeated
// from the start when there is room for more (spec section 6.8, write 3).
var finishedBrands = [...]string{"isom", "iso2", "mp41", "mp42"}

// finishedFtyp is the ftyp of a finished file whose open ftyp was size bytes.
func finishedFtyp(size int64) []byte {
	payload := append([]byte("isom"), u32(ftypMinor)...)
	for i := 0; 8+int64(len(payload))+4 <= size; i++ {
		payload = append(payload, finishedBrands[i%len(finishedBrands)]...)
	}
	return mk("ftyp", payload)
}

// fits reports whether an index of m bytes can be written into a slot of s
// bytes: exactly, or with room for the header of a free box after it.
func fits(m, s int64) bool { return m == s || m <= s-8 }

// Finalise turns a segment file that is in the open layout into an ordinary
// MP4 in place (spec section 6.8, "Finalising"), by three writes, each
// followed by a sync:
//
//  1. the final moov, except its header, at F+8, then the header of a free
//     box filling the rest of the slot;
//  2. a 64-bit mdat header over the 16-byte free box, reaching to the end;
//  3. the finished ftyp and the moov header, over the ftyp and the slot's
//     header, in one write.
//
// Until the third write the file is still in the open layout. Because the
// same record always gives the same index, the writes can be repeated on a
// file where some of them have already been done.
//
// The file must end where the record says. When the index does not fit the
// slot, Finalise returns ErrNoFit and changes nothing.
func Finalise(path string, r *Record) error {
	moov, err := BuildIndex(r, 0)
	if err != nil {
		return err
	}
	if !fits(int64(len(moov)), r.SlotSize) {
		return ErrNoFit
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("segment: %w", err)
	}
	err = finalise(file, r, moov)
	if cerr := file.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("segment: %w", cerr)
	}
	return err
}

// write is one of the three finalising writes.
type write struct {
	at   int64
	data []byte
}

// finalWrites returns the three writes that finalise a file in place, in
// order, for an index that fits the slot.
func finalWrites(r *Record, moov []byte) ([]write, error) {
	m, f, s := int64(len(moov)), r.FtypSize, r.SlotSize
	first := append([]byte(nil), moov[8:]...)
	if m < s {
		first = append(first, freeHeader(s-m)...)
	}
	head := append(finishedFtyp(f), moov[:8]...)
	if int64(len(head)) != f+8 {
		return nil, fmt.Errorf("segment: ftyp of %d bytes cannot be rewritten", f)
	}
	return []write{
		{f + 8, first},
		{f + s, mdat64Header(r.End - (f + s))},
		{0, head},
	}, nil
}

func finalise(file *os.File, r *Record, moov []byte) error {
	st, err := file.Stat()
	if err != nil {
		return fmt.Errorf("segment: %w", err)
	}
	if st.Size() != r.End {
		return fmt.Errorf("segment: file is %d bytes, the record says %d", st.Size(), r.End)
	}
	writes, err := finalWrites(r, moov)
	if err != nil {
		return err
	}
	for _, w := range writes {
		if _, err := file.WriteAt(w.data, w.at); err != nil {
			return fmt.Errorf("segment: %w", err)
		}
		if err := file.Sync(); err != nil {
			return fmt.Errorf("segment: %w", err)
		}
	}
	return nil
}
```

Replace `internal/segment/writer.go` with:

```go
// Package segment writes keyframe groups to segment files and turns each
// finished segment into an ordinary MP4 (spec section 6.8).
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

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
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

// The slot reserved for the final index (spec section 6.8): by default 2 KiB
// for each second of the configured segment length, at least MinSlot,
// rounded up to 4 KiB. A configured size must lie within MinSlot and MaxSlot.
// These sizes have not been measured against real cameras; an index that
// does not fit is handled by rewriting the file.
const (
	MinSlot       = 64 << 10
	MaxSlot       = 16 << 20
	slotPerSecond = 2 << 10
)

// DefaultSlot is the slot size for a configured segment length, before the
// padding that aligns the box after it.
func DefaultSlot(segment time.Duration) int64 {
	s := int64(slotPerSecond) * int64((segment+time.Second-1)/time.Second)
	s = (s + 4095) / 4096 * 4096
	return min(max(s, MinSlot), MaxSlot)
}

// slotSize pads a slot so that it ends on a multiple of 16 bytes from the
// start of the file, where the 16-byte box after it begins.
func slotSize(ftyp, base int64) int64 { return base + (16-(ftyp+base)%16)%16 }

// State is where a segment is in its life (spec section 6.3).
type State int

// The states of a segment.
const (
	// Open: being written, or written and waiting to be finalised. The file
	// is in the open layout.
	Open State = iota
	// Closed: finalised; the file is an ordinary MP4.
	Closed
	// Unfinalised: finalising could not complete (no space, an I/O error).
	// The file is intact in the open layout and is tried again later.
	Unfinalised
	// Damaged: a write failed, or the file's contents are not understood.
	Damaged
)

func (s State) String() string {
	switch s {
	case Open:
		return "open"
	case Closed:
		return "closed"
	case Unfinalised:
		return "unfinalised"
	case Damaged:
		return "damaged"
	}
	return "unknown"
}

// Info describes a segment file.
type Info struct {
	Path     string
	Start    time.Time     // wall clock, UTC, when the file's first picture arrived
	Duration time.Duration // media time written
	Bytes    int64
	Fallback bool
	Damaged  bool  // a write or close failed; the file may end in a broken fragment
	Err      error // what failed, when Damaged is set

	// Record describes everything written to the file. It is set for a
	// file that is not damaged and is what finalising works from.
	Record *Record

	// State is Open or Damaged when the writer closes the file; finalising
	// moves it on.
	State State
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

	// Slot is the size reserved for the final index before padding, from
	// MinSlot to MaxSlot. Zero means DefaultSlot(MaxLen).
	Slot int64

	f            file
	info         Info
	params       media.Params
	startArrival time.Duration
	startDTS     int64
	endDTS       int64 // decode time at which the last picture written ends
	seq          uint32
	damaged      bool
	failure      error // what set damaged
	rec          *Record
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
		payload, err := h264.AVCC(u.NALUs).Marshal() // length-prefixed NAL units, for both codecs
		if err != nil {
			return fmt.Errorf("segment: %w", err)
		}
		// Whether a picture is a keyframe is decided from the picture, by the
		// rule recovery applies when it rebuilds the index.
		samples[i] = &fmp4.Sample{
			PTSOffset:       int32(u.PTS - u.DTS),
			IsNonSyncSample: !media.IsKeyframe(p.Codec, u.NALUs),
			Payload:         payload,
		}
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
	// The fragment is built in memory and written in one call, so that the
	// recorder knows where its samples lie without reading the file back.
	var buf seekablebuffer.Buffer
	if err = part.Marshal(&buf); err != nil {
		return fmt.Errorf("segment: %w", err)
	}
	frag := buf.Bytes()
	moof, err := readBox(frag, 0, 0, int64(len(frag)))
	if err != nil || moof.typ != "moof" {
		return fmt.Errorf("segment: the fragment does not start with a moof")
	}
	if _, err = w.f.Write(frag); err != nil {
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
	run := Run{BaseTime: part.Tracks[0].BaseTime, Offset: offset + moof.size + 8}
	for _, s := range samples {
		run.Samples = append(run.Samples, Sample{
			Size: uint32(len(s.Payload)), Duration: s.Duration, PTSOffset: s.PTSOffset, Sync: !s.IsNonSyncSample,
		})
	}
	w.rec.Tracks[0].Runs = append(w.rec.Tracks[0].Runs, run)
	w.rec.End = offset + int64(len(frag))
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
	rec, head, err := w.head(&init)
	if err == nil {
		_, err = f.Write(head)
	}
	if err != nil {
		f.Close()
		if rerr := remove(path); rerr != nil && w.OnClose != nil {
			// The file could not be taken away again: it exists, so it is reported.
			w.OnClose(Info{Path: path, Start: start, Fallback: w.Fallback, Damaged: true, Err: errors.Join(err, rerr), State: Damaged})
		}
		return fmt.Errorf("segment: %w", err)
	}
	w.f, w.params, w.seq, w.damaged, w.failure = f, p, 0, false, nil
	w.startArrival = first.Arrival
	w.startDTS, w.endDTS = first.DTS, first.DTS
	w.info = Info{Path: path, Start: start, Fallback: w.Fallback}
	w.rec = rec
	return nil
}

// head lays out the start of a new file (spec section 6.8, "While open"):
// ftyp, the slot (a free box of zero bytes), a free box of 16 bytes, and the
// first moov. It returns the bytes and the record they begin.
func (w *Writer) head(init *fmp4.Init) (*Record, []byte, error) {
	var buf seekablebuffer.Buffer
	if err := init.Marshal(&buf); err != nil {
		return nil, nil, err
	}
	b := buf.Bytes()
	ftyp, err := readBox(b, 0, 0, int64(len(b)))
	if err != nil || ftyp.typ != "ftyp" {
		return nil, nil, fmt.Errorf("segment: the header does not start with ftyp")
	}
	moov := b[ftyp.size:]
	if mb, err := readBox(moov, 0, 0, int64(len(moov))); err != nil || mb.typ != "moov" || mb.size != int64(len(moov)) {
		return nil, nil, fmt.Errorf("segment: the header is not ftyp followed by moov")
	}
	base := w.Slot
	if base == 0 {
		base = DefaultSlot(w.MaxLen)
	}
	if base < MinSlot || base > MaxSlot {
		return nil, nil, fmt.Errorf("segment: slot of %d bytes is outside %d to %d", base, MinSlot, MaxSlot)
	}
	slot := slotSize(ftyp.size, base)
	out := make([]byte, 0, ftyp.size+slot+16+int64(len(moov)))
	out = append(out, b[:ftyp.size]...)
	out = append(out, freeHeader(slot)...)
	out = append(out, make([]byte, slot-8)...)
	out = append(out, freeHeader(16)...)
	out = append(out, make([]byte, 8)...)
	out = append(out, moov...)
	rec := &Record{
		FtypSize: ftyp.size,
		SlotSize: slot,
		Moov:     append([]byte(nil), moov...),
		Tracks:   []Track{{ID: 1}},
		End:      int64(len(out)),
	}
	return rec, out, nil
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
			w.info.Bytes, w.info.Damaged, w.info.Err, w.info.State = size, true, rerr, Damaged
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
	if w.info.Damaged {
		w.info.State = Damaged
	} else {
		w.info.Record, w.info.State = w.rec, Open
	}
	w.rec = nil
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

- [ ] **Step 4: Run the tests**

The recorder and the command are run too: they use the new writer, still without finalising.

```bash
go build ./... && go vet ./... && test -z "$(gofmt -l .)"
go test ./internal/segment/ ./internal/record/ ./cmd/... -count=1
```

Expected (the recorder's tests take about 40 seconds):

```
ok  	github.com/ckir/wardreel/internal/segment
ok  	github.com/ckir/wardreel/internal/record
ok  	github.com/ckir/wardreel/cmd/wardreel
```

- [ ] **Step 5: Commit**

```bash
git add internal/segment
git commit -m "Write segments with a slot and finalise them in place"
```

---

### Task 7: Rewriting a segment whose index does not fit

When `Finalise` returns `ErrNoFit`, `FinaliseOrRewrite` rewrites the file as `ftyp | moov | mdat` through a temporary file in the same folder, after checking free space. The free-space check needs `golang.org/x/sys` directly.

**Files:**
- Create: `internal/segment/rewrite.go`, `freespace_unix.go`, `freespace_windows.go`, `rewrite_test.go`
- Modify: `go.mod` (by `go mod tidy`)

- [ ] **Step 1: Write the tests**

`internal/segment/rewrite_test.go`:

```go
package segment

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
)

// bigRecording writes 20 groups of 900 pictures with the smallest slot, so
// that the index cannot fit it. With allKeys every picture is a keyframe.
func bigRecording(t *testing.T, allKeys bool) Info {
	t.Helper()
	w, infos := newWriter(t, time.Hour)
	w.Slot = MinSlot
	p := testParams(t)
	dts := int64(0)
	for range 20 {
		units := gop(dts, 900)
		if allKeys {
			for i := range units {
				units[i].NALUs = [][]byte{{0x65, 0x88, 0x80}}
				units[i].Keyframe = true
			}
		}
		put(t, w, p, units)
		dts += 900 * (media.ClockRate / 10)
	}
	closeWriter(t, w)
	return (*infos)[0]
}

func noTmp(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path + TmpSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary file left behind: %v", err)
	}
}

func plenty(string) (uint64, error) { return 1 << 40, nil }

// An index that does not fit the slot is handled by rewriting the file into
// the finished layout with no unused box (spec section 6.8).
func TestRewriteWhenTheIndexDoesNotFit(t *testing.T) {
	for _, allKeys := range []bool{false, true} {
		info := bigRecording(t, allKeys)
		r := info.Record
		before, _ := os.ReadFile(info.Path)
		if err := FinaliseOrRewrite(context.Background(), info.Path, r, plenty); err != nil {
			t.Fatal(err)
		}
		noTmp(t, info.Path)
		b, _ := os.ReadFile(info.Path)
		top := topLevel(t, b)
		if got := types(top); !equalStrings(got, []string{"ftyp", "moov", "mdat"}) {
			t.Fatalf("all keyframes %v: boxes %v, want ftyp, moov, mdat", allKeys, got)
		}
		if top[1].size <= r.SlotSize {
			t.Fatalf("index of %d bytes would have fitted the %d-byte slot", top[1].size, r.SlotSize)
		}
		mdat := top[2]
		if mdat.hdr != 16 || !bytes.Equal(b[mdat.payloadStart():], before[r.MoovAt():]) {
			t.Fatal("the mdat does not hold the first moov and the fragments as written")
		}
	}
}

func TestRewriteNeedsFreeSpace(t *testing.T) {
	info := bigRecording(t, false)
	before, _ := os.ReadFile(info.Path)
	little := func(string) (uint64, error) { return uint64(len(before)) / 2, nil }
	err := FinaliseOrRewrite(context.Background(), info.Path, info.Record, little)
	if !errors.Is(err, ErrNoSpace) {
		t.Fatalf("err = %v, want ErrNoSpace", err)
	}
	after, _ := os.ReadFile(info.Path)
	if !bytes.Equal(before, after) {
		t.Fatal("the file was changed")
	}
	noTmp(t, info.Path)
	// It succeeds on a later try, once there is space.
	if err = FinaliseOrRewrite(context.Background(), info.Path, info.Record, plenty); err != nil {
		t.Fatal(err)
	}
}

// A rewrite can be abandoned (retention does this at the free-space floor):
// the temporary file goes and the segment is left as it was.
func TestCancelledRewriteLeavesTheFileAsItWas(t *testing.T) {
	info := bigRecording(t, false)
	before, _ := os.ReadFile(info.Path)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Rewrite(ctx, info.Path, info.Record, plenty); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	after, _ := os.ReadFile(info.Path)
	if !bytes.Equal(before, after) {
		t.Fatal("the file was changed")
	}
	noTmp(t, info.Path)
}
```

- [ ] **Step 2: Run them and see the build fail**

```bash
go vet ./internal/segment/
```

Expected: the build fails with errors from this list: `undefined: TmpSuffix`, `undefined: Rewrite`, `undefined: FinaliseOrRewrite`, `undefined: ErrNoSpace`.

- [ ] **Step 3: Write the code**

`internal/segment/rewrite.go`:

```go
package segment

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// ErrNoSpace is returned by Rewrite when the folder has less free space than
// the new file needs. Like any failed try, it leaves the segment
// unfinalised.
var ErrNoSpace = errors.New("segment: not enough free space to rewrite")

// FreeSpace reports how many bytes can still be written in a folder.
type FreeSpace func(dir string) (uint64, error)

// TmpSuffix is added to a segment's name for the file a rewrite builds.
const TmpSuffix = ".tmp"

// rewriteIndex builds the index for a rewritten file. The data moves by the
// difference between the index and the slot, and that difference depends on
// whether 64-bit offsets are needed, so it is settled by repeating.
func rewriteIndex(r *Record) ([]byte, error) {
	moov, err := BuildIndex(r, 0)
	if err != nil {
		return nil, err
	}
	for range 3 {
		next, err := BuildIndex(r, int64(len(moov))-r.SlotSize)
		if err != nil {
			return nil, err
		}
		if len(next) == len(moov) {
			return next, nil
		}
		moov = next
	}
	return nil, fmt.Errorf("segment: rewritten index size does not settle")
}

// Rewrite turns a segment whose index does not fit its slot into an ordinary
// MP4 of the finished layout without an unused box: ftyp, the index, then
// one 64-bit mdat holding everything from the first moov to the end of the
// old file, copied byte for byte (spec section 6.8). The new file is built
// beside the old one under the name with TmpSuffix added, synced, and
// renamed over it after the old file is closed; on any error, or when ctx is
// cancelled, the temporary file is deleted and the segment is left as it
// was.
func Rewrite(ctx context.Context, path string, r *Record, free FreeSpace) error {
	moov, err := rewriteIndex(r)
	if err != nil {
		return err
	}
	body := r.End - r.MoovAt()
	size := r.FtypSize + int64(len(moov)) + 16 + body
	if free != nil {
		n, err := free(filepath.Dir(path))
		if err != nil {
			return fmt.Errorf("segment: %w", err)
		}
		if n < uint64(size) {
			return fmt.Errorf("%w: %d bytes free, %d needed", ErrNoSpace, n, size)
		}
	}
	tmp := path + TmpSuffix
	if err = build(ctx, path, tmp, r, moov, body); err != nil {
		if rerr := os.Remove(tmp); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			err = errors.Join(err, rerr)
		}
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("segment: %w", err)
	}
	syncDir(filepath.Dir(path))
	return nil
}

// build writes the rewritten file to tmp and syncs it. The source is closed
// before it returns.
func build(ctx context.Context, path, tmp string, r *Record, moov []byte, body int64) error {
	src, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("segment: %w", err)
	}
	defer src.Close()
	st, err := src.Stat()
	if err != nil {
		return fmt.Errorf("segment: %w", err)
	}
	if st.Size() != r.End {
		return fmt.Errorf("segment: file is %d bytes, the record says %d", st.Size(), r.End)
	}
	dst, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("segment: %w", err)
	}
	head := append(append(finishedFtyp(r.FtypSize), moov...), mdat64Header(16+body)...)
	if _, err = dst.Write(head); err == nil {
		err = copyCtx(ctx, dst, io.NewSectionReader(src, r.MoovAt(), body))
	}
	if err == nil {
		err = dst.Sync()
	}
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("segment: %w", err)
	}
	return nil
}

// copyCtx copies in pieces, stopping when ctx is cancelled.
func copyCtx(ctx context.Context, dst io.Writer, src io.Reader) error {
	buf := make([]byte, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// syncDir makes a rename durable where the system allows a folder to be
// synced. Windows does not, and the error is ignored there and elsewhere:
// the rename has happened either way.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
}

// FinaliseOrRewrite finalises a segment in place, or rewrites it when its
// index does not fit the slot.
func FinaliseOrRewrite(ctx context.Context, path string, r *Record, free FreeSpace) error {
	err := Finalise(path, r)
	if errors.Is(err, ErrNoFit) {
		err = Rewrite(ctx, path, r, free)
	}
	return err
}
```

`internal/segment/freespace_unix.go`:

```go
//go:build unix

package segment

import "golang.org/x/sys/unix"

// DiskFree reports the bytes available to this user in the folder's file
// system.
func DiskFree(dir string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}
```

`internal/segment/freespace_windows.go`:

```go
package segment

import "golang.org/x/sys/windows"

// DiskFree reports the bytes available to this user in the folder's volume.
func DiskFree(dir string) (uint64, error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	var avail, total, free uint64
	if err = windows.GetDiskFreeSpaceEx(p, &avail, &total, &free); err != nil {
		return 0, err
	}
	return avail, nil
}
```

- [ ] **Step 4: Make `golang.org/x/sys` a direct dependency**

```bash
go mod tidy
git diff go.mod
```

Expected: `golang.org/x/sys v0.50.0` moves from the indirect block to the direct one, and nothing else changes.

- [ ] **Step 5: Run the tests, and vet for the other systems**

```bash
go build ./... && go vet ./... && test -z "$(gofmt -l .)"
GOOS=linux go vet ./internal/segment/ && GOOS=darwin go vet ./internal/segment/
go test ./internal/segment/ -count=1
```

Expected: both cross-system vets print nothing, then `ok  	github.com/ckir/wardreel/internal/segment`.

- [ ] **Step 6: Commit**

```bash
git add go.mod internal/segment
git commit -m "Rewrite a segment whose index does not fit the slot"
```

---

### Task 8: Classifying and repairing segment files

`Classify` reads a file and applies the five rules of spec 6.8 in order; `Repair` acts on the result (delete, cut and finalise, finalise again, or leave). Rules 2 to 4 accept only the boxes the recorder writes, by the grammar in `grammar.go`, and decide by content: there are no length limits. Rebuilding a record reads every fragment with the recorder's own reader (`frag.go`) and checks each keyframe flag against the picture by `media.IsKeyframe`. The tests break files in every way the spec names, many of them exhaustively (every size field, every cut point), and check that what is rebuilt equals byte for byte the index a normal close builds. They are the larger part of this task; the test for real video with B-frames needs FFmpeg.

This is the largest task. Its four code files call each other and its tests use all four, so it is not split.

**Files:**
- Create: `internal/segment/frag.go`, `grammar.go`, `classify.go`, `recover.go`, `classify_test.go`, `grammar_test.go`, `recover_test.go`, `realclip_test.go`

- [ ] **Step 1: Write the tests**

`internal/segment/classify_test.go`:

```go
package segment

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"testing"
	"time"
)

func classifyBytes(t *testing.T, b []byte) Classification {
	t.Helper()
	c, err := classify(reader{r: bytes.NewReader(b), size: int64(len(b))})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// sameIndex checks that a rebuilt record gives, byte for byte, the index a
// normal close gave (spec section 6.8).
func sameIndex(t *testing.T, c Classification, want []byte) {
	t.Helper()
	if c.Record == nil {
		t.Fatalf("%v: no record rebuilt", c)
	}
	got, err := BuildIndex(c.Record, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("rebuilt index (%d bytes) differs from the normal one (%d bytes)", len(got), len(want))
	}
}

func TestOpenFileIsRebuiltToTheNormalIndex(t *testing.T) {
	_, b, rec, idx := written(t)
	c := classifyBytes(t, b)
	if c.Class != ClassOpen || c.CutTo != 0 || len(c.Mismatches) != 0 {
		t.Fatalf("%v, cut %d, mismatches %v", c, c.CutTo, c.Mismatches)
	}
	sameIndex(t, c, idx)
	if c.Record.FtypSize != rec.FtypSize || c.Record.SlotSize != rec.SlotSize || c.Record.End != rec.End {
		t.Fatal("rebuilt layout differs from the recorder's")
	}
}

func TestFinishedFileIsClosed(t *testing.T) {
	path, _, rec, _ := written(t)
	if err := Finalise(path, rec); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if c := classifyBytes(t, b); c.Class != ClassClosed {
		t.Fatalf("%v", c)
	}
}

// A crash before, during or after each of the three writes leaves a file
// that recovery finalises to exactly the normal result (spec section 10).
func TestEveryCrashPointDuringFinalisingIsRecovered(t *testing.T) {
	_, b, rec, idx := written(t)
	writes, err := finalWrites(rec, idx)
	if err != nil {
		t.Fatal(err)
	}
	final := append([]byte(nil), b...)
	for _, w := range writes {
		copy(final[w.at:], w.data)
	}
	apply := func(n int, partial int) []byte {
		out := append([]byte(nil), b...)
		for i := 0; i < n; i++ {
			copy(out[writes[i].at:], writes[i].data)
		}
		if partial > 0 {
			copy(out[writes[n].at:], writes[n].data[:partial])
		}
		return out
	}
	cases := []struct {
		name string
		file []byte
		want Class
	}{
		{"before the first write", apply(0, 0), ClassOpen},
		{"during the first write", apply(0, 100), ClassOpen},
		{"after the first write", apply(1, 0), ClassOpen},
		{"during the second write", apply(1, 9), ClassInterrupted}, // rule 4: the box at F is still the slot
		{"after the second write", apply(2, 0), ClassInterrupted},
		{"during the third write: ftyp half done", apply(2, 20), ClassInterrupted},
		{"during the third write: slot header half done", apply(2, int(rec.FtypSize)+3), ClassInterrupted},
	}
	for _, c := range cases {
		got := classifyBytes(t, c.file)
		if got.Class != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
			continue
		}
		sameIndex(t, got, idx)
		if got.Record.SlotSize != rec.SlotSize {
			t.Errorf("%s: slot %d, want %d", c.name, got.Record.SlotSize, rec.SlotSize)
		}
		// Finalising from the rebuilt record gives the normal finished file.
		redone, err := finalWrites(got.Record, idx)
		if err != nil {
			t.Fatal(err)
		}
		out := append([]byte(nil), c.file...)
		for _, w := range redone {
			copy(out[w.at:], w.data)
		}
		if !bytes.Equal(out, final) {
			t.Errorf("%s: finalising again does not give the normal finished file", c.name)
		}
	}
	if got := classifyBytes(t, final); got.Class != ClassClosed {
		t.Errorf("after the third write: %v", got)
	}
}

// Rule 2: a crash while the file was being created.
func TestCreationStubs(t *testing.T) {
	_, b, rec, _ := written(t)
	F, S := rec.FtypSize, rec.SlotSize
	for _, n := range []int64{0, 1, F - 1, F, F + 3, F + 8, F + 9000, F + S, F + S + 7, F + S + 16, F + S + 20, rec.MoovAt() + 20} {
		if c := classifyBytes(t, b[:n]); c.Class != ClassStub {
			t.Errorf("file cut to %d bytes: %v, want stub", n, c)
		}
	}
	// Other bytes in the slot are not a missing end but damage.
	bad := append([]byte(nil), b[:F+9000]...)
	bad[F+100] = 1
	if c := classifyBytes(t, bad); c.Class != ClassDamaged {
		t.Errorf("non-zero slot byte: %v, want damaged", c)
	}
}

// Rule 3: a last fragment cut short is removed; the four shapes the spec
// lists, and nothing else.
func TestFragmentCutShortIsRemoved(t *testing.T) {
	_, b, rec, _ := written(t)
	runs := rec.Tracks[0].Runs
	lastMoof := runs[2].Offset - 8 // mdat header before the samples
	m, _ := readBox(b, 0, 0, int64(len(b)))
	_ = m
	moof, err := readBox(b, 0, func() int64 {
		// the moof of the last fragment starts where the second fragment's data ends
		end := runs[1].Offset
		for _, s := range runs[1].Samples {
			end += int64(s.Size)
		}
		return end
	}(), int64(len(b)))
	if err != nil || moof.typ != "moof" {
		t.Fatalf("last moof not found: %v", err)
	}
	_ = lastMoof
	two := moof.start // the file as it was with two fragments
	for _, n := range []int64{two + 5, two + 40, moof.end(), moof.end() + 6, moof.end() + 8, moof.end() + 50} {
		c := classifyBytes(t, b[:n])
		if c.Class != ClassOpen || c.CutTo != two {
			t.Errorf("file cut to %d bytes: %v, cut to %d; want open, cut to %d", n, c, c.CutTo, two)
		}
	}
}

// Damage inside the file, not at its end, is never cut or deleted.
func TestDamageInTheMiddleIsKept(t *testing.T) {
	_, b, rec, _ := written(t)
	runs := rec.Tracks[0].Runs
	// The first fragment's moof follows the first moov.
	moofAt := rec.MoovAt() + int64(len(rec.Moov))
	cases := map[string]func([]byte){
		"moof size grown": func(x []byte) { binary.BigEndian.PutUint32(x[moofAt:], binary.BigEndian.Uint32(x[moofAt:])+4) },
		"mdat size shrunk": func(x []byte) {
			at := runs[0].Offset - 8
			binary.BigEndian.PutUint32(x[at:], binary.BigEndian.Uint32(x[at:])-1)
		},
		"first moov size grown": func(x []byte) {
			at := rec.MoovAt()
			binary.BigEndian.PutUint32(x[at:], binary.BigEndian.Uint32(x[at:])+16)
		},
		"slot size changed": func(x []byte) {
			binary.BigEndian.PutUint32(x[rec.FtypSize:], uint32(rec.SlotSize+16))
		},
		"ftyp size changed": func(x []byte) { binary.BigEndian.PutUint32(x[0:], uint32(rec.FtypSize+4)) },
	}
	for name, mutate := range cases {
		x := append([]byte(nil), b...)
		mutate(x)
		if c := classifyBytes(t, x); c.Class != ClassDamaged {
			t.Errorf("%s: %v, want damaged", name, c)
		}
	}
}

// A keyframe flag in the fragments that disagrees with the picture: the
// picture decides, and the disagreement is reported.
func TestKeyframeFlagThatDisagreesWithThePicture(t *testing.T) {
	_, b, rec, idx := written(t)
	// Make the first picture's mdat payload a non-IDR slice (type 1): its
	// trun still calls it a sync sample.
	at := rec.Tracks[0].Runs[0].Offset
	x := append([]byte(nil), b...)
	x[at+4] = 0x41
	c := classifyBytes(t, x)
	if c.Class != ClassOpen || len(c.Mismatches) != 1 || c.Mismatches[0] != 1 {
		t.Fatalf("%v mismatches %v, want open with picture 1", c, c.Mismatches)
	}
	got, _ := BuildIndex(c.Record, 0)
	if bytes.Equal(got, idx) {
		t.Fatal("the index still calls picture 1 a keyframe")
	}
}

// A plain fragmented file, as the record command wrote before this format
// existed, is damaged (rule 5).
func TestPlainFragmentedFileIsDamaged(t *testing.T) {
	_, b, rec, _ := written(t)
	plain := append(append([]byte(nil), b[:rec.FtypSize]...), b[rec.MoovAt():]...)
	if c := classifyBytes(t, plain); c.Class != ClassDamaged {
		t.Fatalf("%v, want damaged", c)
	}
}

// finishedBytes records three groups, finalises the file and returns its
// bytes with the offset of the index.
func finishedBytes(t *testing.T) ([]byte, *Record) {
	t.Helper()
	path, _, rec, _ := written(t)
	if err := Finalise(path, rec); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b, rec
}

// A finished file is closed only if it is exactly the finished layout (rule
// 1); anything else that looks finished is damaged and left alone.
func TestFinishedLookalikesAreDamaged(t *testing.T) {
	b, rec := finishedBytes(t)
	stco := bytes.Index(b, []byte("stco"))
	if stco < 0 {
		t.Fatal("no stco")
	}
	cases := map[string][]byte{
		// the mdat must end exactly at the end of the file
		"one byte appended": append(append([]byte(nil), b...), 0),
		// only the brands of a finished ftyp
		"a foreign brand": func() []byte {
			x := append([]byte(nil), b...)
			copy(x[16:20], "avc1")
			return x
		}(),
	}
	_ = rec
	for name, x := range cases {
		if c := classifyBytes(t, x); c.Class != ClassDamaged {
			t.Errorf("%s: %v, want damaged", name, c)
		}
	}
}

// A first moov whose size field has become huge makes the file end "before
// the first moov is complete"; but its boxes end where the grammar allows
// nothing to end, so it is damage, not a stub to delete (rule 2). A file of
// 100 KiB after the slot; a small file is among TestOneChangedSizeFieldIsDamage.
func TestHugeFirstMoovSizeIsNotAStub(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	units := gop(0, 10)
	for i := range units {
		big := make([]byte, 10<<10) // 10 pictures of 10 KiB: 100 KiB after the slot
		big[0] = units[i].NALUs[0][0]
		units[i].NALUs = [][]byte{big}
	}
	put(t, w, testParams(t), units)
	closeWriter(t, w)
	info := (*infos)[0]
	x, err := os.ReadFile(info.Path)
	if err != nil {
		t.Fatal(err)
	}
	binary.BigEndian.PutUint32(x[info.Record.MoovAt():], 0x7fffffff)
	if c := classifyBytes(t, x); c.Class != ClassDamaged {
		t.Fatalf("%v, want damaged", c)
	}
}

// A moof whose size runs past the end of the file, with over 1 MiB of the
// file after it, is damage, not a fragment cut short (rule 3): its first
// trun's data offset no longer matches its size.
func TestGrownMoofWithMuchAfterItIsDamage(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	p := testParams(t)
	units := gop(0, 12)
	for i := range units {
		big := make([]byte, 120<<10) // 12 pictures of 120 KiB: over 1 MiB a fragment
		big[0] = units[i].NALUs[0][0]
		units[i].NALUs = [][]byte{big}
	}
	put(t, w, p, units)
	put(t, w, p, gop(12*9000, 10))
	closeWriter(t, w)
	info := (*infos)[0]
	b, err := os.ReadFile(info.Path)
	if err != nil {
		t.Fatal(err)
	}
	at := info.Record.MoovAt() + int64(len(info.Record.Moov)) // the first moof
	binary.BigEndian.PutUint32(b[at:], uint32(int64(len(b))-at+100))
	if c := classifyBytes(t, b); c.Class != ClassDamaged {
		t.Fatalf("%v, want damaged", c)
	}
}

// A file rewritten because its index did not fit the slot is classified as
// closed (spec section 6.8).
func TestRewrittenFileIsClosed(t *testing.T) {
	for _, allKeys := range []bool{false, true} {
		info := bigRecording(t, allKeys)
		if err := FinaliseOrRewrite(context.Background(), info.Path, info.Record, plenty); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(info.Path)
		if err != nil {
			t.Fatal(err)
		}
		if c := classifyBytes(t, b); c.Class != ClassClosed {
			t.Fatalf("all keyframes %v: rewritten file is %v, want closed", allKeys, c)
		}
	}
}
```

`internal/segment/grammar_test.go`:

```go
package segment

import (
	"encoding/binary"
	"testing"
)

// kidsOf returns the bytes of each child of the whole box b.
func kidsOf(t *testing.T, b []byte) [][]byte {
	t.Helper()
	top, err := readBox(b, 0, 0, int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	kids, err := children(b, 0, top)
	if err != nil {
		t.Fatal(err)
	}
	var out [][]byte
	for _, k := range kids {
		out = append(out, append([]byte(nil), b[k.start:k.end()]...))
	}
	return out
}

// rebox builds a box of the given type from whole children.
func rebox(typ string, kids ...[]byte) []byte { return mk(typ, kids...) }

// withKid returns box b with its i-th child replaced by k.
func withKid(t *testing.T, b []byte, i int, k []byte) []byte {
	t.Helper()
	kids := kidsOf(t, b)
	kids[i] = k
	return rebox(string(b[4:8]), kids...)
}

// changed returns a copy of b with the 32-bit word at at set to v.
func changed(b []byte, at int, v uint32) []byte {
	x := append([]byte(nil), b...)
	binary.BigEndian.PutUint32(x[at:], v)
	return x
}

// The grammar of "The boxes recovery reads" (spec section 6.8), checked
// directly on boxes as the recorder writes them and on boxes that depart
// from it in one way each. At the level of a whole file some of these are
// also caught by later checks; here each check is shown to work by itself.
func TestGrammar(t *testing.T) {
	_, b, rec, _ := written(t)
	moov := rec.Moov
	at := fragmentStarts(t, b)[0]
	moof := append([]byte(nil), b[at:at+int64(binary.BigEndian.Uint32(b[at:]))]...)
	if _, err := checkBox("moov", moov, maxFirstMoov); err != nil {
		t.Fatalf("the recorder's first moov: %v", err)
	}
	if _, err := checkMoof(moof); err != nil {
		t.Fatalf("the recorder's moof: %v", err)
	}

	mk := kidsOf(t, moov) // mvhd, trak, mvex
	trak := mk[1]
	mdia := kidsOf(t, trak)[1]
	minf := kidsOf(t, mdia)[2]
	stbl := kidsOf(t, minf)[2]
	sk := kidsOf(t, stbl) // stsd, stts, stsc, stsz, stco
	// stbl -> minf -> mdia -> trak -> moov, with one stbl child replaced
	withStbl := func(i int, k []byte) []byte {
		s := withKid(t, stbl, i, k)
		m := withKid(t, minf, 2, s)
		d := withKid(t, mdia, 2, m)
		return rebox("moov", mk[0], withKid(t, trak, 1, d), mk[2])
	}
	big := func() []byte {
		// a sample description padded past 256 KiB, sizes made to agree
		entry := append(append([]byte(nil), sk[0][16:]...), make([]byte, 300<<10)...)
		binary.BigEndian.PutUint32(entry, uint32(len(entry)))
		stsd := append(append([]byte(nil), sk[0][8:16]...), entry...)
		return withStbl(0, mk2("stsd", stsd))
	}()
	mf := kidsOf(t, moof)  // mfhd, traf
	tk := kidsOf(t, mf[1]) // tfhd, tfdt, trun
	withTraf := func(i int, k []byte) []byte {
		return rebox("moof", mf[0], withKid(t, mf[1], i, k))
	}
	trex := kidsOf(t, mk[2])[0]

	bad := map[string]struct {
		typ string
		b   []byte
	}{
		"two mvex":                         {"moov", rebox("moov", mk[0], mk[1], mk[2], mk[2])},
		"two mvhd":                         {"moov", rebox("moov", mk[0], mk[0], mk[1], mk[2])},
		"a trak after the mvex":            {"moov", rebox("moov", mk[0], mk[1], mk[2], mk[1])},
		"no trak":                          {"moov", rebox("moov", mk[0], mk[2])},
		"two trex for one track":           {"moov", rebox("moov", mk[0], mk[1], rebox("mvex", trex, trex))},
		"an stsd with two descriptions":    {"moov", withStbl(0, changed(sk[0], 12, 2))},
		"an stsd whose entry is too short": {"moov", withStbl(0, changed(sk[0], 16, uint32(len(sk[0])-20)))},
		"an stts with an entry":            {"moov", withStbl(1, changed(sk[1], 12, 1))},
		"an stsz with a sample size":       {"moov", withStbl(3, changed(sk[3], 12, 100))},
		"an stsz with entries":             {"moov", withStbl(3, changed(sk[3], 16, 1))},
		"a first moov over 256 KiB":        {"moov", big},
		"a tfhd with another flag":         {"moof", withTraf(0, changed(tk[0], 8, 0x020001))},
		"a tfdt of version 0":              {"moof", withTraf(1, changed(tk[1], 8, 0))},
		"a trun of version 0":              {"moof", withTraf(2, changed(tk[2], 8, binary.BigEndian.Uint32(tk[2][8:])&0xffffff))},
		"a trun with a sample too many":    {"moof", withTraf(2, changed(tk[2], 12, binary.BigEndian.Uint32(tk[2][12:])+1))},
		"a trun without sizes":             {"moof", withTraf(2, changed(tk[2], 8, 0x01000501))},
		"a trun without sizes, cut short":  {"moof", changed(withTraf(2, changed(tk[2], 8, 0x01000501)), 0, uint32(len(moof)+100))[:len(moof)-len(tk[2])+14]},
		"a byte after the mvex, cut short": {"moov", append(changed(moov, 0, uint32(len(moov)+20)), 0)},
		"a data offset one byte out":       {"moof", withTraf(2, changed(tk[2], 16, binary.BigEndian.Uint32(tk[2][16:])+1))},
		"a moof with no traf":              {"moof", rebox("moof", mf[0])},
		"bytes left over in a moof":        {"moof", append(changed(moof, 0, uint32(len(moof)+4)), 0, 0, 0, 0)},
	}
	for name, c := range bad {
		var err error
		if c.typ == "moof" {
			_, err = checkMoof(c.b)
		} else {
			_, err = checkBox(c.typ, c.b, maxFirstMoov)
		}
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A box larger than the room around it.
	if _, err := checkBox("moof", moof, int64(len(moof))-1); err == nil {
		t.Error("a moof larger than its room: accepted")
	}
}

// mk2 builds a full box from a payload that already holds version and
// flags.
func mk2(typ string, payload []byte) []byte { return mk(typ, payload) }

// The bytes of a header cut short must be able to begin a header the
// grammar allows there.
func TestHeaderBegins(t *testing.T) {
	traf := []string{"traf"}
	for _, c := range []struct {
		h    []byte
		room int64
		want bool
	}{
		{[]byte{}, 100, true},
		{[]byte{0}, 100, true},
		{[]byte{0, 0, 0}, 100, true},
		{[]byte{0, 0, 0, 7}, 100, false},   // smaller than a header
		{[]byte{0, 0, 0, 8}, 100, true},    // the smallest box
		{[]byte{0, 0, 0, 101}, 100, false}, // larger than the room
		{[]byte{0, 0, 0, 100}, 100, true},
		{[]byte{0xff, 0xff}, 100, false},
		{[]byte{0, 0, 0, 50, 't', 'r'}, 100, true},
		{[]byte{0, 0, 0, 50, 't', 'x'}, 100, false},
		{[]byte{0, 0, 0, 50, 't', 'r', 'a'}, 100, true},
	} {
		if got := headerBegins(c.h, traf, c.room); got != c.want {
			t.Errorf("% x in %d bytes: %v, want %v", c.h, c.room, got, c.want)
		}
	}
	// Where the grammar allows no box at all (after the mvex of a first
	// moov), no bytes can begin one.
	if headerBegins([]byte{0}, nil, 100) {
		t.Error("a header begun where no box is allowed: accepted")
	}
}

// A file cut inside a header of its head is a stub only if the bytes present
// can begin the header the recorder writes there (rule 2).
func TestCutHeadHeaderMustBeginTheRecordersHeader(t *testing.T) {
	_, b, rec, _ := written(t)
	F := rec.FtypSize
	at := rec.MoovAt()
	for name, x := range map[string][]byte{
		"a slot size over 16 MiB":     append(append([]byte(nil), b[:F]...), 0x7f, 0xff),
		"a slot size under 64 KiB":    append(append([]byte(nil), b[:F]...), 0, 0, 0),
		"a slot that is not free":     append(append([]byte(nil), b[:F+4]...), 'm', 'd'),
		"a first moov over 256 KiB":   append(append([]byte(nil), b[:at]...), 0x7f, 0xff),
		"a first moov that is a moof": append(append([]byte(nil), b[:at+4]...), 'm', 'o', 'o', 'f'),
		"a 16-byte box that is not": func() []byte {
			x := append([]byte(nil), b[:at-6]...)
			x[at-16+3]++
			return x
		}(),
	} {
		if c := classifyBytes(t, x); c.Class == ClassStub {
			t.Errorf("%s: %v, want not a stub", name, c)
		}
	}
	// The sizes the recorder can write: a slot that ends on a multiple of 16.
	for _, s := range []int64{MinSlot, rec.SlotSize, MaxSlot} {
		h := append(append([]byte(nil), b[:F]...), u32(uint32(slotSize(F, s)))[:3]...)
		if c := classifyBytes(t, h); c.Class != ClassStub {
			t.Errorf("slot of %d bytes cut in its header: %v, want stub", s, c)
		}
	}
}
```

`internal/segment/recover_test.go`:

```go
package segment

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
)

// grammarHeaders lists the offsets of the box headers in an open file that
// the grammar of spec section 6.8 walks: the top-level boxes, and every box
// inside the first moov and inside each moof, except inside a dinf or an
// stsd, whose contents the grammar does not check.
func grammarHeaders(t *testing.T, b []byte) []int64 {
	t.Helper()
	walked := map[string]bool{"moov": true, "trak": true, "mdia": true, "minf": true, "stbl": true, "mvex": true, "moof": true, "traf": true}
	var out []int64
	var walk func(p box)
	walk = func(p box) {
		kids, err := children(b, 0, p)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range kids {
			out = append(out, k.start)
			if walked[k.typ] {
				walk(k)
			}
		}
	}
	walk(box{typ: "file", start: 0, size: int64(len(b)), hdr: 0})
	return out
}

// writtenWithAudio builds an open file of three fragments that each hold a
// video and an audio track fragment, as fmp4.Part writes them, and returns
// its bytes and the index of the whole file. (The writer records video only
// so far; this file is laid out by the same rules.)
func writtenWithAudio(t *testing.T) []byte {
	t.Helper()
	moov := firstMoov(t, true)
	F := int64(len(openFtyp))
	S := slotSize(F, MinSlot)
	b := append([]byte(nil), openFtyp...)
	b = append(b, freeHeader(S)...)
	b = append(b, make([]byte, S-8)...)
	b = append(b, openSixteen...)
	b = append(b, moov...)
	for g := range 3 {
		var video, audio []*fmp4.Sample
		for i, u := range gop(0, 5) {
			payload, err := h264.AVCC(u.NALUs).Marshal()
			if err != nil {
				t.Fatal(err)
			}
			video = append(video, &fmp4.Sample{Duration: 9000, IsNonSyncSample: i > 0, Payload: payload})
			audio = append(audio, &fmp4.Sample{Duration: 960, Payload: []byte{1, 2, 3, 4, 5, 6}})
		}
		part := fmp4.Part{SequenceNumber: uint32(g), Tracks: []*fmp4.PartTrack{
			{ID: 1, BaseTime: uint64(g * 45000), Samples: video},
			{ID: 2, BaseTime: uint64(g * 4800), Samples: audio},
		}}
		var buf seekablebuffer.Buffer
		if err := part.Marshal(&buf); err != nil {
			t.Fatal(err)
		}
		b = append(b, buf.Bytes()...)
	}
	return b
}

// fragmentStarts lists the offsets of the moof boxes of an open file.
func fragmentStarts(t *testing.T, b []byte) []int64 {
	t.Helper()
	kids, err := children(b, 0, box{typ: "file", start: 0, size: int64(len(b)), hdr: 0})
	if err != nil {
		t.Fatal(err)
	}
	var out []int64
	for _, k := range kids {
		if k.typ == "moof" {
			out = append(out, k.start)
		}
	}
	return out
}

// One changed size field anywhere the grammar reads, in a file far shorter
// than the length limits the spec once used, is damage: recovery neither
// deletes the file, nor cuts it, nor finalises it (spec section 6.8, rules
// 2 to 4; section 10). The first moov's size changed to reach exactly the
// end of the file, and the 16-byte box's size, are among the cases.
func TestOneChangedSizeFieldIsDamage(t *testing.T) {
	_, b, _, _ := written(t)
	n := 0
	for _, at := range grammarHeaders(t, b) {
		orig := binary.BigEndian.Uint32(b[at:])
		for _, v := range []uint32{0, 1, 7, orig - 1, orig + 1, orig - 4, orig + 4, orig + 16, orig - 16,
			uint32(int64(len(b)) - at), uint32(int64(len(b)) - at + 100), 0x7fffffff} {
			if v == orig {
				continue
			}
			x := append([]byte(nil), b...)
			binary.BigEndian.PutUint32(x[at:], v)
			n++
			if c := classifyBytes(t, x); c.Class != ClassDamaged {
				t.Errorf("size at %d (%q) changed from %d to %d: %v, want damaged", at, b[at+4:at+8], orig, v, c)
			}
		}
	}
	if n < 300 {
		t.Fatalf("only %d cases", n)
	}
}

// A file cut at any byte of its head or of its first moov was left by a
// crash during creation (rule 2): deleted.
func TestEveryCutOfTheHeadIsAStub(t *testing.T) {
	_, b, rec, _ := written(t)
	F, S := rec.FtypSize, rec.SlotSize
	moovEnd := rec.MoovAt() + int64(len(rec.Moov))
	var cuts []int64
	for n := int64(0); n < F+24; n++ {
		cuts = append(cuts, n)
	}
	for n := F + S - 8; n < moovEnd; n++ {
		cuts = append(cuts, n)
	}
	cuts = append(cuts, F+S/2)
	for _, n := range cuts {
		if c := classifyBytes(t, b[:n]); c.Class != ClassStub || c.Rule != 2 {
			t.Errorf("file cut to %d bytes: %v (rule %d), want stub", n, c, c.Rule)
		}
	}
}

// A file cut at any byte of its last fragment loses only that fragment
// (rule 3); cut at any byte of its first fragment it holds no complete
// fragment and is deleted.
func TestEveryCutOfAFragmentRemovesOnlyThatFragment(t *testing.T) {
	_, b, _, _ := written(t)
	starts := fragmentStarts(t, b)
	if len(starts) != 3 {
		t.Fatalf("%d fragments", len(starts))
	}
	for n := starts[2] + 1; n < int64(len(b)); n++ {
		c := classifyBytes(t, b[:n])
		if c.Class != ClassOpen || c.CutTo != starts[2] || c.Rule != 3 {
			t.Fatalf("file cut to %d bytes: %v, cut to %d; want open, cut to %d", n, c, c.CutTo, starts[2])
		}
	}
	for n := starts[0] + 1; n < starts[1]; n++ {
		if c := classifyBytes(t, b[:n]); c.Class != ClassEmpty {
			t.Fatalf("file cut to %d bytes: %v, want empty", n, c)
		}
	}
}

// The bytes left of a header cut short must begin a header the grammar
// allows at that place; anything else is damage, not a crash.
func TestCutHeaderThatBeginsNoAllowedBoxIsDamage(t *testing.T) {
	_, b, _, _ := written(t)
	last := fragmentStarts(t, b)[2]
	traf := last + 8 + 16 // after the moof header and the mfhd
	cases := map[string]func() []byte{
		"a type that is not traf": func() []byte {
			x := append([]byte(nil), b[:traf+6]...)
			x[traf+5] = 'x' // "tx"
			return x
		},
		"a size larger than the room in the moof": func() []byte {
			x := append([]byte(nil), b[:traf+2]...)
			x[traf], x[traf+1] = 0xff, 0xff
			return x
		},
		"a moof header that is not one": func() []byte {
			x := append([]byte(nil), b[:last+6]...)
			x[last+4], x[last+5] = 'm', 'd' // "md", not "mo"
			return x
		},
		"an mdat header of the wrong size": func() []byte {
			at := last + 208
			x := append([]byte(nil), b[:at+3]...)
			x[at+3-1]++
			return x
		},
	}
	for name, mk := range cases {
		if c := classifyBytes(t, mk()); c.Class != ClassDamaged {
			t.Errorf("%s: %v, want damaged", name, c)
		}
	}
}

// After a power cut a file can be longer than what reached the disc, the
// rest reading as zeros: they are removed, and the file is finalised to the
// normal result (rule 3).
func TestZeroTailIsRemoved(t *testing.T) {
	path, b, rec, idx := written(t)
	for _, n := range []int{1, 7, 8, 4096, 3 << 20} {
		x := append(append([]byte(nil), b...), make([]byte, n)...)
		c := classifyBytes(t, x)
		if c.Class != ClassOpen || c.CutTo != int64(len(b)) || c.Reason == "" {
			t.Fatalf("%d zero bytes: %v, cut to %d; want open, cut to %d", n, c, c.CutTo, len(b))
		}
		sameIndex(t, c, idx)
	}
	// Repaired on disc: the file is the one finalising would have made.
	want := filepath.Join(t.TempDir(), "want.mp4")
	if err := os.WriteFile(want, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Finalise(want, rec); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(append([]byte(nil), b...), make([]byte, 4096)...), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Classify(path)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := Repair(context.Background(), path, c, nil); err != nil || out != Finalised {
		t.Fatalf("Repair: %v, %v", out, err)
	}
	got, _ := os.ReadFile(path)
	exp, _ := os.ReadFile(want)
	if !bytes.Equal(got, exp) {
		t.Fatal("the repaired file differs from the normally finished one")
	}
}

// Zeros are looked for only where a fragment would begin: the last bytes of
// an mdat may be zero.
func TestZerosAtTheEndOfAnMdatAreKept(t *testing.T) {
	_, b, rec, idx := written(t)
	x := append([]byte(nil), b...)
	x[len(x)-1], x[len(x)-2] = 0, 0 // the last picture's payload, after its NAL unit header
	c := classifyBytes(t, x)
	if c.Class != ClassOpen || c.CutTo != 0 {
		t.Fatalf("%v, cut to %d; want open, not cut", c, c.CutTo)
	}
	if c.Record.End != rec.End {
		t.Fatalf("end %d, want %d", c.Record.End, rec.End)
	}
	sameIndex(t, c, idx)
}

// Zeros in place of a fragment that is followed by an intact one are damage
// (spec section 12).
func TestZerosInPlaceOfAFragmentAreDamage(t *testing.T) {
	_, b, _, _ := written(t)
	s := fragmentStarts(t, b)
	x := append([]byte(nil), b...)
	clear(x[s[1]:s[2]])
	if c := classifyBytes(t, x); c.Class != ClassDamaged {
		t.Fatalf("%v, want damaged", c)
	}
	// So are zeros followed by anything other than zeros at the end.
	y := append(append([]byte(nil), b...), make([]byte, 100)...)
	y[len(y)-1] = 1
	if c := classifyBytes(t, y); c.Class != ClassDamaged {
		t.Fatalf("zeros then a byte: %v, want damaged", c)
	}
}

// The first trun's data offset is always the moof's size plus 8, so a moof
// whose size field grew past the end of a small file is not taken for a
// fragment cut short (spec section 6.8, "The boxes recovery reads").
func TestGrownMoofInASmallFileIsDamage(t *testing.T) {
	_, b, _, _ := written(t)
	for i, at := range fragmentStarts(t, b) {
		x := append([]byte(nil), b...)
		binary.BigEndian.PutUint32(x[at:], uint32(int64(len(x))-at+50))
		if c := classifyBytes(t, x); c.Class != ClassDamaged {
			t.Errorf("fragment %d: %v, want damaged", i+1, c)
		}
	}
}

// The second traf of a moof carries its own data offset; only the first is
// tied to the moof's size. A file with audio is classified like one without.
func TestFileWithAudioIsRebuilt(t *testing.T) {
	b := writtenWithAudio(t)
	c := classifyBytes(t, b)
	if c.Class != ClassOpen || len(c.Record.Tracks) != 2 {
		t.Fatalf("%v, want open with two tracks", c)
	}
	for _, tr := range c.Record.Tracks {
		if len(tr.Runs) != 3 {
			t.Fatalf("track %d: %d runs, want 3", tr.ID, len(tr.Runs))
		}
	}
	s := fragmentStarts(t, b)
	last := s[len(s)-1]
	for n := last + 1; n < int64(len(b)); n++ {
		c = classifyBytes(t, b[:n])
		if c.Class != ClassOpen || c.CutTo != last {
			t.Fatalf("cut to %d in the last fragment: %v, cut to %d", n, c, c.CutTo)
		}
	}
	for _, at := range grammarHeaders(t, b) {
		x := append([]byte(nil), b...)
		binary.BigEndian.PutUint32(x[at:], binary.BigEndian.Uint32(x[at:])+4)
		if c := classifyBytes(t, x); c.Class != ClassDamaged {
			t.Errorf("size at %d (%q) grown by 4: %v, want damaged", at, b[at+4:at+8], c)
		}
	}
}

// Rule 4 takes the first moov from where the slot's own header says only if
// the bytes at F+8 are the start of the final index (the mvhd's size and
// type) and the 16 bytes after the slot are those of the open layout or of
// the second write. An open file whose 16-byte box is damaged is therefore
// not finalised.
func TestRuleFourGuards(t *testing.T) {
	path, b, rec, idx := written(t)
	F, S := rec.FtypSize, rec.SlotSize
	x := append([]byte(nil), b...)
	binary.BigEndian.PutUint32(x[F+S:], 24) // the 16-byte box's size changed
	if err := os.WriteFile(path, x, 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Classify(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Class != ClassDamaged {
		t.Fatalf("16-byte box changed: %v, want damaged", c)
	}
	if out, err := Repair(context.Background(), path, c, nil); err != nil || out != Untouched {
		t.Fatalf("Repair: %v, %v", out, err)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, x) {
		t.Fatal("a damaged file was modified")
	}

	// After the first write, the guard holds and a changed 16-byte box
	// (one the second write did not make) is still damage.
	writes, err := finalWrites(rec, idx)
	if err != nil {
		t.Fatal(err)
	}
	one := append([]byte(nil), b...)
	copy(one[writes[0].at:], writes[0].data)
	two := append([]byte(nil), one...)
	copy(two[writes[1].at:], writes[1].data)
	// The free header the file was created with, then the size the second
	// write would have put there.
	mixed := func(f []byte) []byte {
		y := append([]byte(nil), f...)
		copy(y[F+S+8:], mdat64Header(int64(len(y)) - (F + S))[8:])
		return y
	}
	cases := map[string]struct {
		file []byte
		want Class
	}{
		"first write done, 16-byte box as created":     {one, ClassOpen},
		"second write done":                            {two, ClassInterrupted},
		"second write done, then a byte of it changed": {func() []byte { y := append([]byte(nil), two...); y[F+S+15]++; return y }(), ClassDamaged},
		// The slot path refuses it, but the scan finds the second write's
		// header, and finalising again restores the index area.
		"second write done, the mvhd header changed": {func() []byte { y := append([]byte(nil), two...); y[F+8+3]++; return y }(), ClassInterrupted},
		// The 16 bytes after the slot a mixture the scan cannot find: the
		// slot path is taken only once the first write has put the mvhd
		// header at F+8.
		"16 bytes mixed, first write done": {mixed(one), ClassInterrupted},
		"16 bytes mixed, no first write":   {mixed(b), ClassDamaged},
	}
	for name, cs := range cases {
		if c := classifyBytes(t, cs.file); c.Class != cs.want {
			t.Errorf("%s: %v, want %v", name, c, cs.want)
		}
	}
}

// The index is built before anything is cut: a file whose index cannot be
// built is damaged and is not modified, even when its end would be cut.
func TestIndexIsBuiltBeforeTheCut(t *testing.T) {
	path, b, _, _ := written(t)
	s := fragmentStarts(t, b)
	x := append([]byte(nil), b[:s[2]+100]...) // the last fragment cut short
	// The second fragment's decode time set back to 0: the grammar accepts
	// it, the index rules do not.
	tfdt := s[1] + 8 + 16 + 8 + 16
	if string(x[tfdt+4:tfdt+8]) != "tfdt" {
		t.Fatalf("no tfdt at %d", tfdt)
	}
	binary.BigEndian.PutUint64(x[tfdt+12:], 0)
	if err := os.WriteFile(path, x, 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Classify(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Class != ClassDamaged || c.Record != nil {
		t.Fatalf("%v, want damaged", c)
	}
	if out, err := Repair(context.Background(), path, c, nil); err != nil || out != Untouched {
		t.Fatalf("Repair: %v, %v", out, err)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, x) {
		t.Fatal("the file was modified")
	}
}

// failAt reads like r but fails the first read that covers offset bad; a
// read after that succeeds, as after a passing fault, so that a read error
// ignored by the classifier would go unnoticed.
type failAt struct {
	r      *bytes.Reader
	bad    int64
	failed *bool
}

func (f failAt) ReadAt(p []byte, at int64) (int, error) {
	if !*f.failed && at <= f.bad && f.bad < at+int64(len(p)) {
		*f.failed = true
		return 0, errors.New("the disc refused the read")
	}
	return f.r.ReadAt(p, at)
}

// A read error, at whatever point the reading had reached, is not a
// classification: Classify reports it, and the file is not yet classified.
func TestReadErrorIsNotAClassification(t *testing.T) {
	_, b, rec, _ := written(t)
	s := fragmentStarts(t, b)
	pic := rec.Tracks[0].Runs[1].Offset + 4 // a NAL unit header of a picture
	F, S := rec.FtypSize, rec.SlotSize
	fin, _ := finishedBytes(t)
	cases := []struct {
		name string
		file []byte
		bad  int64
	}{
		{"its first bytes", b, 0},
		{"the slot header", b, F + 2},
		{"the first moov", b, rec.MoovAt() + 100},
		{"a fragment's moof", b, s[1] + 40},
		{"a picture", b, pic},
		{"a creation stub's slot", b[:F+S/2], F + 100},
		{"a finished file's index", fin, F + 20},
	}
	for _, cs := range cases {
		failed := false
		c, err := classify(reader{r: failAt{bytes.NewReader(cs.file), cs.bad, &failed}, size: int64(len(cs.file))})
		var re ReadError
		if !failed || !errors.As(err, &re) {
			t.Errorf("read error in %s (made: %v): %v, %v; want a ReadError", cs.name, failed, c, err)
		}
	}
	// Classify on a file that cannot be opened reports a ReadError too.
	if _, err := Classify(filepath.Join(t.TempDir(), "gone.mp4")); !errors.As(err, new(ReadError)) {
		t.Errorf("missing file: %v, want a ReadError", err)
	}
}

// An open file that ends just after a complete first moov that departs from
// the grammar is not taken for an open file with no fragment, which would be
// deleted: rule 3 does not fit, and it is damaged.
func TestUngrammaticalFirstMoovAloneIsNotDeleted(t *testing.T) {
	_, b, rec, _ := written(t)
	end := rec.MoovAt() + int64(len(rec.Moov))
	stts := bytes.Index(b[rec.MoovAt():end], []byte("stts"))
	if stts < 0 {
		t.Fatal("no stts")
	}
	x := append([]byte(nil), b[:end]...)
	binary.BigEndian.PutUint32(x[rec.MoovAt()+int64(stts)+8:], 1) // an entry in the stts
	if c := classifyBytes(t, x); c.Class != ClassDamaged {
		t.Fatalf("%v, want damaged", c)
	}
	if c := classifyBytes(t, b[:end]); c.Class != ClassEmpty {
		t.Fatalf("the same file intact: %v, want empty", c)
	}
}

// A file finalised in place whose index area alone was damaged does not fit
// rule 1; it fits rule 4, and finalising it again restores exactly the
// finished file (spec section 6.8).
func TestDamagedFinalIndexIsRestored(t *testing.T) {
	fin, rec := finishedBytes(t)
	F := rec.FtypSize
	moov := fin[F : F+int64(binary.BigEndian.Uint32(fin[F:]))]
	trak := int64(bytes.Index(moov, []byte("trak"))) - 4
	stco := int64(bytes.Index(moov, []byte("stco"))) - 4
	if trak < 0 || stco < 0 {
		t.Fatal("no trak or stco in the final index")
	}
	cases := map[string]func([]byte){
		"a trak's size":             func(x []byte) { binary.BigEndian.PutUint32(x[F+trak:], binary.BigEndian.Uint32(x[F+trak:])+8) },
		"a chunk outside the mdat":  func(x []byte) { binary.BigEndian.PutUint32(x[F+stco+16:], uint32(len(x))) },
		"the free box after it":     func(x []byte) { x[F+int64(len(moov))+3]++ },
		"the final moov's own size": func(x []byte) { binary.BigEndian.PutUint32(x[F:], 9) },
	}
	for name, mutate := range cases {
		path := filepath.Join(t.TempDir(), "seg.mp4")
		x := append([]byte(nil), fin...)
		mutate(x)
		if err := os.WriteFile(path, x, 0o644); err != nil {
			t.Fatal(err)
		}
		c, err := Classify(path)
		if err != nil {
			t.Fatal(err)
		}
		if c.Class != ClassInterrupted || c.Rule != 4 {
			t.Errorf("%s: %v (rule %d), want interrupted by rule 4", name, c, c.Rule)
			continue
		}
		if out, err := Repair(context.Background(), path, c, nil); err != nil || out != Finalised {
			t.Fatalf("%s: Repair: %v, %v", name, out, err)
		}
		if got, _ := os.ReadFile(path); !bytes.Equal(got, fin) {
			t.Errorf("%s: finalising again does not restore the finished file", name)
		}
	}
}

// The head the recorder writes on creation, followed only by zero bytes
// where the first moov should be: one to three of them can begin a moov
// header and the file is a stub (rule 2); four or more give a size of 0,
// which begins none, and the file is damaged and kept. (Pinned as the spec
// reads; an open question for the plan review.)
func TestHeadFollowedByZerosAlone(t *testing.T) {
	_, b, rec, _ := written(t)
	head := b[:rec.MoovAt()]
	for _, n := range []int{1, 3} {
		if c := classifyBytes(t, append(append([]byte(nil), head...), make([]byte, n)...)); c.Class != ClassStub {
			t.Errorf("%d zero bytes: %v, want stub", n, c)
		}
	}
	for _, n := range []int{4, 8, 4096} {
		if c := classifyBytes(t, append(append([]byte(nil), head...), make([]byte, n)...)); c.Class != ClassDamaged {
			t.Errorf("%d zero bytes: %v, want damaged", n, c)
		}
	}
}

// Each classification names the rule that applied, for the log.
func TestClassificationNamesItsRule(t *testing.T) {
	_, b, rec, idx := written(t)
	fin, _ := finishedBytes(t)
	writes, err := finalWrites(rec, idx)
	if err != nil {
		t.Fatal(err)
	}
	two := append([]byte(nil), b...)
	for _, w := range writes[:2] {
		copy(two[w.at:], w.data)
	}
	starts := fragmentStarts(t, b)
	for _, cs := range []struct {
		file []byte
		rule int
		want Class
	}{
		{fin, 1, ClassClosed},
		{b[:100], 2, ClassStub},
		{b, 3, ClassOpen},
		{b[:starts[0]+10], 3, ClassEmpty},
		{two, 4, ClassInterrupted},
		{[]byte("not a segment at all, but long enough to be read"), 5, ClassDamaged},
	} {
		c := classifyBytes(t, cs.file)
		if c.Class != cs.want || c.Rule != cs.rule {
			t.Errorf("%v rule %d, want %v rule %d", c, c.Rule, cs.want, cs.rule)
		}
	}
}

func ExampleClassification() {
	c := Classification{Class: ClassOpen, Rule: 3, Reason: "a moof cut short at 1000, 40 bytes", CutTo: 1000}
	fmt.Println(c, c.Rule)
	// Output: open (a moof cut short at 1000, 40 bytes) 3
}

func TestRepairActsOnEachClass(t *testing.T) {
	ctx := context.Background()
	_, b, rec, idx := written(t)
	dir := t.TempDir()
	file := func(name string, data []byte) string {
		p := dir + "/" + name
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	run := func(p string) (Outcome, Classification) {
		c, err := Classify(p)
		if err != nil {
			t.Fatal(err)
		}
		out, err := Repair(ctx, p, c, plenty)
		if err != nil {
			t.Fatal(err)
		}
		return out, c
	}

	stub := file("stub.mp4", b[:rec.FtypSize+100])
	if out, _ := run(stub); out != Deleted {
		t.Errorf("stub: %v", out)
	}
	if _, err := os.Stat(stub); !errors.Is(err, os.ErrNotExist) {
		t.Error("stub not deleted")
	}

	empty := file("empty.mp4", b[:rec.MoovAt()+int64(len(rec.Moov))+20])
	if out, c := run(empty); out != Deleted || c.Class != ClassEmpty {
		t.Errorf("open file with no complete fragment: %v %v", out, c)
	}

	cut := file("cut.mp4", append(append([]byte(nil), b...), 0, 0, 0))
	out, c := run(cut)
	if out != Finalised || c.CutTo != int64(len(b)) {
		t.Errorf("open file with three stray bytes: %v, cut to %d", out, c.CutTo)
	}
	got, _ := os.ReadFile(cut)
	if cc := classifyBytes(t, got); cc.Class != ClassClosed {
		t.Errorf("after repair: %v", cc)
	}
	mvAt := rec.FtypSize + 8
	if !bytes.Equal(got[mvAt:rec.FtypSize+int64(len(idx))], idx[8:]) {
		t.Error("repaired file does not carry the normal index")
	}

	bad := append([]byte(nil), b...)
	bad[rec.MoovAt()+int64(len(rec.Moov))+3]++ // the first moof's size
	damagedFile := file("damaged.mp4", bad)
	if out, c := run(damagedFile); out != Untouched || c.Class != ClassDamaged {
		t.Errorf("damaged: %v %v", out, c)
	}
	if after, _ := os.ReadFile(damagedFile); !bytes.Equal(after, bad) {
		t.Error("damaged file was modified")
	}
}
```

`internal/segment/realclip_test.go`:

```go
package segment

import (
	"bytes"
	"os"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/testclip"
)

// accessUnits splits an Annex-B file with an access unit delimiter before
// every picture into access units of NAL units, delimiters left out.
func accessUnits(t *testing.T, path string, codec media.Codec) [][][]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var nalus [][]byte
	start := -1
	for i := 0; i+3 <= len(b); i++ {
		if b[i] == 0 && b[i+1] == 0 && b[i+2] == 1 {
			if start >= 0 {
				end := i
				if end > start && b[end-1] == 0 {
					end--
				}
				nalus = append(nalus, b[start:end])
			}
			start = i + 3
			i += 2
		}
	}
	nalus = append(nalus, b[start:])
	aud := byte(9)
	if codec == media.H265 {
		aud = 35
	}
	var aus [][][]byte
	for _, n := range nalus {
		if media.NALUType(codec, n) == aud {
			aus = append(aus, nil)
			continue
		}
		aus[len(aus)-1] = append(aus[len(aus)-1], n)
	}
	return aus
}

// recordClip writes a real clip through the writer, one group per keyframe,
// as ingest and the ring buffer would hand it over, into one file.
func recordClip(t *testing.T, codec media.Codec, o testclip.CodedOptions) Info {
	t.Helper()
	clip := testclip.MakeCoded(t, codec, o)
	aus := accessUnits(t, clip.Path, codec)
	if len(aus) != len(clip.Times) {
		t.Fatalf("%d access units, %d times", len(aus), len(clip.Times))
	}
	p := media.Params{Codec: codec}
	for _, n := range aus[0] {
		switch typ := media.NALUType(codec, n); {
		case codec == media.H264 && typ == 7, codec == media.H265 && typ == 33:
			p.SPS = n
		case codec == media.H264 && typ == 8, codec == media.H265 && typ == 34:
			p.PPS = n
		case codec == media.H265 && typ == 32:
			p.VPS = n
		}
	}
	base := clip.Times[0].DTS
	units := make([]media.Unit, len(aus))
	for i, au := range aus {
		d, pt := clip.Times[i].DTS-base, clip.Times[i].PTS-base
		units[i] = media.Unit{Arrival: ticks(d), PTS: pt, DTS: d, NALUs: au, Keyframe: media.IsKeyframe(codec, au)}
	}
	w, infos := newWriter(t, time.Hour)
	for i := 0; i < len(units); {
		j := i + 1
		for j < len(units) && !units[j].Keyframe {
			j++
		}
		next, has := int64(0), j < len(units)
		if has {
			next = units[j].DTS
		}
		if err := w.WriteGOP(p, units[i:j], next, has); err != nil {
			t.Fatal(err)
		}
		i = j
	}
	closeWriter(t, w)
	if len(*infos) != 1 {
		t.Fatalf("%d files, want 1", len(*infos))
	}
	return (*infos)[0]
}

// A file rebuilt from its contents gets, byte for byte, the index a normal
// close gives it (spec section 6.8), for real H.264 and H.265 video with
// B-frames, and for a clip of keyframes only, whose fragments carry no
// per-picture flags.
func TestRebuiltIndexEqualsTheNormalOneForRealVideo(t *testing.T) {
	cases := []struct {
		name  string
		codec media.Codec
		o     testclip.CodedOptions
	}{
		{"H.264 with B-frames", media.H264, testclip.CodedOptions{Seconds: 3, GOP: 10, BFrames: 2}},
		{"H.265 with B-frames", media.H265, testclip.CodedOptions{Seconds: 3, GOP: 10, BFrames: 2}},
		{"H.264 keyframes only", media.H264, testclip.CodedOptions{Seconds: 2, GOP: 1}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			info := recordClip(t, c.codec, c.o)
			want, err := BuildIndex(info.Record, 0)
			if err != nil {
				t.Fatal(err)
			}
			got, err := Classify(info.Path)
			if err != nil {
				t.Fatal(err)
			}
			if got.Class != ClassOpen || len(got.Mismatches) != 0 {
				t.Fatalf("%v, mismatches %v", got, got.Mismatches)
			}
			idx, err := BuildIndex(got.Record, 0)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(idx, want) {
				t.Fatalf("rebuilt index (%d bytes) differs from the normal one (%d bytes)", len(idx), len(want))
			}
			// And it is the index of the video: FFmpeg reads every picture
			// back, in order, once finalised.
			if err := Finalise(info.Path, info.Record); err != nil {
				t.Fatal(err)
			}
			nums := testclip.Numbers(t, info.Path)
			for k, n := range nums {
				if n != k {
					t.Fatalf("picture %d carries number %d; numbers %v", k, n, nums)
				}
			}
			if len(nums) != c.o.Seconds*10 {
				t.Fatalf("%d pictures, want %d", len(nums), c.o.Seconds*10)
			}
		})
	}
}
```

- [ ] **Step 2: Run them and see the build fail**

```bash
go vet ./internal/segment/
```

Expected: the build fails with errors from this list: `undefined: Classification`, `undefined: Class`, `undefined: ClassClosed`, `undefined: ClassOpen`, `undefined: classify`, `undefined: reader`.

- [ ] **Step 3: Write the code**

`internal/segment/frag.go`:

```go
package segment

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/ckir/wardreel/internal/media"
)

// reader reads a segment file by offset.
type reader struct {
	r    io.ReaderAt
	size int64
}

// ReadError is returned by Classify when the file could not be read, at
// whatever point the reading had reached: the file is left as it is and is
// not yet classified (spec section 6.8).
type ReadError struct{ Err error }

func (e ReadError) Error() string { return fmt.Sprintf("segment: read: %v", e.Err) }
func (e ReadError) Unwrap() error { return e.Err }

// isRead reports whether err is a failure to read the file, as opposed to
// contents that are not as expected.
func isRead(err error) bool {
	var re ReadError
	return errors.As(err, &re)
}

func (rd reader) bytes(at, n int64) ([]byte, error) {
	if at < 0 || n < 0 || at+n > rd.size {
		return nil, fmt.Errorf("segment: read of %d bytes at %d is beyond the end (%d)", n, at, rd.size)
	}
	b := make([]byte, n)
	if n == 0 {
		return b, nil // ReadAt may report the end of the file for nothing read
	}
	if _, err := rd.r.ReadAt(b, at); err != nil {
		return nil, ReadError{err}
	}
	return b, nil
}

// boxAt reads the header of the box at the given offset. The box may extend
// beyond the end of the file; callers decide what that means.
func (rd reader) boxAt(at int64) (box, error) {
	n := min(int64(16), rd.size-at)
	if n < 8 {
		return box{}, errBox{at, "header cut short"}
	}
	h, err := rd.bytes(at, n)
	if err != nil {
		return box{}, err
	}
	return readBox(h, at, at, at+n)
}

// trackInfo is what recovery needs from the first moov about one track.
type trackInfo struct {
	id       uint32
	video    bool
	codec    media.Codec // for video
	defFlags uint32      // trex default sample flags
}

// moovTracks reads the tracks a first moov describes, in order, with the
// defaults of its mvex. The moov must describe a fragmented file.
func moovTracks(moov []byte) ([]trackInfo, error) {
	top, err := readBox(moov, 0, 0, int64(len(moov)))
	if err != nil || top.typ != "moov" || top.size != int64(len(moov)) {
		return nil, fmt.Errorf("segment: not a moov")
	}
	kids, err := children(moov, 0, top)
	if err != nil {
		return nil, err
	}
	var tracks []trackInfo
	var mvex box
	for _, b := range kids {
		switch b.typ {
		case "trak":
			ti, err := trakInfo(moov, b)
			if err != nil {
				return nil, err
			}
			tracks = append(tracks, ti)
		case "mvex":
			mvex = b
		}
	}
	if mvex.typ == "" {
		return nil, fmt.Errorf("segment: the first moov has no mvex")
	}
	ex, err := children(moov, 0, mvex)
	if err != nil {
		return nil, err
	}
	for _, b := range ex {
		if b.typ != "trex" {
			continue
		}
		if b.size < 32 {
			return nil, fmt.Errorf("segment: trex too short")
		}
		p := moov[b.start+12 : b.end()]
		id := binary.BigEndian.Uint32(p)
		for i := range tracks {
			if tracks[i].id == id {
				tracks[i].defFlags = binary.BigEndian.Uint32(p[16:])
			}
		}
	}
	if len(tracks) == 0 {
		return nil, fmt.Errorf("segment: the first moov has no track")
	}
	return tracks, nil
}

func trakInfo(moov []byte, trak box) (trackInfo, error) {
	id, err := trakID(moov, trak)
	if err != nil {
		return trackInfo{}, err
	}
	ti := trackInfo{id: id}
	path := []string{"mdia", "minf", "stbl", "stsd"}
	b := trak
	kids, err := children(moov, 0, b)
	for _, typ := range path {
		if err != nil {
			return trackInfo{}, err
		}
		if typ == "minf" {
			hdlr, herr := child(kids, "hdlr")
			if herr != nil || hdlr.size < 20 {
				return trackInfo{}, fmt.Errorf("segment: track %d has no usable hdlr", id)
			}
			ti.video = string(moov[hdlr.start+16:hdlr.start+20]) == "vide"
		}
		if b, err = child(kids, typ); err != nil {
			return trackInfo{}, err
		}
		if typ != "stsd" {
			kids, err = children(moov, 0, b)
		}
	}
	// stsd: full box header, entry count, then the first sample entry.
	if b.size < 24 {
		return trackInfo{}, fmt.Errorf("segment: track %d has an empty stsd", id)
	}
	if ti.video {
		switch string(moov[b.start+20 : b.start+24]) {
		case "avc1", "avc3":
			ti.codec = media.H264
		case "hvc1", "hev1":
			ti.codec = media.H265
		default:
			return trackInfo{}, fmt.Errorf("segment: track %d has video of an unknown kind %q", id, moov[b.start+20:b.start+24])
		}
	}
	return ti, nil
}

// fragment is one moof and the mdat after it, as recovery reads them.
type fragment struct {
	moof, mdat box
	runs       map[uint32]Run // by track ID
	dataSize   int64          // sum of the sizes of its samples
}

// readMoof reads one moof, whose bytes are buf, into runs. It accepts the
// forms wardreel writes; anything it cannot place is an error.
func readMoof(buf []byte, moof box, tracks []trackInfo) (fragment, error) {
	fr := fragment{moof: moof, runs: map[uint32]Run{}}
	kids, err := children(buf, moof.start, moof)
	if err != nil {
		return fr, err
	}
	for _, traf := range kids {
		if traf.typ != "traf" {
			continue
		}
		if err := readTraf(buf, moof, traf, tracks, &fr); err != nil {
			return fr, err
		}
	}
	if len(fr.runs) == 0 {
		return fr, fmt.Errorf("segment: moof at %d holds no track fragment", moof.start)
	}
	return fr, nil
}

func readTraf(buf []byte, moof, traf box, tracks []trackInfo, fr *fragment) error {
	base := moof.start
	kids, err := children(buf, base, traf)
	if err != nil {
		return err
	}
	at := func(b box) []byte { return buf[b.start-base : b.end()-base] }
	tfhd, err := child(kids, "tfhd")
	if err != nil {
		return err
	}
	h := at(tfhd)
	if len(h) < 16 {
		return fmt.Errorf("segment: tfhd too short")
	}
	flags := binary.BigEndian.Uint32(h[8:]) & 0xffffff
	id := binary.BigEndian.Uint32(h[12:])
	var ti *trackInfo
	for i := range tracks {
		if tracks[i].id == id {
			ti = &tracks[i]
		}
	}
	if ti == nil {
		return fmt.Errorf("segment: fragment of track %d, which the first moov does not describe", id)
	}
	if _, dup := fr.runs[id]; dup {
		return fmt.Errorf("segment: two fragments of track %d in one moof", id)
	}
	// Only the form the recorder writes is accepted: the sample data placed
	// relative to the moof, and no defaults in the tfhd. Recovery exists for
	// wardreel's own files; any other form means the file is not one of them,
	// and it is kept as damaged.
	if flags != 0x20000 || len(h) != 16 {
		return fmt.Errorf("segment: a track fragment header (flags %#x) the recorder does not write", flags)
	}
	dataBase := moof.start

	tfdt, err := child(kids, "tfdt")
	if err != nil {
		return err
	}
	d := at(tfdt)
	if d[8] != 1 || len(d) != 20 {
		return fmt.Errorf("segment: a decode time box the recorder does not write")
	}
	baseTime := binary.BigEndian.Uint64(d[12:])

	trun, err := child(kids, "trun")
	if err != nil {
		return err
	}
	t := at(trun)
	if len(t) < 16 || t[8] != 1 {
		return fmt.Errorf("segment: a track run the recorder does not write")
	}
	tf := binary.BigEndian.Uint32(t[8:]) & 0xffffff
	// Always: data offset, duration, size. Sometimes: flags, display offset.
	const always, sometimes = 0x1 | 0x100 | 0x200, 0x400 | 0x800
	if tf&always != always || tf&^(always|sometimes) != 0 {
		return fmt.Errorf("segment: a track run (flags %#x) the recorder does not write", tf)
	}
	count := binary.BigEndian.Uint32(t[12:])
	per := 2
	for _, bit := range []uint32{0x400, 0x800} {
		if tf&bit != 0 {
			per++
		}
	}
	q := t[16:]
	if count == 0 || uint64(len(q)) != 4+uint64(count)*uint64(per)*4 {
		return fmt.Errorf("segment: track run holds %d bytes for %d samples", len(q), count)
	}
	word := func() uint32 {
		v := binary.BigEndian.Uint32(q)
		q = q[4:]
		return v
	}
	run := Run{BaseTime: baseTime, Offset: dataBase + int64(int32(word()))}
	for range count {
		s := Sample{Duration: word(), Size: word()}
		sflags := ti.defFlags // from the trex, when the run carries no flags
		if tf&0x400 != 0 {
			sflags = word()
		}
		if tf&0x800 != 0 {
			s.PTSOffset = int32(word()) // version 1: signed
		}
		s.Sync = sflags&0x10000 == 0 // sample_is_non_sync_sample clear
		run.Samples = append(run.Samples, s)
		fr.dataSize += int64(s.Size)
	}
	fr.runs[id] = run
	return nil
}

// pictureIsKeyframe reads the NAL unit headers of a picture of size bytes at
// offset at, stored as 4-byte length-prefixed units, and applies the
// keyframe rule.
func pictureIsKeyframe(rd reader, at int64, size uint32, codec media.Codec) (bool, error) {
	end := at + int64(size)
	var au [][]byte
	for p := at; p < end; {
		if end-p < 5 {
			return false, fmt.Errorf("segment: picture at %d ends inside a NAL unit header", at)
		}
		h, err := rd.bytes(p, 5) // length and the first byte of the header: enough for the type
		if err != nil {
			return false, err
		}
		n := int64(binary.BigEndian.Uint32(h))
		if n == 0 || p+4+n > end {
			return false, fmt.Errorf("segment: picture at %d has a NAL unit that runs past its end", at)
		}
		au = append(au, h[4:])
		p += 4 + n
	}
	return media.IsKeyframe(codec, au), nil
}
```

`internal/segment/grammar.go`:

```go
package segment

import (
	"encoding/binary"
	"fmt"
	"slices"
)

// The grammar of "The boxes recovery reads" (spec section 6.8): the boxes of
// a first moov and of a fragment as the recorder writes them. Rules 2 to 4
// accept nothing else there.

// Largest sizes the grammar allows.
const (
	maxFirstMoov = 256 << 10
	maxMoof      = 16 << 20
)

// part is one place in a box's list of children: a box of one of the types,
// once, or one or more times.
type part struct {
	types []string
	many  bool
}

// shape is what the grammar allows for a box of one type.
type shape struct {
	kids []part // children in order; nil for a box whose payload is not walked
	// leaf checks the payload bytes present (p may be shorter than the
	// payload, size-8 bytes, when the file ends inside the box).
	leaf func(p []byte, size int64) error
}

var shapes map[string]shape

func init() {
	one := func(types ...string) part { return part{types: types} }
	many := func(types ...string) part { return part{types: types, many: true} }
	free := shape{} // payload not checked
	shapes = map[string]shape{
		"moov": {kids: []part{one("mvhd"), many("trak"), one("mvex")}},
		"mvhd": free,
		"trak": {kids: []part{one("tkhd"), one("mdia")}},
		"tkhd": free,
		"mdia": {kids: []part{one("mdhd"), one("hdlr"), one("minf")}},
		"mdhd": free,
		"hdlr": free,
		"minf": {kids: []part{one("vmhd", "smhd"), one("dinf"), one("stbl")}},
		"vmhd": free,
		"smhd": free,
		"dinf": free,
		"stbl": {kids: []part{one("stsd"), many("stts", "stsc", "stsz", "stco")}},
		"stsd": {leaf: func(p []byte, size int64) error {
			// version and flags, the number of sample descriptions, then the
			// one description, which fills the rest
			if err := fieldIs(p, 4, 1, "an stsd that does not hold one sample description"); err != nil {
				return err
			}
			return fieldIs(p, 8, uint32(size-16), "an stsd whose sample description does not fill it")
		}},
		"stts": {leaf: emptyTable(16)},
		"stsc": {leaf: emptyTable(16)},
		"stco": {leaf: emptyTable(16)},
		"stsz": {leaf: func(p []byte, size int64) error {
			if size != 20 {
				return fmt.Errorf("an stsz of %d bytes in a first moov", size)
			}
			if err := fieldIs(p, 4, 0, "an stsz with a sample size"); err != nil {
				return err
			}
			return fieldIs(p, 8, 0, "an stsz with entries in a first moov")
		}},
		"mvex": {kids: []part{many("trex")}},
		"trex": free,
		"moof": {kids: []part{one("mfhd"), many("traf")}},
		"mfhd": free,
		"traf": {kids: []part{one("tfhd"), one("tfdt"), one("trun")}},
		"tfhd": {leaf: func(p []byte, size int64) error {
			if size != 16 {
				return fmt.Errorf("a tfhd of %d bytes", size)
			}
			// version 0, and the only flag "data relative to the moof"
			return prefixIs(p, 0, []byte{0, 0x02, 0, 0}, "a tfhd with flags the recorder does not write")
		}},
		"tfdt": {leaf: func(p []byte, size int64) error {
			if size != 20 {
				return fmt.Errorf("a tfdt of %d bytes", size)
			}
			return prefixIs(p, 0, []byte{1}, "a tfdt that is not of version 1")
		}},
		"trun": {leaf: trunLeaf},
	}
}

// emptyTable is a sample table with no entries: a full box of n bytes whose
// entry count is 0.
func emptyTable(n int64) func([]byte, int64) error {
	return func(p []byte, size int64) error {
		if size != n {
			return fmt.Errorf("a sample table of %d bytes in a first moov", size)
		}
		return fieldIs(p, 4, 0, "a sample table with entries in a first moov")
	}
}

// trunLeaf checks a track run: version 1, a data offset, every sample's
// duration and size, and perhaps flags and display offsets; its size fits
// its sample count.
func trunLeaf(p []byte, size int64) error {
	if err := prefixIs(p, 0, []byte{1}, "a trun that is not of version 1"); err != nil {
		return err
	}
	if len(p) < 4 {
		return nil
	}
	tf := binary.BigEndian.Uint32(p) & 0xffffff
	const always, sometimes = 0x1 | 0x100 | 0x200, 0x400 | 0x800
	if tf&always != always || tf&^(always|sometimes) != 0 {
		return fmt.Errorf("a trun with flags %#x the recorder does not write", tf)
	}
	if len(p) < 8 {
		return nil
	}
	per := int64(2)
	for _, bit := range []uint32{0x400, 0x800} {
		if tf&bit != 0 {
			per++
		}
	}
	count := int64(binary.BigEndian.Uint32(p[4:]))
	if count == 0 || size != 8+4+4+4+count*per*4 {
		return fmt.Errorf("a trun of %d bytes for %d samples", size, count)
	}
	return nil
}

// fieldIs checks the 32-bit field at p[at:] when all of it is present.
func fieldIs(p []byte, at int, want uint32, why string) error {
	if len(p) >= at+4 && binary.BigEndian.Uint32(p[at:]) != want {
		return fmt.Errorf("%s", why)
	}
	return nil
}

// prefixIs checks the bytes of want at p[at:] that are present.
func prefixIs(p []byte, at int, want []byte, why string) error {
	for i, c := range want {
		if at+i < len(p) && p[at+i] != c {
			return fmt.Errorf("%s", why)
		}
	}
	return nil
}

// headerBegins reports whether h, fewer than 8 bytes, can be the beginning of
// a box header the grammar allows: a size of at least 8 and at most room,
// then the beginning of one of the types.
func headerBegins(h []byte, types []string, room int64) bool {
	n := min(len(h), 4)
	// The smallest and largest sizes the bytes present can begin.
	lo, hi := uint64(0), uint64(0)
	for i := range 4 {
		lo <<= 8
		hi <<= 8
		if i < n {
			lo |= uint64(h[i])
			hi |= uint64(h[i])
		} else {
			hi |= 0xff
		}
	}
	if len(types) == 0 || hi < 8 || lo > uint64(room) {
		return false
	}
	if len(h) <= 4 {
		return true
	}
	return slices.ContainsFunc(types, func(t string) bool { return t[:len(h)-4] == string(h[4:]) })
}

// checkBox checks the box of type typ whose bytes from its start are buf; buf
// may end before the box does, when the file ends inside it. The box must lie
// within room bytes. It returns the box's stated size, and an error if the
// bytes present depart from the grammar.
func checkBox(typ string, buf []byte, room int64) (int64, error) {
	if len(buf) < 8 {
		return 0, fmt.Errorf("checkBox needs a whole header")
	}
	sh, ok := shapes[typ]
	if !ok {
		return 0, fmt.Errorf("a %s box the grammar does not know", typ)
	}
	if string(buf[4:8]) != typ {
		return 0, fmt.Errorf("a %q box where a %s should be", buf[4:8], typ)
	}
	size := int64(binary.BigEndian.Uint32(buf))
	if size < 8 { // 0 ("to the end"), 1 (a 64-bit size), or too small
		return 0, fmt.Errorf("a %s box with size field %d", typ, size)
	}
	if size > room {
		return 0, fmt.Errorf("a %s box of %d bytes where %d are left", typ, size, room)
	}
	p := buf[:min(int64(len(buf)), size)]
	if sh.leaf != nil {
		if err := sh.leaf(p[8:], size); err != nil {
			return 0, err
		}
	}
	if sh.kids == nil {
		return size, nil
	}
	full := int64(len(p)) == size
	at := int64(8)
	k, count := 0, 0 // the part reached and how many boxes it holds so far
	allowed := func() []string {
		var ts []string
		if count == 0 || sh.kids[k].many {
			ts = append(ts, sh.kids[k].types...)
		}
		if count > 0 && k+1 < len(sh.kids) {
			ts = append(ts, sh.kids[k+1].types...)
		}
		return ts
	}
	var kinds []string
	for at < int64(len(p)) {
		rest := p[at:]
		if len(rest) < 8 {
			if full {
				return 0, fmt.Errorf("%d bytes left over at the end of a %s box", len(rest), typ)
			}
			if !headerBegins(rest, allowed(), size-at) {
				return 0, fmt.Errorf("a %s box ends in bytes that begin no box the grammar allows", typ)
			}
			return size, nil
		}
		t := string(rest[4:8])
		switch {
		case count > 0 && k+1 < len(sh.kids) && slices.Contains(sh.kids[k+1].types, t) &&
			!(sh.kids[k].many && slices.Contains(sh.kids[k].types, t)):
			k, count = k+1, 1
		case slices.Contains(sh.kids[k].types, t) && (count == 0 || sh.kids[k].many):
			count++
		default:
			return 0, fmt.Errorf("a %q box where a %s box allows none", rest[4:8], typ)
		}
		n, err := checkBox(t, rest, size-at)
		if err != nil {
			return 0, err
		}
		kinds = append(kinds, t)
		at += n
	}
	if full && (k != len(sh.kids)-1 || count == 0) {
		return 0, fmt.Errorf("a %s box that lacks a %s", typ, sh.kids[min(k+1, len(sh.kids)-1)].types[0])
	}
	if full && typ == "moov" {
		// The mvex, which ends the moov, holds one trex for each track.
		traks := 0
		for _, t := range kinds {
			if t == "trak" {
				traks++
			}
		}
		if n := len(childStarts(p[lastChildAt(p):])); n != traks {
			return 0, fmt.Errorf("an mvex with %d trex boxes for %d tracks", n, traks)
		}
	}
	return size, nil
}

// childStarts lists the offsets in a whole box b, already checked, of its
// children.
func childStarts(b []byte) []int64 {
	var out []int64
	for at := int64(8); at < int64(len(b)); at += int64(binary.BigEndian.Uint32(b[at:])) {
		out = append(out, at)
	}
	return out
}

// lastChildAt is the offset in a whole box b, already checked, of its last
// child.
func lastChildAt(b []byte) int64 {
	s := childStarts(b)
	return s[len(s)-1]
}

// checkMoof checks the bytes present of a moof, buf, against the grammar,
// including the data offset of the first trun once it is present: it is
// always the moof's size plus 8, placing the first sample just after the
// mdat header.
func checkMoof(buf []byte) (int64, error) {
	size, err := checkBox("moof", buf, maxMoof)
	if err != nil {
		return 0, err
	}
	// The grammar fixes where that offset lies: moof header, mfhd, traf
	// header, tfhd (16), tfdt (20), then the trun's header (8), version and
	// flags (4) and sample count (4).
	if len(buf) < 12 {
		return size, nil
	}
	at := 8 + int64(binary.BigEndian.Uint32(buf[8:])) + 8 + 16 + 20 + 16
	if at+4 <= int64(len(buf)) && at+4 <= size {
		if got := int64(binary.BigEndian.Uint32(buf[at:])); got != size+8 {
			return 0, fmt.Errorf("the first trun's data offset is %d, not the moof's size plus 8 (%d)", got, size+8)
		}
	}
	return size, nil
}
```

`internal/segment/classify.go`:

```go
package segment

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"slices"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
)

// Class is what a segment file's contents show it to be (spec section 6.8,
// "Recovery and reindex"). The first rule that fits applies.
type Class int

// The classes, in the order the rules are tried.
const (
	ClassClosed      Class = iota + 1 // rule 1: an ordinary MP4; nothing to do
	ClassStub                         // rule 2: left by a crash during creation; delete
	ClassOpen                         // rule 3: the open layout; cut any fragment cut short, then finalise
	ClassInterrupted                  // rule 4: finalising was interrupted; finalise again
	ClassDamaged                      // rule 5, or contents not as a rule requires; keep, never modify
	ClassEmpty                        // rule 3 with no complete fragment: delete
)

func (c Class) String() string {
	return [...]string{"", "closed", "stub", "open", "interrupted", "damaged", "empty"}[c]
}

// Classification is the result of reading a file.
type Classification struct {
	Class  Class
	Rule   int    // the rule of spec section 6.8 that applied, 1 to 5, for the log
	Reason string // why, for the log; always set for ClassDamaged and for a cut

	// For ClassOpen and ClassInterrupted: the record rebuilt from the file,
	// and for ClassOpen the length to cut the file to first (its last
	// fragment was cut short, or zero bytes follow it), or 0.
	Record *Record
	CutTo  int64

	// Mismatches counts pictures whose keyframe flag in the fragments
	// disagreed with the picture itself. The picture decides.
	Mismatches []int
}

// openFtyp is the ftyp the recorder writes at the start of every file.
var openFtyp = func() []byte {
	var buf seekablebuffer.Buffer
	init := fmp4.Init{} // no tracks: only the ftyp is taken
	_ = init.Marshal(&buf)
	b := buf.Bytes()
	return append([]byte(nil), b[:binary.BigEndian.Uint32(b)]...)
}()

// Classify reads a segment file and says which rule fits it. It changes
// nothing. An error means the file could not be read (a ReadError, at
// whatever point the reading had reached): the file is not yet classified. A
// file that can be read but not understood is ClassDamaged.
func Classify(path string) (Classification, error) {
	f, err := os.Open(path)
	if err != nil {
		return Classification{}, ReadError{err}
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return Classification{}, ReadError{err}
	}
	return classify(reader{r: f, size: st.Size()})
}

func damaged(rule int, format string, args ...any) (Classification, error) {
	return Classification{Class: ClassDamaged, Rule: rule, Reason: fmt.Sprintf(format, args...)}, nil
}

func classify(rd reader) (Classification, error) {
	if c, ok, err := finished(rd); err != nil || ok {
		return c, err
	}
	if ok, err := stub(rd); err != nil {
		return Classification{}, err
	} else if ok {
		return Classification{Class: ClassStub, Rule: 2}, nil
	}
	F := int64(len(openFtyp))
	if rd.size >= F+24 {
		head, err := rd.bytes(0, F+8)
		if err != nil {
			return Classification{}, err
		}
		slot := int64(binary.BigEndian.Uint32(head[F:]))
		if bytes.HasPrefix(head, openFtyp) && string(head[F+4:F+8]) == "free" && slotOK(F, slot) && F+slot+16 <= rd.size {
			sixteen, err := rd.bytes(F+slot, 16)
			if err != nil {
				return Classification{}, err
			}
			if bytes.Equal(sixteen, openSixteen) {
				if c, fits, err := openLayout(rd, F, slot); err != nil || fits {
					return c, err
				}
			}
		}
	}
	return interrupted(rd)
}

// slotOK reports whether s is a slot size the recorder could have written
// after an ftyp of f bytes.
func slotOK(f, s int64) bool {
	return s >= MinSlot && s <= MaxSlot+12 && (f+s)%16 == 0
}

// finished applies rule 1.
func finished(rd reader) (Classification, bool, error) {
	ft, err := rd.boxAt(0)
	if isRead(err) {
		return Classification{}, false, err
	}
	if err != nil || ft.typ != "ftyp" || ft.size < 16 || ft.end() > rd.size {
		return Classification{}, false, nil
	}
	b, err := rd.bytes(0, ft.size)
	if err != nil {
		return Classification{}, false, err
	}
	if string(b[8:12]) != "isom" {
		return Classification{}, false, nil
	}
	for p := 16; p+4 <= len(b); p += 4 {
		if !slices.Contains(finishedBrands[:], string(b[p:p+4])) {
			return Classification{}, false, nil
		}
	}
	mv, err := rd.boxAt(ft.end())
	if isRead(err) {
		return Classification{}, false, err
	}
	if err != nil || mv.typ != "moov" || mv.end() > rd.size || mv.size > MaxSlot+12 {
		return Classification{}, false, nil
	}
	at := mv.end()
	nx, err := rd.boxAt(at)
	if err != nil {
		return Classification{}, false, readOnly(err)
	}
	if nx.typ == "free" {
		at = nx.end()
		if nx, err = rd.boxAt(at); err != nil {
			return Classification{}, false, readOnly(err)
		}
	}
	if nx.typ != "mdat" || nx.end() != rd.size {
		return Classification{}, false, nil
	}
	moov, err := rd.bytes(mv.start, mv.size)
	if err != nil {
		return Classification{}, false, err
	}
	// An index that is not as rule 1 requires means rule 1 does not fit: a
	// file finalised in place whose index area alone was damaged is restored
	// by rule 4, and anything else is damaged by the rules below.
	if why := finishedIndex(moov, mv.start, nx.payloadStart(), nx.end()); why != "" {
		return Classification{}, false, nil
	}
	return Classification{Class: ClassClosed, Rule: 1}, true, nil
}

// readOnly passes on a read error and drops any other.
func readOnly(err error) error {
	if isRead(err) {
		return err
	}
	return nil
}

// finishedIndex checks a finished file's moov: no mvex and no unused box
// anywhere inside it, at least one video track with a picture, a non-empty
// keyframe table in every video track, and every chunk inside the mdat's
// payload [lo, hi). It returns what is wrong, or "".
func finishedIndex(moov []byte, base, lo, hi int64) string {
	var walk func(b box) string
	walk = func(b box) string {
		switch b.typ {
		case "mvex", "free", "skip":
			return "holds a " + b.typ + " box"
		case "moov", "trak", "mdia", "minf", "stbl", "edts", "dinf":
			kids, err := children(moov, 0, b)
			if err != nil {
				return "cannot be read: " + err.Error()
			}
			for _, k := range kids {
				if why := walk(k); why != "" {
					return why
				}
			}
		}
		return ""
	}
	top, err := readBox(moov, 0, 0, int64(len(moov)))
	if err != nil {
		return "cannot be read"
	}
	if why := walk(top); why != "" {
		return why
	}
	kids, _ := children(moov, 0, top)
	pictures := 0
	for _, trak := range kids {
		if trak.typ != "trak" {
			continue
		}
		n, video, why := checkTrak(moov, trak, lo, hi)
		if why != "" {
			return why
		}
		if video {
			pictures += n
		}
	}
	if pictures == 0 {
		return "describes no picture"
	}
	return ""
}

// checkTrak checks one track of a finished index and returns its sample
// count and whether it is video.
func checkTrak(moov []byte, trak box, lo, hi int64) (int, bool, string) {
	get := func(parent box, path ...string) (box, bool) {
		b := parent
		for _, typ := range path {
			kids, err := children(moov, 0, b)
			if err != nil {
				return box{}, false
			}
			if b, err = child(kids, typ); err != nil {
				return box{}, false
			}
		}
		return b, true
	}
	hdlr, ok := get(trak, "mdia", "hdlr")
	if !ok || hdlr.size < 20 {
		return 0, false, "has a track without a handler"
	}
	video := string(moov[hdlr.start+16:hdlr.start+20]) == "vide"
	stbl, ok := get(trak, "mdia", "minf", "stbl")
	if !ok {
		return 0, false, "has a track without sample tables"
	}
	kids, err := children(moov, 0, stbl)
	if err != nil {
		return 0, false, "has unreadable sample tables"
	}
	table := func(typ string) []byte {
		b, err := child(kids, typ)
		if err != nil {
			return nil
		}
		return moov[b.start:b.end()]
	}
	stsz, stsc := table("stsz"), table("stsc")
	if len(stsz) < 20 || len(stsc) < 16 {
		return 0, false, "lacks stsz or stsc"
	}
	count := int(binary.BigEndian.Uint32(stsz[16:]))
	fixed := binary.BigEndian.Uint32(stsz[12:])
	if fixed == 0 && len(stsz) != 20+4*count {
		return 0, false, "has an stsz of the wrong length"
	}
	size := func(i int) int64 {
		if fixed != 0 {
			return int64(fixed)
		}
		return int64(binary.BigEndian.Uint32(stsz[20+4*i:]))
	}
	var offs []int64
	if b := table("stco"); b != nil {
		n := int(binary.BigEndian.Uint32(b[12:]))
		if len(b) != 16+4*n {
			return 0, false, "has an stco of the wrong length"
		}
		for i := 0; i < n; i++ {
			offs = append(offs, int64(binary.BigEndian.Uint32(b[16+4*i:])))
		}
	} else if b := table("co64"); b != nil {
		n := int(binary.BigEndian.Uint32(b[12:]))
		if len(b) != 16+8*n {
			return 0, false, "has a co64 of the wrong length"
		}
		for i := 0; i < n; i++ {
			offs = append(offs, int64(binary.BigEndian.Uint64(b[16+8*i:])))
		}
	} else {
		return 0, false, "has no chunk offsets"
	}
	n := int(binary.BigEndian.Uint32(stsc[12:]))
	if len(stsc) != 16+12*n || n == 0 {
		return 0, false, "has an stsc of the wrong length"
	}
	sample := 0
	for e := 0; e < n; e++ {
		first := int(binary.BigEndian.Uint32(stsc[16+12*e:])) - 1
		per := int(binary.BigEndian.Uint32(stsc[20+12*e:]))
		last := len(offs)
		if e+1 < n {
			last = int(binary.BigEndian.Uint32(stsc[16+12*(e+1):])) - 1
		}
		if first < 0 || first >= last || last > len(offs) || per <= 0 {
			return 0, false, "has an stsc that does not fit its chunks"
		}
		for c := first; c < last; c++ {
			at, end := offs[c], offs[c]
			for k := 0; k < per; k++ {
				if sample >= count {
					return 0, false, "has more chunk samples than sizes"
				}
				end += size(sample)
				sample++
			}
			if at < lo || end > hi {
				return 0, false, fmt.Sprintf("puts a chunk at %d to %d, outside the mdat (%d to %d)", at, end, lo, hi)
			}
		}
	}
	if sample != count {
		return 0, false, "has fewer chunk samples than sizes"
	}
	if video {
		stss := table("stss")
		if len(stss) < 16 || binary.BigEndian.Uint32(stss[12:]) == 0 {
			return 0, false, "has a video track with no keyframe table, or an empty one"
		}
	}
	return count, video, ""
}
```

`internal/segment/recover.go`:

```go
package segment

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
)

// stub applies rule 2: a file left by a crash during creation. It is empty,
// or it is, from its first byte to its last, the beginning of the head the
// recorder writes in one piece: the open ftyp, a slot header of a size the
// recorder can write, zero bytes, the 16-byte free box, and the beginning of
// a first moov that follows the grammar as far as its bytes go and whose
// stated end lies beyond the end of the file.
func stub(rd reader) (bool, error) {
	if rd.size == 0 {
		return true, nil
	}
	F := int64(len(openFtyp))
	b, err := rd.bytes(0, min(rd.size, F+8))
	if err != nil {
		return false, err
	}
	if !bytes.HasPrefix(openFtyp, b[:min(int64(len(b)), F)]) {
		return false, nil
	}
	if rd.size <= F {
		return true, nil
	}
	h := b[F:]
	if len(h) < 8 {
		return slotHeaderBegins(F, h), nil
	}
	S := int64(binary.BigEndian.Uint32(h))
	if string(h[4:8]) != "free" || !slotOK(F, S) {
		return false, nil
	}
	// Every slot byte present is zero.
	for at := F + 8; at < min(rd.size, F+S); at += 1 << 20 {
		chunk, err := rd.bytes(at, min(1<<20, min(rd.size, F+S)-at))
		if err != nil {
			return false, err
		}
		if !allZero(chunk) {
			return false, nil
		}
	}
	if rd.size <= F+S {
		return true, nil
	}
	got, err := rd.bytes(F+S, min(16, rd.size-(F+S)))
	if err != nil {
		return false, err
	}
	if !bytes.HasPrefix(openSixteen, got) {
		return false, nil
	}
	at := F + S + 16
	if rd.size <= at {
		return true, nil
	}
	mh, err := rd.bytes(at, min(rd.size-at, 8))
	if err != nil {
		return false, err
	}
	if len(mh) < 8 {
		return headerBegins(mh, []string{"moov"}, maxFirstMoov), nil
	}
	size := int64(binary.BigEndian.Uint32(mh))
	if at+size <= rd.size {
		return false, nil // the first moov is complete: not a stub
	}
	mb, err := rd.bytes(at, rd.size-at) // less than the moov's size
	if err != nil {
		return false, err
	}
	_, err = checkBox("moov", mb, maxFirstMoov)
	return err == nil, nil
}

// openSixteen is the 16-byte box after the slot, as the recorder writes it
// when it creates a file.
var openSixteen = append(freeHeader(16), make([]byte, 8)...)

// slotHeaderBegins reports whether h, fewer than 8 bytes, can begin the
// header of a slot the recorder could have written after an ftyp of f bytes.
func slotHeaderBegins(f int64, h []byte) bool {
	n := min(len(h), 4)
	lo, hi := int64(0), int64(0)
	for i := range 4 {
		lo <<= 8
		hi <<= 8
		if i < n {
			lo |= int64(h[i])
			hi |= int64(h[i])
		} else {
			hi |= 0xff
		}
	}
	lo, hi = max(lo, MinSlot), min(hi, MaxSlot+12)
	first := lo + (16-(f+lo)%16)%16 // the first size from lo that ends on a multiple of 16
	if first > hi {
		return false
	}
	return len(h) <= 4 || bytes.HasPrefix([]byte("free"), h[4:])
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// readFirstMoov reads the first moov at the given offset and checks it against
// the grammar. why says what is wrong when there is no complete first moov
// there that follows the grammar; err is only a read error.
func readFirstMoov(rd reader, at int64) (moov []byte, tracks []trackInfo, why string, err error) {
	if at+8 > rd.size {
		return nil, nil, "the file ends before the first moov", nil
	}
	h, err := rd.bytes(at, 8)
	if err != nil {
		return nil, nil, "", err
	}
	size := int64(binary.BigEndian.Uint32(h))
	if string(h[4:8]) != "moov" || size < 8 || size > maxFirstMoov || at+size > rd.size {
		return nil, nil, fmt.Sprintf("no complete first moov at %d", at), nil
	}
	moov, err = rd.bytes(at, size)
	if err != nil {
		return nil, nil, "", err
	}
	if _, err := checkBox("moov", moov, maxFirstMoov); err != nil {
		return nil, nil, "the first moov is not one the recorder writes: " + err.Error(), nil
	}
	if tracks, err = moovTracks(moov); err != nil {
		return nil, nil, "the first moov is not one the recorder writes: " + err.Error(), nil
	}
	return moov, tracks, "", nil
}

// openLayout applies rule 3 to a file whose head is the open layout with a
// slot of S bytes. fits is false when the rule does not apply: the first moov
// is not complete or does not follow the grammar.
func openLayout(rd reader, F, S int64) (c Classification, fits bool, err error) {
	moov, tracks, why, err := readFirstMoov(rd, F+S+16)
	if err != nil || why != "" {
		return Classification{}, false, err
	}
	c, err = rebuild(rd, F, S, moov, tracks, F+S+16+int64(len(moov)), true)
	if err != nil {
		return Classification{}, true, err
	}
	c.Rule = 3
	if c.Class == ClassDamaged {
		return c, true, nil
	}
	if c.Record == nil {
		c.Class = ClassEmpty
		if c.Reason == "" {
			c.Reason = "no complete fragment"
		}
		return c, true, nil
	}
	c.Class = ClassOpen
	return c, true, nil
}

// interrupted applies rule 4: finalising was interrupted.
func interrupted(rd reader) (Classification, error) {
	F := int64(len(openFtyp))
	if rd.size < F+16 {
		return damaged(5, "too short to be a segment")
	}
	b, err := rd.bytes(0, F+16)
	if err != nil {
		return Classification{}, err
	}
	fin := finishedFtyp(F)
	for i := int64(0); i < F; i++ {
		if b[i] != openFtyp[i] && b[i] != fin[i] {
			return damaged(5, "not a segment: the file starts with bytes neither of the recorder's ftyps has")
		}
	}
	// The first moov is looked for first where the slot's own header says
	// the slot ends, after the 16 bytes there.
	moovAt := int64(-1)
	if X := int64(binary.BigEndian.Uint32(b[F:])); string(b[F+4:F+8]) == "free" && slotOK(F, X) && F+X+16+16 <= rd.size {
		ok, err := slotPlace(rd, F, X, b[F+8:F+16])
		if err != nil {
			return Classification{}, err
		}
		if ok {
			moovAt = F + X + 16
		}
	}
	// Otherwise directly after the 64-bit mdat header that the second write
	// put after the slot, looked for at every multiple of 16 from 64 KiB to
	// 16 MiB + 4 KiB.
	if moovAt < 0 {
		lo, hi := int64(MinSlot), min(int64(MaxSlot+4<<10), rd.size-16)
		if hi >= lo {
			region, err := rd.bytes(lo, hi-lo+16)
			if err != nil {
				return Classification{}, err
			}
			for off := lo; off <= hi; off += 16 {
				i := off - lo
				if binary.BigEndian.Uint32(region[i:]) == 1 && string(region[i+4:i+8]) == "mdat" &&
					int64(binary.BigEndian.Uint64(region[i+8:])) == rd.size-off && off >= F+MinSlot {
					moovAt = off + 16
					break
				}
			}
		}
	}
	if moovAt < 0 {
		return damaged(5, "no first moov found where finalising would have left it")
	}
	moov, tracks, why, err := readFirstMoov(rd, moovAt)
	if err != nil {
		return Classification{}, err
	}
	if why != "" {
		return damaged(4, "finalising was interrupted, but %s", why)
	}
	c, err := rebuild(rd, F, moovAt-16-F, moov, tracks, moovAt+int64(len(moov)), false)
	if err != nil {
		return Classification{}, err
	}
	c.Rule = 4
	if c.Class == ClassDamaged {
		return c, nil
	}
	if c.Record == nil {
		return damaged(4, "finalising was interrupted, but no fragment follows the first moov")
	}
	c.Class = ClassInterrupted
	return c, nil
}

// slotPlace reports whether the first moov may be taken from after a slot
// of X bytes, as the slot's own header says: the 8 bytes at F+8 (got) must
// be the size and type of that moov's mvhd, which the first write put there
// and synced before the second write started, and each of the 16 bytes at
// F+X must be the byte that either the open layout or the second write puts
// there.
func slotPlace(rd reader, F, X int64, got []byte) (bool, error) {
	mvhd, err := rd.bytes(F+X+16+8, 8)
	if err != nil {
		return false, err
	}
	if !bytes.Equal(mvhd, got) || string(got[4:8]) != "mvhd" {
		return false, nil
	}
	sixteen, err := rd.bytes(F+X, 16)
	if err != nil {
		return false, err
	}
	second := mdat64Header(rd.size - (F + X))
	for i, c := range sixteen {
		if c != openSixteen[i] && c != second[i] {
			return false, nil
		}
	}
	return true, nil
}

// rebuild reads the fragments that follow the first moov, from offset from,
// and builds the record a normal close would have had. With mayCut (rule 3),
// complete fragments may be followed by a fragment cut short by the end of
// the file or by bytes that are all zero, and CutTo says where those begin;
// without it (rule 4), complete fragments must reach exactly the end of the
// file. A file whose contents are not as expected is reported as
// ClassDamaged; a nil Record means no complete fragment was found. An error
// is a read error.
func rebuild(rd reader, F, S int64, moov []byte, tracks []trackInfo, from int64, mayCut bool) (Classification, error) {
	rule := 3
	if !mayCut {
		rule = 4
	}
	bad := func(format string, args ...any) (Classification, error) {
		return damaged(rule, format, args...)
	}
	rec := &Record{FtypSize: F, SlotSize: S, Moov: append([]byte(nil), moov...)}
	for _, t := range tracks {
		rec.Tracks = append(rec.Tracks, Track{ID: t.id})
	}
	cut := func(at int64, why string) (Classification, error) {
		if !mayCut {
			return bad("the fragments do not reach the end of the file: %s at %d", why, at)
		}
		c, err := finish(rd, rec, tracks, at, rule)
		if err == nil && c.Class != ClassDamaged {
			c.Reason = fmt.Sprintf("%s at %d, %d bytes", why, at, rd.size-at)
		}
		return c, err
	}
	p := from
	for p < rd.size {
		rem := rd.size - p
		h, err := rd.bytes(p, min(rem, 8))
		if err != nil {
			return Classification{}, err
		}
		if allZero(h) {
			// Zeros where a fragment would begin: after a power cut a file
			// can be longer than what reached the disc. Only zeros to the end.
			zero, err := zerosToEnd(rd, p)
			if err != nil {
				return Classification{}, err
			}
			if zero {
				return cut(p, "zero bytes after the last complete fragment")
			}
			return bad("zero bytes at %d, where a fragment should be, followed by other bytes", p)
		}
		if rem < 8 {
			if headerBegins(h, []string{"moof"}, maxMoof) {
				return cut(p, "the beginning of a moof header")
			}
			return bad("%d bytes at %d that begin no moof", rem, p)
		}
		size := int64(binary.BigEndian.Uint32(h))
		if string(h[4:8]) != "moof" || size < 8 || size > maxMoof {
			return bad("a %q box of %d bytes at %d where a fragment should be", h[4:8], size, p)
		}
		mb, err := rd.bytes(p, min(rem, size))
		if err != nil {
			return Classification{}, err
		}
		if _, err := checkMoof(mb); err != nil {
			return bad("the moof at %d: %v", p, err)
		}
		if p+size > rd.size {
			return cut(p, "a moof cut short")
		}
		mf := box{typ: "moof", start: p, size: size, hdr: 8}
		fr, err := readMoof(mb, mf, tracks)
		if err != nil {
			return bad("the fragment at %d: %v", p, err)
		}
		if 8+fr.dataSize > 0xffffffff {
			return bad("the moof at %d calls for an mdat too large for an 8-byte header", p)
		}
		want := append(u32(uint32(8+fr.dataSize)), "mdat"...)
		at := mf.end()
		mh, err := rd.bytes(at, min(8, rd.size-at))
		if err != nil {
			return Classification{}, err
		}
		if !bytes.HasPrefix(want, mh) {
			return bad("the box at %d is not the mdat of %d bytes its moof calls for", at, 8+fr.dataSize)
		}
		if len(mh) < 8 {
			return cut(p, "a fragment cut short in its mdat header")
		}
		md := box{typ: "mdat", start: at, size: 8 + fr.dataSize, hdr: 8}
		if md.end() > rd.size {
			return cut(p, "a fragment cut short in its mdat")
		}
		for _, t := range tracks {
			run, ok := fr.runs[t.id]
			if !ok {
				continue
			}
			end := run.Offset
			for _, s := range run.Samples {
				end += int64(s.Size)
			}
			if run.Offset < md.payloadStart() || end > md.end() {
				return bad("the fragment at %d places samples outside its mdat", p)
			}
			for i := range rec.Tracks {
				if rec.Tracks[i].ID == t.id {
					rec.Tracks[i].Runs = append(rec.Tracks[i].Runs, run)
				}
			}
		}
		p = md.end()
	}
	return finish(rd, rec, tracks, 0, rule)
}

// zerosToEnd reports whether every byte from at to the end of the file is
// zero.
func zerosToEnd(rd reader, at int64) (bool, error) {
	for ; at < rd.size; at += 1 << 20 {
		b, err := rd.bytes(at, min(1<<20, rd.size-at))
		if err != nil {
			return false, err
		}
		if !allZero(b) {
			return false, nil
		}
	}
	return true, nil
}

// finish completes a rebuilt record: it checks each picture's keyframe flag
// against the picture itself, which decides, notes where the file is to be
// cut, and builds the index. The index is built before anything is cut, so a
// file whose index cannot be built is damaged and is not modified.
func finish(rd reader, rec *Record, tracks []trackInfo, cutTo int64, rule int) (Classification, error) {
	c := Classification{CutTo: cutTo}
	any := false
	for ti, t := range tracks {
		tr := &rec.Tracks[ti]
		if len(tr.Runs) > 0 {
			any = true
		}
		if !t.video {
			continue
		}
		n, keys := 0, 0
		for ri := range tr.Runs {
			run := &tr.Runs[ri]
			at := run.Offset
			for si := range run.Samples {
				s := &run.Samples[si]
				n++
				key, err := pictureIsKeyframe(rd, at, s.Size, t.codec)
				if err != nil {
					if isRead(err) {
						return Classification{}, err
					}
					return damaged(rule, "track %d picture %d: %v", t.id, n, err)
				}
				if key != s.Sync {
					c.Mismatches = append(c.Mismatches, n)
					s.Sync = key
				}
				if key {
					keys++
				}
				at += int64(s.Size)
			}
		}
		if n > 0 && keys == 0 {
			return damaged(rule, "track %d: no picture is a keyframe", t.id)
		}
	}
	if !any {
		return c, nil
	}
	rec.End = rd.size
	if cutTo > 0 {
		rec.End = cutTo
	}
	if _, err := BuildIndex(rec, 0); err != nil {
		return damaged(rule, "the index cannot be built: %v", err)
	}
	c.Record = rec
	return c, nil
}

// Outcome is what Repair did to a file.
type Outcome int

// The outcomes of Repair.
const (
	Untouched Outcome = iota // closed or damaged: left as it is
	Deleted                  // a creation stub, or an open file with no complete fragment
	Finalised                // now an ordinary MP4
)

// RepairError is returned when a file should have been finalised and could
// not be, for lack of space or an I/O error: the segment is unfinalised.
type RepairError struct{ Err error }

func (e RepairError) Error() string { return fmt.Sprintf("segment: could not finalise: %v", e.Err) }
func (e RepairError) Unwrap() error { return e.Err }

func (c Classification) String() string {
	return fmt.Sprintf("%s (%s)", c.Class, c.Reason)
}

// Repair acts on a classification of the file at path (spec section 6.8,
// "Recovery and reindex"): it deletes a creation stub and an open file with
// no complete fragment; it cuts off a fragment cut short and finalises an
// open file; it finalises again a file whose finalising was interrupted,
// rewriting either when the index does not fit; and it leaves closed and
// damaged files untouched. A file that should have been finalised and could
// not be is left as it is and a RepairError is returned: the segment is
// unfinalised.
func Repair(ctx context.Context, path string, c Classification, free FreeSpace) (Outcome, error) {
	switch c.Class {
	case ClassClosed, ClassDamaged:
		return Untouched, nil
	case ClassStub, ClassEmpty:
		if err := os.Remove(path); err != nil {
			return Untouched, RepairError{err}
		}
		return Deleted, nil
	case ClassOpen, ClassInterrupted:
		if c.CutTo > 0 {
			if err := os.Truncate(path, c.CutTo); err != nil {
				return Untouched, RepairError{err}
			}
		}
		if err := FinaliseOrRewrite(ctx, path, c.Record, free); err != nil {
			return Untouched, RepairError{err}
		}
		return Finalised, nil
	}
	return Untouched, fmt.Errorf("segment: unknown class %d", c.Class)
}
```

- [ ] **Step 4: Run the tests**

```bash
go build ./... && go vet ./... && test -z "$(gofmt -l .)"
go test ./internal/segment/ -count=1
```

Expected: `ok  	github.com/ckir/wardreel/internal/segment` (about 15 seconds).

- [ ] **Step 5: Commit**

```bash
git add internal/segment
git commit -m "Classify and repair segment files by their content"
```

---

### Task 9: The recorder finalises every segment it closes

`record.Run` hands every closed segment to a finaliser that works one segment at a time off the recording path, with room for two waiting (twice the one camera), and reports each segment once its state is settled: `Closed`, `Unfinalised` or, for a write error, `Damaged`. A normal stop finalises what is waiting for up to 10 seconds and leaves the rest open. `Run` now returns a write or close that failed at the very end, and not one the recorder recovered from (plan 1's "Later plans" item); a package variable `writeGroup` lets a test make a write fail. A new pipeline test plays a B-frame clip through the test server, ingest and the recorder, and checks with FFmpeg that the finished file shows every picture in order from time 0.

**Files:**
- Create: `internal/record/finalise.go`, `internal/record/finalise_test.go`, `internal/record/contract_test.go`
- Replace: `internal/record/record.go`, `internal/record/pipeline_test.go`

- [ ] **Step 1: Write the tests**

`internal/record/finalise_test.go`:

```go
package record

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/segment"
)

// reports collects what the finaliser reports, in order.
type reports struct {
	mu  sync.Mutex
	got []segment.Info
}

func (r *reports) add(i segment.Info) { r.mu.Lock(); r.got = append(r.got, i); r.mu.Unlock() }

func (r *reports) states() map[string]segment.State {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]segment.State{}
	for _, i := range r.got {
		out[i.Path] = i.State
	}
	return out
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// waiting is a segment as the writer hands it over: written, not finalised.
func waiting(path string) segment.Info {
	return segment.Info{Path: path, State: segment.Open, Record: &segment.Record{}}
}

func TestFinalisedSegmentIsReportedClosed(t *testing.T) {
	r := &reports{}
	f := newFinaliser(2, r.add, quiet())
	f.do = func(context.Context, string, *segment.Record, segment.FreeSpace) error { return nil }
	f.add(waiting("a"))
	f.stop(time.Second)
	if got := r.states()["a"]; got != segment.Closed {
		t.Fatalf("state %v, want closed", got)
	}
}

// A try that fails leaves the segment unfinalised (spec section 6.8).
func TestFailedTryLeavesTheSegmentUnfinalised(t *testing.T) {
	r := &reports{}
	f := newFinaliser(2, r.add, quiet())
	f.do = func(context.Context, string, *segment.Record, segment.FreeSpace) error { return segment.ErrNoSpace }
	f.add(waiting("a"))
	f.stop(time.Second)
	if got := r.states()["a"]; got != segment.Unfinalised {
		t.Fatalf("state %v, want unfinalised", got)
	}
}

// A segment that had a write error is not finalised (spec section 6.8).
func TestDamagedSegmentIsNotFinalised(t *testing.T) {
	r := &reports{}
	f := newFinaliser(2, r.add, quiet())
	called := false
	f.do = func(context.Context, string, *segment.Record, segment.FreeSpace) error { called = true; return nil }
	f.add(segment.Info{Path: "d", State: segment.Damaged})
	f.stop(time.Second)
	if called || r.states()["d"] != segment.Damaged {
		t.Fatalf("finalised: %v, state %v", called, r.states()["d"])
	}
}

// More waiting segments than twice the number of cameras: further ones
// become unfinalised at once (spec section 6.8).
func TestOverflowingTheQueueLeavesSegmentsUnfinalised(t *testing.T) {
	r := &reports{}
	f := newFinaliser(2, r.add, quiet())
	started, release := make(chan struct{}, 1), make(chan struct{})
	f.do = func(context.Context, string, *segment.Record, segment.FreeSpace) error {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return nil
	}
	f.add(waiting("busy"))
	<-started // the worker holds "busy"; the queue is empty again
	f.add(waiting("q1"))
	f.add(waiting("q2"))
	// A full queue must never hold up the writer, which calls add.
	added := make(chan struct{})
	go func() { f.add(waiting("over")); close(added) }()
	select {
	case <-added:
	case <-time.After(2 * time.Second):
		t.Fatal("add blocked on a full queue")
	}
	if got := r.states()["over"]; got != segment.Unfinalised {
		t.Fatalf("segment beyond the queue: state %v, want unfinalised at once", got)
	}
	close(release)
	f.stop(time.Second)
	for _, p := range []string{"busy", "q1", "q2"} {
		if got := r.states()[p]; got != segment.Closed {
			t.Errorf("%s: state %v, want closed", p, got)
		}
	}
}

// A normal shutdown keeps finalising for a limited time; what is not done by
// then is left in the open layout for recovery at the next start-up, and is
// not called unfinalised: no try failed (spec section 6.8).
func TestShutdownLimitLeavesUnfinishedSegmentsOpen(t *testing.T) {
	r := &reports{}
	f := newFinaliser(2, r.add, quiet())
	f.do = func(ctx context.Context, _ string, _ *segment.Record, _ segment.FreeSpace) error {
		<-ctx.Done() // a rewrite that does not finish in time
		return ctx.Err()
	}
	f.add(waiting("running"))
	f.add(waiting("queued"))
	began := time.Now()
	f.stop(100 * time.Millisecond)
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("stop took %v", took)
	}
	for _, p := range []string{"running", "queued"} {
		if got := r.states()[p]; got != segment.Open {
			t.Errorf("%s: state %v, want open", p, got)
		}
	}
	if len(r.got) != 2 {
		t.Fatalf("%d reports, want 2", len(r.got))
	}
}
```

`internal/record/contract_test.go`:

```go
package record

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/ringbuf"
	"github.com/ckir/wardreel/internal/rtsptest"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/testclip"
)

// failWrites makes every group write fail while on is set, and restores the
// real write when the test ends.
func failWrites(t *testing.T, on *atomic.Bool) {
	t.Helper()
	real := writeGroup
	writeGroup = func(w *segment.Writer, g ringbuf.GOP) error {
		if on.Load() {
			return errors.New("disc refused the write")
		}
		return real(w, g)
	}
	t.Cleanup(func() { writeGroup = real })
}

// runCamera records a test camera until stop is called, and returns the
// error Run returns.
func runCamera(t *testing.T, onSegment func(segment.Info)) (stop func() error) {
	t.Helper()
	clip := testclip.Make(t, media.H264)
	srv, err := rtsptest.Start(clip, media.H264, 10)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{URL: srv.URL(), Dir: t.TempDir(), Camera: "cam1", SegmentLen: time.Second,
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)), OnSegment: onSegment})
	}()
	return func() error { cancel(); return <-done }
}

// When the file open at shutdown cannot be written, Run says so: a caller
// must not take a recording that lost its end for a clean stop.
func TestRunReportsAWriteThatFailsAtTheEnd(t *testing.T) {
	var failing atomic.Bool
	failWrites(t, &failing)
	add, get := collectSegments()
	stop := runCamera(t, add)
	waitFor(t, 20*time.Second, "a closed file", func() bool { return len(get()) >= 1 })
	failing.Store(true)
	time.Sleep(time.Second) // groups arrive and fail
	if err := stop(); err == nil {
		t.Fatal("Run returned nil although the last writes failed")
	}
}

// A write that fails mid-run, followed by groups written normally, is not
// Run's error: the recording went on. (The failure here is made above the
// writer, so the file itself stays intact; how the writer marks a file whose
// own write failed is tested in package segment.)
func TestRunRecoversFromAWriteThatFailsMidRun(t *testing.T) {
	var failing atomic.Bool
	failWrites(t, &failing)
	add, get := collectSegments()
	stop := runCamera(t, add)
	waitFor(t, 20*time.Second, "a closed file", func() bool { return len(get()) >= 1 })
	failing.Store(true)
	time.Sleep(time.Second)
	failing.Store(false)
	n := len(get())
	waitFor(t, 20*time.Second, "files after the failure", func() bool { return len(get()) >= n+2 })
	if err := stop(); err != nil {
		t.Fatalf("Run: %v, want nil after recovering", err)
	}
}
```

Replace `internal/record/pipeline_test.go` with:

```go
package record

import (
	"context"
	"io"
	"log/slog"
	"os/exec"
	"strconv"
	"strings"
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

// checkBFrames records a camera that sends B-frames and reads the finished
// files with FFmpeg, which is the judge of what they hold, not our own writer.
func checkBFrames(t *testing.T, codec media.Codec) {
	clip := testclip.MakeCoded(t, codec, testclip.CodedOptions{Seconds: 6, FPS: 10, GOP: 10, BFrames: 2})
	pts := make([]int64, len(clip.Times))
	for i, x := range clip.Times {
		pts[i] = x.PTS
	}
	srv, err := rtsptest.StartWith(rtsptest.Options{
		Addr: "127.0.0.1:0", Path: clip.Path, Codec: codec, FPS: 10, PTS: pts,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	add, get := collectSegments()
	closed := func() (out []segment.Info) {
		for _, i := range get() {
			if i.State == segment.Closed {
				out = append(out, i)
			}
		}
		return out
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{
			URL: srv.URL(), Dir: t.TempDir(), Camera: "cam1", SegmentLen: 2 * time.Second,
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)), OnSegment: add,
		})
	}()
	waitFor(t, 30*time.Second, "two closed files", func() bool { return len(closed()) >= 2 })
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}

	for n, i := range closed() {
		c, err := segment.Classify(i.Path)
		if err != nil || c.Class != segment.ClassClosed {
			t.Errorf("file %d: Classify = %+v, %v; want ClassClosed", n, c, err)
		}
		nums := testclip.Numbers(t, i.Path)
		first := testclip.FirstInDecodeOrder(t, i.Path)
		if len(nums) == 0 {
			t.Errorf("file %d holds no pictures", n)
			continue
		}
		// The clip is numbered from 0 and the test camera plays it in a loop, so
		// a file may begin on any number and the numbers return to 0 after the
		// clip's last picture. What the file must do is keep every picture, in
		// order, once.
		loop := len(clip.Times)
		for k, got := range nums {
			if got != (nums[0]+k)%loop {
				head := nums
				if len(head) > 20 {
					head = head[:20]
				}
				t.Errorf("file %d: picture %d carries number %d, want %d (first in decode order %d); first numbers %v",
					n, k, got, (nums[0]+k)%loop, first, head)
				break
			}
		}
		if nums[0] != first {
			t.Errorf("file %d: first picture shown is %d but first in decode order is %d", n, nums[0], first)
		}
		out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
			"-show_entries", "packet=pts,dts", "-of", "csv=p=0", i.Path).Output()
		if err != nil {
			t.Fatalf("ffprobe: %v", err)
		}
		reordered := false
		for _, line := range strings.Split(strings.ReplaceAll(string(out), "\r", ""), "\n") {
			p, d, ok := strings.Cut(strings.TrimSpace(line), ",")
			pv, e1 := strconv.ParseInt(p, 10, 64)
			dv, e2 := strconv.ParseInt(d, 10, 64)
			if ok && e1 == nil && e2 == nil && pv != dv {
				reordered = true
			}
		}
		if !reordered {
			t.Errorf("file %d: every packet has pts == dts; the B-frame order was not kept", n)
		}
		// With B-frames the first picture is shown a little after it is
		// decoded; the edit list makes the presentation start with it, at 0
		// (spec section 6.8). Without one, players start at the offset or show
		// nothing for the first moment.
		out, err = exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-read_intervals", "%+#1",
			"-show_entries", "frame=pts_time", "-of", "csv=p=0", i.Path).Output()
		if err != nil {
			t.Fatalf("ffprobe: %v", err)
		}
		// ffprobe may end the line with a comma for fields it has no value for.
		if got := strings.TrimRight(strings.TrimSpace(strings.ReplaceAll(string(out), "\r", "")), ","); got != "0.000000" {
			t.Errorf("file %d: first picture presented at %q, want 0.000000", n, got)
		}
	}
}

func TestBFramesReachTheFinishedFile(t *testing.T) {
	t.Run("h264", func(t *testing.T) { checkBFrames(t, media.H264) })
	t.Run("h265", func(t *testing.T) { checkBFrames(t, media.H265) })
}
```

- [ ] **Step 2: Run them and see the build fail**

```bash
go vet ./internal/record/
```

Expected: the build fails with `undefined: newFinaliser`, `undefined: writeGroup`.

- [ ] **Step 3: Write the code**

`internal/record/finalise.go`:

```go
package record

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/ckir/wardreel/internal/segment"
)

// shutdownLimit is how long a normal shutdown keeps finalising the segments
// it closes and those already waiting (spec section 6.8). What is not done by
// then is left in the open layout for recovery at the next start-up.
const shutdownLimit = 10 * time.Second

// finaliser turns closed segments into ordinary MP4s off the recording path,
// one at a time, so that the next segment starts, and ingest continues,
// without waiting (spec section 6.8, "How finalising is run").
type finaliser struct {
	queue  chan segment.Info
	report func(segment.Info)
	log    *slog.Logger
	done   chan struct{}
	free   segment.FreeSpace

	// ctx is cancelled when the shutdown limit passes, which abandons a
	// rewrite in progress.
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	abandon bool // set when the shutdown limit has passed

	// do finalises one segment; tests replace it.
	do func(ctx context.Context, path string, r *segment.Record, free segment.FreeSpace) error
}

// newFinaliser starts the worker. limit is how many segments may wait: twice
// the number of cameras. report receives every segment once its state is
// settled for this run; it is called from the worker, and for a segment that
// does not fit the queue, from the caller of add.
func newFinaliser(limit int, report func(segment.Info), log *slog.Logger) *finaliser {
	f := &finaliser{queue: make(chan segment.Info, limit), report: report, log: log, done: make(chan struct{}),
		free: segment.DiskFree, do: segment.FinaliseOrRewrite}
	f.ctx, f.cancel = context.WithCancel(context.Background())
	go f.run()
	return f
}

// add hands over a segment the writer has closed. A damaged segment is not
// finalised (spec section 6.8); it is reported as it is. A segment that
// finds the queue full becomes unfinalised at once and is left to later
// tries.
func (f *finaliser) add(info segment.Info) {
	if info.State == segment.Damaged || info.Record == nil {
		f.settle(info)
		return
	}
	select {
	case f.queue <- info:
	default:
		info.State = segment.Unfinalised
		f.log.Warn("segment left unfinalised: too many waiting", "path", info.Path, "waiting", cap(f.queue))
		f.settle(info)
	}
}

func (f *finaliser) run() {
	defer close(f.done)
	for info := range f.queue {
		f.mu.Lock()
		abandon, do := f.abandon, f.do
		f.mu.Unlock()
		if abandon {
			// Left in the open layout; the next start-up recovers it.
			f.log.Warn("segment left open at shutdown", "path", info.Path)
			f.settle(info)
			continue
		}
		f.finalise(&info, do)
		f.settle(info)
	}
}

func (f *finaliser) finalise(info *segment.Info, do func(context.Context, string, *segment.Record, segment.FreeSpace) error) {
	err := do(f.ctx, info.Path, info.Record, f.free)
	if err != nil && errors.Is(err, context.Canceled) && f.ctx.Err() != nil {
		// Abandoned at the shutdown limit: the file is as it was, in the
		// open layout, and is recovered at the next start-up. No try failed.
		f.log.Warn("segment left open at shutdown", "path", info.Path)
		return
	}
	if err != nil {
		info.State, info.Err = segment.Unfinalised, err
		f.log.Warn("segment could not be finalised", "path", info.Path, "err", err)
		return
	}
	info.State = segment.Closed
}

func (f *finaliser) settle(info segment.Info) {
	info.Record = nil // the record is not needed once the state is settled
	if f.report != nil {
		f.report(info)
	}
}

// stop finishes the queue: it waits up to limit for the worker, then tells
// it to leave whatever is still waiting.
func (f *finaliser) stop(limit time.Duration) {
	close(f.queue)
	select {
	case <-f.done:
	case <-time.After(limit):
		f.mu.Lock()
		f.abandon = true
		f.mu.Unlock()
		f.cancel()
		<-f.done
	}
	f.cancel()
}
```

Replace `internal/record/record.go` with:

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
	OnSegment   func(segment.Info) // called once each file's state is settled; may be nil
	RetryMin    time.Duration      // first reconnect delay, default 1 s
	RetryMax    time.Duration      // largest reconnect delay, default 60 s
}

var cameraName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// deviceName matches the names Windows reserves for devices. The camera name
// becomes a folder, and a storage folder may be moved between systems, so
// they are refused everywhere.
var deviceName = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9]|lpt[0-9])$`)

// writeGroup writes one keyframe group. Tests replace it to make a write
// fail inside Run.
var writeGroup = func(w *segment.Writer, g ringbuf.GOP) error {
	return w.WriteGOP(g.Params, g.Units, g.NextDTS, g.HasNext)
}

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
	// One camera: at most twice that many segments wait to be finalised.
	fin := newFinaliser(2, o.OnSegment, log)
	w := &segment.Writer{Dir: o.Dir, Camera: o.Camera, MaxLen: o.SegmentLen, OnClose: fin.add,
		Wall: wallClock(time.Now, clock)}

	// failure is the most recent write or close that failed, kept until a
	// later group is written. What is left of it when the recorder stops is
	// Run's error: the end of the recording was lost. A failure followed by
	// groups written normally has been reported through OnSegment as a
	// damaged file and is not Run's error.
	var failure error
	write := func(g ringbuf.GOP) {
		if err := writeGroup(w, g); err != nil {
			log.Error("segment write failed; closing the file", "err", err)
			cerr := w.Close()
			if cerr != nil {
				log.Error("segment close failed", "err", cerr)
			}
			failure = errors.Join(err, cerr)
			return
		}
		failure = nil
	}

	rotate := make(chan chan struct{})
	writerDone := make(chan error, 1)
	go func() {
		for {
			select {
			case g, ok := <-gops:
				if !ok {
					writerDone <- errors.Join(failure, w.Close())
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
				if err := w.Close(); err != nil {
					log.Error("segment close failed", "err", err)
					failure = err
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
	fin.stop(shutdownLimit)
	if st := buf.Stats(); st.Dropped > 0 || st.Aborted > 0 {
		log.Warn("video was lost in the buffer", "groups_writer_missed", st.Dropped, "groups_over_byte_cap", st.Aborted)
	}
	if err != nil {
		return fmt.Errorf("record: %w", err)
	}
	return nil
}
```

- [ ] **Step 4: Run the tests**

```bash
go build ./... && go vet ./... && test -z "$(gofmt -l .)"
go test ./internal/record/ ./cmd/... -count=1
```

Expected (about 70 to 90 seconds):

```
ok  	github.com/ckir/wardreel/internal/record
ok  	github.com/ckir/wardreel/cmd/wardreel
```

- [ ] **Step 5: Commit**

```bash
git add internal/record
git commit -m "Finalise each segment as the recorder closes it"
```

---

### Task 10: Acceptance — browsers seek in files the recorder made

Done by the driver on Windows, not by a subagent: it starts browsers and needs judgement about the results. It is the test spec section 10 asks for and no unit test can make. Run nothing else heavy meanwhile: the recording is real time, and a loaded machine has made the recorder close a segment early.

**Files:**
- Modify: `docs/decisions/0001-segment-seeking.md` (a new results section)

Work in a folder outside the repository:

```bash
W="$HOME/wardreel-accept"; rm -rf "$W"; mkdir -p "$W"
go build -o "$W/seekcheck.exe" ./internal/tools/seekcheck
go build -o "$W/mkneg.exe" ./internal/tools/mkneg
go build -o "$W/testcam.exe" ./internal/tools/testcam
go build -o "$W/wardreel.exe" ./cmd/wardreel
```

The recorder must be stopped the way Ctrl+C stops it, so that it closes and finalises its last segment. From Git Bash, `kill -INT` does not do that to a native Windows program: measured, the recorder ignored it and kept recording. This small helper, built outside the repository and not committed, does it instead: it starts the program in its own process group, waits, then sends Ctrl+Break to that group, which Go programs receive as `os.Interrupt`.

```bash
mkdir -p "$W/runfor"
cat > "$W/runfor/main.go" <<'EOF'
// Command runfor runs a program for a set time, then stops it the way Ctrl+C
// would, and waits for it to finish. Windows only: it sends Ctrl+Break to the
// program's own process group, which Go programs receive as os.Interrupt.
//
// usage: runfor <duration> <program> [args...]
package main

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: runfor <duration> <program> [args...]")
		os.Exit(2)
	}
	d, err := time.ParseDuration(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "runfor:", err)
		os.Exit(2)
	}
	cmd := exec.Command(os.Args[2], os.Args[3:]...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "runfor:", err)
		os.Exit(1)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
		fmt.Fprintln(os.Stderr, "runfor: the program ended by itself before the time was up")
	case <-time.After(d):
		dll := syscall.MustLoadDLL("kernel32.dll")
		p := dll.MustFindProc("GenerateConsoleCtrlEvent")
		const ctrlBreak = 1
		if r, _, e := p.Call(ctrlBreak, uintptr(cmd.Process.Pid)); r == 0 {
			fmt.Fprintln(os.Stderr, "runfor: could not send Ctrl+Break:", e)
			cmd.Process.Kill()
			<-done
			os.Exit(1)
		}
		select {
		case err = <-done:
		case <-time.After(30 * time.Second):
			fmt.Fprintln(os.Stderr, "runfor: the program did not stop within 30 s of Ctrl+Break")
			cmd.Process.Kill()
			<-done
			os.Exit(1)
		}
	}
	if ee, ok := err.(*exec.ExitError); ok {
		os.Exit(ee.ExitCode())
	} else if err != nil {
		fmt.Fprintln(os.Stderr, "runfor:", err)
		os.Exit(1)
	}
}
EOF
printf 'module runfor\n\ngo 1.26\n' > "$W/runfor/go.mod"
(cd "$W/runfor" && go build -o "$W/runfor.exe" .)
```

- [ ] **Step 1: Make the clips**

A numbered 1080p clip at 10 pictures a second and 4 Mbit/s, a keyframe every second, the index at the front. The 60-second one is the control; the 200-second ones are played as cameras, without and with B-frames.

```bash
clip() { # seconds b-frames out.mp4
  ffmpeg -v error -y \
    -f lavfi -i "testsrc2=d=$1:r=10:s=1920x1080" \
    -f lavfi -i "color=c=black:s=16x1:r=10:d=$1" \
    -filter_complex "[1]format=gray,geq=lum='if(eq(X\,0)\,255\,if(eq(X\,15)\,0\,255*mod(floor(N/pow(2\,X-1))\,2)))',scale=1920:120:flags=neighbor[s];[0][s]overlay=0:0,format=yuv420p" \
    -c:v libx264 -b:v 4M -g 10 -keyint_min 10 -bf "$2" -x264-params scenecut=0 \
    -pix_fmt yuv420p -video_track_timescale 90000 -movflags +faststart "$3"
}
clip 60 0 "$W/coded60-control.mp4"
clip 200 0 "$W/cam200.mp4"
clip 200 2 "$W/cam200b.mp4"
"$W/mkneg.exe" "$W/coded60-control.mp4" "$W/coded60"
```

Expected: the control is about 30 MB; `mkneg` prints `picture 9000 ticks; edit list media time 0 -> 18000; keyframe table emptied (... bytes freed)` and writes `coded60-emptystss.mp4` and `coded60-elst2.mp4`.

- [ ] **Step 2: The controls in each browser**

In PowerShell, from the repository root:

```powershell
$W = "$HOME\wardreel-accept"
pwsh -File internal/tools/seekcheck/matrix.ps1 -Dir $W -Exe "$W\seekcheck.exe" -First 0
```

Then, in Git Bash:

```bash
for f in "$W"/log-coded60-*.txt; do printf '%-36s %s\n' "$(basename $f)" "$(grep -o '"pass":[a-z]*,"why":"[^"]*"' "$f")"; done
```

Expected, as measured on the prototype (Chrome 158, Edge 158, Firefox 161): `coded60-control` passes in all three browsers (`all 4 seeks showed the right picture within 5000 ms`); `coded60-elst2` fails in all three (`the first picture carries number 2, expected 0`); `coded60-emptystss` fails in all three (Chrome and Edge over the 5000 ms ceiling, Firefox `no picture number could be read on the first picture`). If either control passes in any browser, stop: the test cannot tell a good file from a bad one in that browser, and nothing it passes later means anything.

- [ ] **Step 3: Record from the test camera**

```bash
rec() { # clip out-folder
  "$W/testcam.exe" "$W/$1" h264 > "$W/$2-cam.log" 2>&1 & cam=$!
  sleep 3
  "$W/runfor.exe" 200s "$W/wardreel.exe" record --url rtsp://127.0.0.1:8554/stream --out "$W/$2" --segment 60s > "$W/$2-rec.log" 2>&1
  echo "recorder exit=$?"
  kill $cam
}
rec cam200.mp4 rec
rec cam200b.mp4 recb
find "$W/rec" "$W/recb" -name '*.mp4' | sort
tasklist //FI "IMAGENAME eq wardreel.exe" | tail -1
```

Expected: `recorder exit=0` twice; in each folder three finished segments of about 60 seconds and a shorter last one; the log has a `segment closed` line for each file, the last one included; and `tasklist` reports that no `wardreel.exe` is running. Measured on the prototype with a 75-second run: exit 0, a 60-second segment of 600 frames and a 14.2-second last one of 142 frames, both closed and logged. If the exit is not 0, or a recorder is still running, stop: the files were not all finalised, and nothing later in this task is valid.

- [ ] **Step 4: Check each segment with FFmpeg**

For each finished 60-second segment (`$f`), the number on its first picture in decode order, with the edit list ignored, is the number the browser must see on picture 0; every picture must follow in order; and the first picture must be shown at time 0.

```bash
first() {
  ffmpeg -v error -ignore_editlist 1 -i "$1" -fps_mode passthrough -frames:v 1 \
    -vf crop=iw:ih/9:0:0,scale=16:1:flags=area,format=gray -f rawvideo - |
  od -An -tu1 -w16 |
  awk '{ if ($1 <= 128 || $16 >= 128) { print "unreadable"; exit 1 } n = 0; for (i = 2; i <= 15; i++) if ($i > 128) n += 2^(i-2); print n }'
}
for f in $(find "$W/rec" "$W/recb" -name '*.mp4' | sort); do
  echo "$f first=$(first "$f") frames=$(ffprobe -v error -count_frames -select_streams v:0 -show_entries stream=nb_read_frames -of csv=p=0 "$f") start=$(ffprobe -v error -select_streams v:0 -show_entries frame=pts_time -read_intervals %+#1 -of csv=p=0 "$f")"
done
```

Expected: about 600 frames for each full segment, `start=0.000000`. Copy the three full segments of each folder to `$W` as `rec1.mp4` to `rec3.mp4` and `recb1.mp4` to `recb3.mp4`, and note each one's `first` number. A segment whose span crosses the clip's loop point (number 1999 back to 0) cannot be checked with one first number; if one does, record for longer or pick another.

- [ ] **Step 5: The recorder's files in each browser**

For each of the six files, with its own first number (here `40` as an example):

```powershell
pwsh -File internal/tools/seekcheck/matrix.ps1 -Dir $W -Exe "$W\seekcheck.exe" -Files rec1 -First 40
```

Expected, as measured on the prototype: `rec1`, `rec2`, `rec3` pass in Chrome, Edge and Firefox; `recb2` and `recb3` pass in all three; `recb1`, the first segment of the B-frame session, passes in Firefox and fails in Chrome and Edge with one seek showing the next picture (the known plan 2b item in "Facts" above). Any other failure is a finding: stop and investigate before Task 11. `recb3` was not run on the prototype; its result is new.

- [ ] **Step 6: Record the results**

Add a section `## Results: files the recorder finalised (plan 2a)` to `docs/decisions/0001-segment-seeking.md` before `## Not tested`, with: browser versions; for each file, pass or fail and the `why` text, and the longest seek in milliseconds; the first numbers used; that the controls failed as they must; the `recb1` result and where it is carried (plan 2b); and that H.265 and Safari remain untested.

```bash
git add docs/decisions/0001-segment-seeking.md
git commit -m "Record browser seeking in segments the recorder finalised"
```

---

### Task 11: Final verification

- [ ] **Step 1: The whole suite, as continuous integration runs it**

```bash
test -z "$(gofmt -l .)" && go vet ./... && go test ./... -count=1 -v 2>&1 | tee /tmp/p2a-test.log | grep -E '^(ok|FAIL|---)' | grep -v -- '--- PASS'
grep -c -- '--- SKIP' /tmp/p2a-test.log
go test -list '.*' ./... | grep -cE '^(Test|Example)'
```

Expected: an `ok` line for each of the 11 packages and no `FAIL`; `0` skipped; `173` tests listed (101 before this plan).

- [ ] **Step 2: The race detector**

```bash
CGO_ENABLED=1 go test -race ./... -count=1
```

Expected: every package `ok`, no `DATA RACE`. On Windows, `gcc` must be on `PATH` (see `.claude/recommended-tools.json`).

- [ ] **Step 3: Nothing left over**

```bash
git status --short
git log --oneline 549aeb4..HEAD
```

Expected: a clean tree and ten commits, Tasks 1 to 10 in order.

- [ ] **Step 4: Report**

Report to the owner: the outputs of Steps 1 to 3; the table of Task 10; that pushing (and so continuous integration on Linux and macOS) waits for the owner; and the items under "What this plan leaves" that the owner must know: no user-facing repair until plan 2c, plan 1's files classify as damaged, the `recb1` result, and the two open questions for the review.

---

## Review record

(Filled in by the plan review before execution, and during execution.)

---

## Later plans

These are outlines, not plans. Each is written at line level only when the code it builds on is in the repository.

- **Plan 2b, test server abilities, real camera, audio.** `rtsptest` made able to: offer no H.264 or H.265 video; inject a decode-time error mid-stream; send a keyframe before the parameter sets are complete; serve over UDP; and the tests plan 1's audit found missing, each shown to fail when the code is broken. A write failure injected at the writer inside `record.Run` (the file closed, marked damaged, logged). Calibration against the owner's real camera: a clock jump inside a keyframe group detected by comparing camera time with arrival time, with a tolerance measured on that camera; the default slot size checked against its bit rate (the camera's address and password are asked for at that task and never stored in the repository or in notes). Audio from end to end (decision 0002). The B-frame session-start segment: give the first pictures of a session a decode time that keeps the usual B-frame lead, or drop the squeezed lead, and re-run Task 10's `recb1` in Chrome and Edge.
- **Plan 2c, persistence.** SQLite schema and migrations, data-folder lock, configuration store with credentials kept apart from the RTSP address and removed from logs, segment rows and their states, storage marker and missing-storage supervision, the recovery list and the finalising queue with retries and leases, `.tmp` deletion at start-up, `reindex`, `reset-admin`, several cameras (including removing one with its recordings). `segment.Classify` and `segment.Repair` from this plan are what recovery and `reindex` call. The `record` command stays until plan 4.
- **Plans 3, 4 and 5** as plan 1 describes them: motion, fallback and retention; live view, API and web UI; faults and coverage.
