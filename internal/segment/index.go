package segment

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/bits"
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
	if err := isHeader(mvhd, "mvhd"); err != nil {
		return nil, err
	}
	movieScale := binary.BigEndian.Uint32(mvhd[20:])
	if movieScale == 0 {
		return nil, fmt.Errorf("segment: mvhd timescale is 0")
	}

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
	if err := isHeader(buf[tkhd.start:tkhd.end()], "tkhd"); err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint32(buf[tkhd.start+20:]), nil
}

// headerSizes are the sizes of the version 0 mvhd, tkhd and mdhd, which
// ISO/IEC 14496-12 fixes.
var headerSizes = map[string]int{"mvhd": 108, "tkhd": 92, "mdhd": 32}

// isHeader checks that b is a whole version 0 box of type typ, one of mvhd,
// tkhd and mdhd, of the size that version has. Nothing is read from such a
// box before it is checked.
func isHeader(b []byte, typ string) error {
	if len(b) != headerSizes[typ] || string(b[4:8]) != typ || b[8] != 0 {
		return fmt.Errorf("segment: no version 0 %s of %d bytes", typ, headerSizes[typ])
	}
	return nil
}

// header copies a version 0 mvhd, tkhd or mdhd with its creation and
// modification times set to 0 and the duration at durAt set.
func header(b []byte, durAt int, dur uint64) ([]byte, error) {
	if err := isHeader(b, string(b[4:8])); err != nil {
		return nil, err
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
// timescale, rounding up so that the last picture is never cut short. A
// result that does not fit 64 bits is an error.
func toMovie(d uint64, mediaScale, movieScale uint32) (uint64, error) {
	hi, lo := bits.Mul64(d, uint64(movieScale))
	lo, carry := bits.Add64(lo, uint64(mediaScale)-1, 0)
	hi += carry
	if hi >= uint64(mediaScale) {
		return 0, fmt.Errorf("segment: duration %d does not fit the movie timescale", d)
	}
	q, _ := bits.Div64(hi, lo, uint64(mediaScale))
	return q, nil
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
	if err := isHeader(buf[mdhd.start:mdhd.end()], "mdhd"); err != nil {
		return nil, 0, false, err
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
	mediaMovie, err := toMovie(mediaDur, mediaScale, movieScale)
	if err != nil {
		return nil, 0, false, err
	}
	if mediaMovie > math.MaxUint32 {
		return nil, 0, false, fmt.Errorf("track duration does not fit 32 bits")
	}
	trackDur := mediaMovie
	if firstBase > 0 {
		empty, err := toMovie(firstBase, mediaScale, movieScale)
		if err != nil {
			return nil, 0, false, err
		}
		if empty > math.MaxUint32 {
			return nil, 0, false, fmt.Errorf("start offset does not fit 32 bits")
		}
		edits = append(edits, u32(uint32(empty), math.MaxUint32, 0x10000)...)
		n++
		trackDur += empty
	}
	if firstBase > 0 || earliest != 0 {
		d := mediaMovie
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
	needCtts := false
	for _, s := range all {
		off := int64(s.PTSOffset) + up
		if off > math.MaxUint32 {
			return nil, 0, 0, 0, fmt.Errorf("display offset does not fit 32 bits")
		}
		needCtts = needCtts || off != 0
	}
	// Start presentation at the first picture in decode order (the keyframe):
	// in closed GOPs it is also the earliest display time, and in open-GOP
	// H.265 streams it skips undecodable RASL leading pictures before a CRA.
	earliest = uint64(int64(all[0].PTSOffset) + up)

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
