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
	shapes = map[string]shape{
		"moov": {kids: []part{one("mvhd"), many("trak"), one("mvex")}},
		"mvhd": {leaf: fullBox(108, 0)}, // sizes of version 0, fixed by ISO/IEC 14496-12
		"trak": {kids: []part{one("tkhd"), one("mdia")}},
		"tkhd": {leaf: fullBox(92, 0)},
		"mdia": {kids: []part{one("mdhd"), one("hdlr"), one("minf")}},
		"mdhd": {leaf: fullBox(32, 0)},
		"hdlr": {leaf: hdlrLeaf},
		"minf": {kids: []part{one("vmhd", "smhd"), one("dinf"), one("stbl")}},
		"vmhd": {leaf: fullBox(20, 0)},
		"smhd": {leaf: fullBox(16, 0)},
		"dinf": {kids: []part{one("dref")}},
		"dref": {leaf: func(p []byte, size int64) error {
			// version 0 and at least one data reference; the references
			// themselves are not walked
			if size < 16 {
				return fmt.Errorf("a dref of %d bytes", size)
			}
			if err := prefixIs(p, 0, []byte{0}, "a dref that is not of version 0"); err != nil {
				return err
			}
			if len(p) >= 8 && binary.BigEndian.Uint32(p[4:]) == 0 {
				return fmt.Errorf("a dref with no data reference")
			}
			return nil
		}},
		// The sample tables of a first moov, in the order the recorder
		// writes them.
		"stbl": {kids: []part{one("stsd"), one("stts"), one("stsc"), one("stsz"), one("stco")}},
		"stsd": {leaf: func(p []byte, size int64) error {
			// version and flags, the number of sample descriptions, then the
			// one description, which fills the rest and is a box of at least
			// 8 bytes
			if size < 24 {
				return fmt.Errorf("an stsd of %d bytes", size)
			}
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
		"trex": {leaf: fullBox(32, 0)},
		"moof": {kids: []part{one("mfhd"), many("traf")}},
		"mfhd": {leaf: fullBox(16, 0)},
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

// fullBox is a box of exactly n bytes whose version is v.
func fullBox(n int64, v byte) func([]byte, int64) error {
	return func(p []byte, size int64) error {
		if size != n {
			return fmt.Errorf("a box of %d bytes where the recorder writes %d", size, n)
		}
		return prefixIs(p, 0, []byte{v}, "a box of a version the recorder does not write")
	}
}

// hdlrLeaf checks a handler: version 0, a video or sound handler, and room
// for the fixed fields and the end of a name.
func hdlrLeaf(p []byte, size int64) error {
	if size < 33 {
		return fmt.Errorf("an hdlr of %d bytes", size)
	}
	if err := prefixIs(p, 0, []byte{0}, "an hdlr that is not of version 0"); err != nil {
		return err
	}
	if prefixIs(p, 8, []byte("vide"), "") != nil && prefixIs(p, 8, []byte("soun"), "") != nil {
		return fmt.Errorf("an hdlr for neither video nor sound")
	}
	return nil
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
	// The header, flags, count and data offset, and at least one sample of
	// two, three or four words (8, 12 or 16 bytes; every multiple of 16 is a
	// multiple of 8).
	if size < 28 || (size-20)%8 != 0 && (size-20)%12 != 0 {
		return fmt.Errorf("a trun of %d bytes", size)
	}
	if err := prefixIs(p, 0, []byte{1}, "a trun that is not of version 1"); err != nil {
		return err
	}
	// The flags, byte by byte as far as they are present: the data offset
	// and every sample's duration and size always, sample flags and display
	// offsets perhaps, and nothing else.
	if len(p) > 1 && p[1] != 0 ||
		len(p) > 2 && (p[2]&^0x0f != 0 || p[2]&0x03 != 0x03) ||
		len(p) > 3 && p[3] != 0x01 {
		return fmt.Errorf("a trun with flags the recorder does not write")
	}
	if len(p) < 3 {
		return nil
	}
	// The second flag byte (p[2]) holds both optional per-sample bits (0x400
	// and 0x800), so the sample width is fixed as soon as 3 payload bytes
	// are present.
	per := int64(2)
	for _, bit := range []byte{0x04, 0x08} {
		if p[2]&bit != 0 {
			per++
		}
	}
	// The size gives the sample count; the count's bytes present must be it.
	if (size-20)%(per*4) != 0 {
		return fmt.Errorf("a trun of %d bytes with %d words a sample", size, per)
	}
	return fieldIs(p, 4, uint32((size-20)/(per*4)), fmt.Sprintf("a trun of %d bytes with another sample count", size))
}

// fieldIs checks the bytes present of the 32-bit field at p[at:].
func fieldIs(p []byte, at int, want uint32, why string) error {
	return prefixIs(p, at, binary.BigEndian.AppendUint32(nil, want), why)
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
	if len(types) == 0 || room < 8 || hi < 8 || lo > uint64(room) {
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
	// tailNeed is the minimum bytes required by the mandatory parts after the
	// next child (at least 8 bytes per remaining part).
	tailNeed := func() int64 {
		next := k
		if count > 0 && k+1 < len(sh.kids) {
			next = k + 1
		}
		return 8 * int64(len(sh.kids)-1-next)
	}
	var kinds []string
	for at < int64(len(p)) {
		rest := p[at:]
		if len(rest) < 8 {
			if full {
				return 0, fmt.Errorf("%d bytes left over at the end of a %s box", len(rest), typ)
			}
			if !headerBegins(rest, allowed(), size-at-tailNeed()) {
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
		n, err := checkBox(t, rest, size-at-8*int64(len(sh.kids)-1-k))
		if err != nil {
			return 0, err
		}
		kinds = append(kinds, t)
		at += n
	}
	// If the box's stated size says more bytes follow the last child seen
	// (whether the file ended on a child boundary or inside that child), a
	// box the grammar allows must still fit in the room left.
	if at < size && !headerBegins(nil, allowed(), size-at-tailNeed()) {
		return 0, fmt.Errorf("a %s box whose size leaves room for no box the grammar allows", typ)
	}
	// If the last child seen reaches the box's stated end (even when the
	// file ended inside that child), no further children can follow, so
	// every required part must already be present.
	if at == size && (k != len(sh.kids)-1 || count == 0) {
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
