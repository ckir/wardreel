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
	if len(d) != 20 || d[8] != 1 {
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
