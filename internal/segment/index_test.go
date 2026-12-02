package segment

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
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
	// The first moov given times of its own in all three headers: the index
	// carries none of them.
	moov := firstMoov(t, false)
	for _, typ := range []string{"mvhd", "tkhd", "mdhd"} {
		at := bytes.Index(moov, []byte(typ)) - 4
		binary.BigEndian.PutUint32(moov[at+12:], 0x5eed0001) // creation time
		binary.BigEndian.PutUint32(moov[at+16:], 0x5eed0002) // modification time
	}
	r := &Record{FtypSize: 32, SlotSize: 1 << 16, Moov: moov, Tracks: []Track{
		{ID: 1, Runs: []Run{{BaseTime: 0, Offset: 70000, Samples: pictures(10)}}},
	}}
	a, err := BuildIndex(r, 0)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := BuildIndex(r, 0)
	if !bytes.Equal(a, b) {
		t.Fatal("two builds differ")
	}
	got, _ := amp4.ExtractBoxWithPayload(bytes.NewReader(a), nil, amp4.BoxPath{amp4.BoxTypeMoov(), amp4.BoxTypeMvhd()})
	m := got[0].Payload.(*amp4.Mvhd)
	if m.CreationTimeV0 != 0 || m.ModificationTimeV0 != 0 {
		t.Error("the mvhd carries a creation or modification time")
	}
	tk := parsed[*amp4.Tkhd](t, a, amp4.BoxTypeTkhd())[0]
	if tk.CreationTimeV0 != 0 || tk.ModificationTimeV0 != 0 {
		t.Error("the tkhd carries a creation or modification time")
	}
	md := parsed[*amp4.Mdhd](t, a, amp4.BoxTypeMdia(), amp4.BoxTypeMdhd())[0]
	if md.CreationTimeV0 != 0 || md.ModificationTimeV0 != 0 {
		t.Error("the mdhd carries a creation or modification time")
	}
}

// The keyframe table is written even when every picture is a keyframe,
// where a reader would take its absence to mean the same (spec section 6.8).
func TestIndexKeepsTheKeyframeTableWhenEveryPictureIsOne(t *testing.T) {
	s := pictures(5)
	for i := range s {
		s[i].Sync = true
	}
	r := &Record{FtypSize: 32, SlotSize: 1 << 16, Moov: firstMoov(t, false), Tracks: []Track{
		{ID: 1, Runs: []Run{{BaseTime: 0, Offset: 70000, Samples: s}}},
	}}
	idx, err := BuildIndex(r, 0)
	if err != nil {
		t.Fatal(err)
	}
	stss := parsed[*amp4.Stss](t, idx, stblPath(amp4.BoxTypeStss())...)
	if len(stss) != 1 || !equalU32(stss[0].SampleNumber, []uint32{1, 2, 3, 4, 5}) {
		t.Fatalf("stss %v, want one table of samples 1 to 5", stss)
	}
}

// A conversion to the movie timescale is exact even where the product of a
// duration and the movie timescale passes 64 bits, and a result that does
// not fit 64 bits is an error, not a small number wrapped round.
func TestToMovieNeverWrapsRound(t *testing.T) {
	if d, err := toMovie(90000, 90000, 1000); err != nil || d != 1000 {
		t.Fatalf("one second: %d, %v", d, err)
	}
	if d, err := toMovie(1, 90000, 1000); err != nil || d != 1 {
		t.Fatalf("one tick rounds up to one millisecond: %d, %v", d, err)
	}
	// d * 1000 passes 2^64; the result, rounded up, is 204963823041218.
	if d, err := toMovie(math.MaxUint64/1000+1, 90000, 1000); err != nil || d != 204963823041218 {
		t.Fatalf("a product past 64 bits: %d, %v; want 204963823041218", d, err)
	}
	if d, err := toMovie(math.MaxUint64, 1, 2); err == nil {
		t.Fatalf("a result past 64 bits converted to %d", d)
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
