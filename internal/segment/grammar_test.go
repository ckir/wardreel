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

// Files that miss the boxes the recorder writes by one detail are damage,
// never a creation stub to delete or a fragment to cut, even where the file
// ends inside the box that is wrong (spec section 6.8, "The boxes recovery
// reads": boxes as the recorder writes them, the bytes present of a cut box
// following the grammar as far as they go).
func TestNearMissesOfTheRecordersBoxesAreDamage(t *testing.T) {
	_, open, _, _ := written(t)
	at := func(path ...string) box {
		chain := findBox(t, open, path...)
		if chain == nil {
			t.Fatalf("no %v", path)
		}
		return chain[len(chain)-1]
	}
	stbl := []string{"moov", "trak", "mdia", "minf", "stbl"}
	// grown adds 4 to the size field of a box and of every box around it, and
	// ends the file 12 bytes into the box, so that only the box's own size
	// can show the damage.
	grown := func(path ...string) []byte {
		x := append([]byte(nil), open...)
		chain := findBox(t, open, path...)
		for _, c := range chain {
			binary.BigEndian.PutUint32(x[c.start:], uint32(c.size+4))
		}
		return x[:chain[len(chain)-1].start+12]
	}
	edit := func(cut int64, f func(x []byte)) []byte {
		x := append([]byte(nil), open...)
		f(x)
		if cut > 0 {
			x = x[:cut]
		}
		return x
	}
	stts, stsc := at(append(stbl, "stts")...), at(append(stbl, "stsc")...)
	stsd := at(append(stbl, "stsd")...)
	mvhd := at("moov", "mvhd")
	moov, mvex := at("moov"), at("moov", "mvex")
	trun := at("moof", "traf", "trun")
	cases := map[string][]byte{
		"an mvhd of another size":  grown("moov", "mvhd"),
		"a tkhd of another size":   grown("moov", "trak", "tkhd"),
		"an mdhd of another size":  grown("moov", "trak", "mdia", "mdhd"),
		"a trex of another size":   grown("moov", "mvex", "trex"),
		"an mfhd of another size":  grown("moof", "mfhd"),
		"an mvhd with timescale 0": edit(0, func(x []byte) { binary.BigEndian.PutUint32(x[mvhd.start+20:], 0) }),
		// the sample tables in another order
		"stsc before stts": edit(0, func(x []byte) {
			s := append([]byte(nil), x[stts.start:stts.end()]...)
			copy(x[stts.start:], x[stsc.start:stsc.end()])
			copy(x[stsc.start:], s)
		}),
		// an stsd whose one description, filling it, is too small to be a
		// box, the file ending inside it
		"an stsd of 20 bytes": replaceBox(t, open,
			[]byte{0, 0, 0, 20, 's', 't', 's', 'd', 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 4}, append(stbl, "stsd")...)[:stsd.start+18],
		// a cut field whose bytes present are already wrong
		"a cut stsd count":   edit(stsd.start+14, func(x []byte) { x[stsd.start+13] = 0xff }),
		"a cut set of flags": edit(trun.start+10, func(x []byte) { x[trun.start+9] = 0xff }),
		// mvex and moov 4 bytes longer, the file ending 2 bytes after the last
		// trex: no box of 8 bytes fits in the 4 left, so the 2 bytes begin none
		"a header with no room": edit(mvex.end()+2, func(x []byte) {
			binary.BigEndian.PutUint32(x[mvex.start:], uint32(mvex.size+4))
			binary.BigEndian.PutUint32(x[moov.start:], uint32(moov.size+4))
		}),
	}
	for name, x := range cases {
		if c := classifyBytes(t, x); c.Class != ClassDamaged {
			t.Errorf("%s: %v, want damaged", name, c)
		}
	}
}
