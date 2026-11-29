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
