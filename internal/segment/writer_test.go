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
	if err := w.open(testParams(t), media.AudioParams{}, gop(0, 1)[0]); err != nil {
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

func TestRejectsIntraGOPForwardJumpAheadOfArrival(t *testing.T) {
	t.Run("before any file is open", func(t *testing.T) {
		w, _ := newWriter(t, time.Minute)
		units := gop(0, 3)
		// Forward DTS jump of MaxStepDrift + 100ms on top of the 100ms frame step
		// while Arrival advances by 100ms: dtCam - dtArr = MaxStepDrift + 100ms.
		units[2].DTS += int64((MaxStepDrift+100*time.Millisecond)/time.Millisecond) * media.ClockRate / 1000
		units[2].PTS = units[2].DTS
		if err := w.WriteGOP(testParams(t), units, 0, false); err == nil {
			t.Fatal("no error for an intra-GOP forward DTS jump beyond MaxStepDrift ahead of arrival")
		}
		if n := filesIn(t, w.Dir); n != 0 {
			t.Fatalf("%d file(s) created for a rejected group", n)
		}
	})

	t.Run("while a file is already open", func(t *testing.T) {
		w, infos := newWriter(t, time.Minute)
		p := testParams(t)
		put(t, w, p, gop(0, 10))
		openPath, ok := w.OpenPath()
		if !ok {
			t.Fatal("expected writer to have an open file")
		}

		bad := gop(media.ClockRate, 3)
		bad[2].DTS += int64((MaxStepDrift+100*time.Millisecond)/time.Millisecond) * media.ClockRate / 1000
		bad[2].PTS = bad[2].DTS
		if err := w.WriteGOP(p, bad, 0, false); err == nil {
			t.Fatal("no error for an intra-GOP forward DTS jump beyond MaxStepDrift ahead of arrival")
		}
		if gotPath, stillOpen := w.OpenPath(); !stillOpen || gotPath != openPath {
			t.Fatalf("OpenPath after rejection = (%q, %v), want (%q, true)", gotPath, stillOpen, openPath)
		}
		if len(*infos) != 0 {
			t.Fatalf("OnClose called %d times after rejected group, want 0", len(*infos))
		}

		put(t, w, p, gop(media.ClockRate, 10))
		closeWriter(t, w)
		if len(*infos) != 1 || (*infos)[0].Damaged {
			t.Fatalf("infos = %+v, want 1 undamaged closed file", *infos)
		}
		if (*infos)[0].Duration != 2*time.Second {
			t.Fatalf("duration = %s, want 2s", (*infos)[0].Duration)
		}
		runs := (*infos)[0].Record.Tracks[0].Runs
		if len(runs) != 2 || len(runs[0].Samples)+len(runs[1].Samples) != 20 {
			t.Fatalf("runs = %d, want 2 runs with 20 samples", len(runs))
		}
	})
}

func TestAcceptsIntraGOPJitterUpToMaxStepDrift(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	units := gop(0, 4)
	// Step 1->2: positive camera-vs-arrival jitter of +300ms (dtCam = 400ms, dtArr = 100ms).
	// Step 2->3: exact boundary dtCam - dtArr == MaxStepDrift (dtCam = MaxStepDrift + 100ms, dtArr = 100ms).
	jitterTicks := int64(300) * media.ClockRate / 1000
	units[2].DTS += jitterTicks
	units[2].PTS = units[2].DTS
	boundaryStep := int64((MaxStepDrift+100*time.Millisecond)/time.Millisecond) * media.ClockRate / 1000
	units[3].DTS = units[2].DTS + boundaryStep
	units[3].PTS = units[3].DTS

	put(t, w, testParams(t), units)
	closeWriter(t, w)
	if len(*infos) != 1 {
		t.Fatalf("files = %d, want 1", len(*infos))
	}
	if got := len((*infos)[0].Record.Tracks[0].Runs[0].Samples); got != len(units) {
		t.Fatalf("samples written = %d, want %d", got, len(units))
	}
}

func TestAcceptsIntraGOPNetworkStallWhereArrivalLags(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	units := gop(0, 3)
	// dtCam = 100ms, dtArr = 5.1s (arrival exceeds camera step by 5s).
	units[2].Arrival = units[1].Arrival + 5100*time.Millisecond

	put(t, w, testParams(t), units)
	closeWriter(t, w)
	if len(*infos) != 1 {
		t.Fatalf("files = %d, want 1", len(*infos))
	}
	if got := len((*infos)[0].Record.Tracks[0].Runs[0].Samples); got != len(units) {
		t.Fatalf("samples written = %d, want %d", got, len(units))
	}
}

func TestAcceptsSlowFrameRateWhenCameraAndArrivalMatch(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	units := gop(0, 3)
	for i := range units {
		d := int64(i) * 5 * media.ClockRate
		units[i].DTS = d
		units[i].PTS = d
		units[i].Arrival = time.Duration(i) * 5 * time.Second
	}

	put(t, w, testParams(t), units)
	closeWriter(t, w)
	if len(*infos) != 1 {
		t.Fatalf("files = %d, want 1", len(*infos))
	}
	if got := len((*infos)[0].Record.Tracks[0].Runs[0].Samples); got != len(units) {
		t.Fatalf("samples written = %d, want %d", got, len(units))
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
	File
	left       int  // bytes still accepted before the failure; negative once it has happened
	noTruncate bool // the file cannot be cut back either
	noRewind   bool // nor can writing be moved back to an earlier place
}

func (s *shortFile) Seek(offset int64, whence int) (int64, error) {
	if s.noRewind && s.left < 0 && whence == io.SeekStart {
		return 0, errors.New("cannot seek")
	}
	return s.File.Seek(offset, whence)
}

func (s *shortFile) Truncate(size int64) error {
	if s.noTruncate {
		return errors.New("cannot truncate")
	}
	return s.File.Truncate(size)
}

func (s *shortFile) Write(b []byte) (int, error) {
	if s.left < 0 || len(b) <= s.left {
		if s.left >= 0 {
			s.left -= len(b)
		}
		return s.File.Write(b)
	}
	n, _ := s.File.Write(b[:s.left])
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
	w.f = &shortFile{File: w.f, left: 20}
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
	w.f = &shortFile{File: w.f, left: 20, noTruncate: true}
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
	if err := w.open(testParams(t), media.AudioParams{}, gop(0, 1)[0]); err != nil {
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
	w.f = &shortFile{File: w.f, left: 20, noRewind: true}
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

func TestWriterBeforeCreateRunsBeforeFileCreation(t *testing.T) {
	t.Run("runs before dir and file exist", func(t *testing.T) {
		w, infos := newWriter(t, time.Minute)
		w.Fallback = true
		var beforePath string
		var beforeStart time.Time
		var beforeFallback bool
		var aborted []string

		w.BeforeCreate = func(path string, start time.Time, fallback bool) error {
			beforePath, beforeStart, beforeFallback = path, start, fallback
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Errorf("file already exists in BeforeCreate: err=%v", err)
			}
			if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
				t.Errorf("dated subdir already exists in BeforeCreate: err=%v", err)
			}
			return nil
		}
		w.OnCreateAborted = func(path string) {
			aborted = append(aborted, path)
		}

		put(t, w, testParams(t), gop(0, 10))
		closeWriter(t, w)

		if len(*infos) != 1 {
			t.Fatalf("files = %d, want 1", len(*infos))
		}
		if beforePath != (*infos)[0].Path {
			t.Errorf("BeforeCreate path = %q, want %q", beforePath, (*infos)[0].Path)
		}
		if !beforeStart.Equal(epoch) || !beforeFallback {
			t.Errorf("BeforeCreate start=%v fallback=%v, want %v true", beforeStart, beforeFallback, epoch)
		}
		if len(aborted) != 0 {
			t.Errorf("OnCreateAborted called unexpectedly: %v", aborted)
		}
	})

	t.Run("error prevents file and dir creation and skips OnCreateAborted", func(t *testing.T) {
		w, infos := newWriter(t, time.Minute)
		var aborted []string
		wantErr := errors.New("storage marker missing")
		w.BeforeCreate = func(path string, start time.Time, fallback bool) error {
			return wantErr
		}
		w.OnCreateAborted = func(path string) {
			aborted = append(aborted, path)
		}

		err := w.WriteGOP(testParams(t), gop(0, 10), 0, false)
		if !errors.Is(err, wantErr) {
			t.Fatalf("WriteGOP error = %v, want %v", err, wantErr)
		}
		entries, err := os.ReadDir(w.Dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("storage dir not empty after BeforeCreate error: %v", entries)
		}
		if len(aborted) != 0 {
			t.Fatalf("OnCreateAborted called after BeforeCreate rejected: %v", aborted)
		}
		if len(*infos) != 0 {
			t.Fatalf("OnClose called after BeforeCreate rejected: %v", *infos)
		}
	})

	t.Run("OpenFile failure calls OnCreateAborted with exact path", func(t *testing.T) {
		w, _ := newWriter(t, time.Minute)
		var beforePath string
		var aborted []string
		w.BeforeCreate = func(path string, start time.Time, fallback bool) error {
			beforePath = path
			return nil
		}
		w.OnCreateAborted = func(path string) {
			aborted = append(aborted, path)
		}
		w.OpenFile = func(path string) (File, error) {
			return nil, errors.New("disk full")
		}

		if err := w.WriteGOP(testParams(t), gop(0, 10), 0, false); err == nil {
			t.Fatal("WriteGOP succeeded despite OpenFile error")
		}
		if len(aborted) != 1 || aborted[0] != beforePath {
			t.Fatalf("OnCreateAborted = %v, want [%q]", aborted, beforePath)
		}
	})

	t.Run("Close on empty file calls OnCreateAborted", func(t *testing.T) {
		w, _ := newWriter(t, time.Minute)
		var beforePath string
		var aborted []string
		w.BeforeCreate = func(path string, start time.Time, fallback bool) error {
			beforePath = path
			return nil
		}
		w.OnCreateAborted = func(path string) {
			aborted = append(aborted, path)
		}
		if err := w.open(testParams(t), media.AudioParams{}, gop(0, 1)[0]); err != nil {
			t.Fatal(err)
		}
		closeWriter(t, w)
		if len(aborted) != 1 || aborted[0] != beforePath {
			t.Fatalf("OnCreateAborted = %v, want [%q]", aborted, beforePath)
		}
	})
}

func TestWriterOpenPathAndCloseDiscard(t *testing.T) {
	w, infos := newWriter(t, time.Minute)
	if path, ok := w.OpenPath(); ok || path != "" {
		t.Fatalf("OpenPath before write = (%q, %v), want (\"\", false)", path, ok)
	}
	if path, err := w.CloseDiscard(); err != nil || path != "" {
		t.Fatalf("CloseDiscard when closed = (%q, %v), want (\"\", nil)", path, err)
	}

	w.Fallback = true
	put(t, w, testParams(t), gop(0, 10))
	openPath, ok := w.OpenPath()
	if !ok || openPath == "" {
		t.Fatalf("OpenPath while open = (%q, %v), want non-empty path and true", openPath, ok)
	}

	discardPath, err := w.CloseDiscard()
	if err != nil {
		t.Fatalf("CloseDiscard error = %v", err)
	}
	if discardPath != openPath {
		t.Fatalf("CloseDiscard path = %q, want %q", discardPath, openPath)
	}
	if path, ok := w.OpenPath(); ok || path != "" {
		t.Fatalf("OpenPath after CloseDiscard = (%q, %v), want (\"\", false)", path, ok)
	}
	if len(*infos) != 0 {
		t.Fatalf("OnClose called %d times on CloseDiscard, want 0", len(*infos))
	}
	if _, err := os.Stat(discardPath); err != nil {
		t.Fatalf("CloseDiscard deleted file (caller must delete): %v", err)
	}

	// Verify the writer can be cleanly reused after CloseDiscard.
	w.Fallback = false
	put(t, w, testParams(t), gop(media.ClockRate, 10))
	closeWriter(t, w)
	if len(*infos) != 1 || (*infos)[0].Fallback || (*infos)[0].Damaged {
		t.Fatalf("post-CloseDiscard reuse info = %+v", *infos)
	}
}
