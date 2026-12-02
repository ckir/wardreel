package segment

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"os"
	"runtime/debug"
	"slices"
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
	b, _ := finishedBytes(t)
	mdat := findBox(t, b, "mdat")[0]
	cases := map[string][]byte{
		// a size field of 0, "to the end", is not accepted
		"an mdat with size field 0": func() []byte {
			x := append([]byte(nil), b...)
			binary.BigEndian.PutUint32(x[mdat.start:], 0)
			return x
		}(),
		// the mdat must end exactly at the end of the file
		"one byte appended": append(append([]byte(nil), b...), 0),
		// only the brands of a finished ftyp
		"a foreign brand": func() []byte {
			x := append([]byte(nil), b...)
			copy(x[16:20], "avc1")
			return x
		}(),
	}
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

// findBox returns the chain of boxes from the top of b down to the first box
// of each type in path, or nil if one is missing.
func findBox(t *testing.T, b []byte, path ...string) []box {
	t.Helper()
	parent := box{typ: "file", start: 0, size: int64(len(b)), hdr: 0}
	var chain []box
	for _, typ := range path {
		kids, err := children(b, 0, parent)
		if err != nil {
			t.Fatalf("%v: %v", path, err)
		}
		i := slices.IndexFunc(kids, func(k box) bool { return k.typ == typ })
		if i < 0 {
			return nil
		}
		parent = kids[i]
		chain = append(chain, kids[i])
	}
	return chain
}

// replaceBox puts repl in place of the box at the end of path, fixing the
// size of every box around it. In a finished file the free box after the
// moov takes up the difference, so the mdat, and every chunk, stays where
// it was.
func replaceBox(t *testing.T, b, repl []byte, path ...string) []byte {
	t.Helper()
	chain := findBox(t, b, path...)
	if chain == nil {
		t.Fatalf("no %v", path)
	}
	target := chain[len(chain)-1]
	delta := int64(len(repl)) - target.size
	out := append(append(append([]byte(nil), b[:target.start]...), repl...), b[target.end():]...)
	for _, c := range chain[:len(chain)-1] {
		binary.BigEndian.PutUint32(out[c.start:], uint32(c.size+delta))
	}
	at := chain[0].end() + delta // where the box after the moov now starts
	if string(out[at+4:at+8]) != "free" {
		return out
	}
	size := int64(binary.BigEndian.Uint32(out[at:])) - delta
	if size < 8 {
		t.Fatalf("the free box cannot take up %d bytes", delta)
	}
	rest := out[at+size+delta:]
	return append(append(append([]byte(nil), out[:at]...), append(freeHeader(size), make([]byte, size-8)...)...), rest...)
}

// A box shorter than the recorder writes it, with every size around it
// consistent, is damage in an open file (spec section 6.8, "The boxes
// recovery reads"). In a finished file rule 1 does not take it when it is a
// box rule 1 reads: the mvhd, the handler and the sample tables that place
// the samples. Classifying never panics on any of them.
func TestShrunkBoxesAreNeitherOpenNorClosed(t *testing.T) {
	_, open, _, _ := written(t)
	fin, _ := finishedBytes(t)
	trak := []string{"moov", "trak"}
	mdia := append(append([]string{}, trak...), "mdia")
	minf := append(append([]string{}, mdia...), "minf")
	stbl := append(append([]string{}, minf...), "stbl")
	paths := [][]string{
		{"moov", "mvhd"}, append(append([]string{}, trak...), "tkhd"), append(append([]string{}, mdia...), "mdhd"),
		append(append([]string{}, mdia...), "hdlr"), append(append([]string{}, minf...), "vmhd"),
		append(append([]string{}, minf...), "dinf"), append(append([]string{}, stbl...), "stsd"),
		append(append([]string{}, stbl...), "stts"), append(append([]string{}, stbl...), "stsc"),
		append(append([]string{}, stbl...), "stsz"), append(append([]string{}, stbl...), "stco"),
		append(append([]string{}, stbl...), "stss"), {"moov", "mvex", "trex"},
	}
	for name, src := range map[string][]byte{"open": open, "finished": fin} {
		base := int64(0)
		if name == "open" {
			base = int64(bytes.Index(src, []byte("moov"))) - 4
		}
		for _, p := range paths {
			chain := findBox(t, src[base:], p...)
			if chain == nil {
				continue
			}
			b := chain[len(chain)-1]
			for _, keep := range []int64{8, 9, 12, 16, 20, 24} {
				if keep >= b.size {
					continue
				}
				repl := append([]byte(nil), src[base+b.start:base+b.start+keep]...)
				binary.BigEndian.PutUint32(repl, uint32(keep))
				x := append(append([]byte(nil), src[:base]...), replaceBox(t, src[base:], repl, p...)...)
				func() {
					defer func() {
						if r := recover(); r != nil {
							t.Errorf("%s, %v cut to %d bytes: classifying panicked: %v", name, p, keep, r)
						}
					}()
					c := classifyBytes(t, x)
					read := slices.Contains([]string{"mvhd", "hdlr", "stsz", "stsc", "stco", "stss"}, p[len(p)-1])
					if name == "open" && c.Class != ClassDamaged || name == "finished" && read && c.Class == ClassClosed {
						t.Errorf("%s, %v cut to %d bytes: %v", name, p, keep, c)
					}
				}()
			}
		}
	}
}

// A finished file whose index breaks one requirement of rule 1 is not
// closed: rule 4 may restore it, or it is damaged (spec section 6.8, rule 1).
func TestIndexLookalikesAreNotClosed(t *testing.T) {
	fin, _ := finishedBytes(t)
	stbl := []string{"moov", "trak", "mdia", "minf", "stbl"}
	at := func(path ...string) box {
		chain := findBox(t, fin, path...)
		if chain == nil {
			t.Fatalf("no %v", path)
		}
		return chain[len(chain)-1]
	}
	edit := func(f func(x []byte)) []byte {
		x := append([]byte(nil), fin...)
		f(x)
		return x
	}
	dinf := at("moov", "trak", "mdia", "minf", "dinf")
	stss := at(append(stbl, "stss")...)
	stco := at(append(stbl, "stco")...)
	hdlr := at("moov", "trak", "mdia", "hdlr")
	mvhd := at("moov", "mvhd")
	// The keyframe table emptied, its size made to fit.
	empty := append([]byte{0, 0, 0, 16}, fin[stss.start+4:stss.start+16]...)
	binary.BigEndian.PutUint32(empty[12:], 0)
	// The chunk offsets as 64-bit ones, the first near the top of the range,
	// so that adding sample sizes to it wraps round.
	n := int(binary.BigEndian.Uint32(fin[stco.start+12:]))
	co64 := binary.BigEndian.AppendUint32(nil, uint32(16+8*n))
	co64 = append(append(co64, "co64"...), fin[stco.start+8:stco.start+16]...)
	for i := range n {
		off := uint64(binary.BigEndian.Uint32(fin[stco.start+16+4*int64(i):]))
		if i == 0 {
			off = math.MaxInt64 - 8
		}
		co64 = binary.BigEndian.AppendUint64(co64, off)
	}
	// Two bytes left over at the end of the ftyp, the free box after the
	// moov two shorter, so that the mdat stays where it was.
	moov := at("moov")
	free := findBox(t, fin, "free")[0]
	ragged := append(append([]byte(nil), fin[:moov.start]...), 'a', 'b')
	ragged = append(ragged, fin[moov.start:moov.end()]...)
	ragged = append(append(ragged, freeHeader(free.size-2)...), make([]byte, free.size-10)...)
	ragged = append(ragged, fin[free.end():]...)
	binary.BigEndian.PutUint32(ragged, uint32(moov.start+2))
	// A first chunk outside the mdat that no stsc entry describes: the
	// offsets gain one in front, and every entry starts one chunk later.
	skipped := replaceBox(t, fin, mk("stco", be32(0, uint32(n+1), 0), fin[stco.start+16:stco.end()]), append(stbl, "stco")...)
	stsc := findBox(t, skipped, append(stbl, "stsc")...)
	for e, sc := 0, stsc[len(stsc)-1]; e < int(binary.BigEndian.Uint32(skipped[sc.start+12:])); e++ {
		o := sc.start + 16 + 12*int64(e)
		binary.BigEndian.PutUint32(skipped[o:], binary.BigEndian.Uint32(skipped[o:])+1)
	}
	// One chunk of 2^31+1 samples of 2^32-1 bytes each, in a small file:
	// adding the sizes up would wrap round.
	mdat := findBox(t, fin, "mdat")[0]
	huge := replaceBox(t, fin, mk("stsz", be32(0, 0xFFFFFFFF, 0x80000001)), append(stbl, "stsz")...)
	huge = replaceBox(t, huge, mk("stsc", be32(0, 1, 1, 0x80000001, 1)), append(stbl, "stsc")...)
	huge = replaceBox(t, huge, mk("stco", be32(0, 1, uint32(mdat.payloadStart()))), append(stbl, "stco")...)
	huge = replaceBox(t, huge, mk("stss", be32(0, 1, 1)), append(stbl, "stss")...)
	// An mvhd with a 64-bit size of 108: its first byte after the header,
	// read as a version, is 0.
	wide := edit(func(x []byte) {
		binary.BigEndian.PutUint32(x[mvhd.start:], 1)
		binary.BigEndian.PutUint64(x[mvhd.start+8:], 108)
	})
	stsz := at(append(stbl, "stsz")...)
	// The sample sizes as one fixed size, with the old table left after it.
	fixedPlus := edit(func(x []byte) { binary.BigEndian.PutUint32(x[stsz.start+12:], 1) })
	// One sample more in the last chunk than the size table holds.
	sc := at(append(stbl, "stsc")...)
	last := sc.start + 16 + 12*int64(binary.BigEndian.Uint32(fin[sc.start+12:])-1)
	oneMore := edit(func(x []byte) {
		binary.BigEndian.PutUint32(x[last+4:], binary.BigEndian.Uint32(x[last+4:])+1)
	})
	cases := map[string][]byte{
		"a fixed sample size followed by a table": fixedPlus,
		"more chunk samples than sizes":           oneMore,
		"a first chunk no stsc entry describes":   skipped,
		"sample sizes that add up past 2^63":      huge,
		"an mvhd with a 64-bit size":              wide,
		"an ftyp with bytes left over":            ragged,
		"an mvex in the moov":                     edit(func(x []byte) { copy(x[dinf.start+4:], "mvex") }),
		"a free box in the moov":                  edit(func(x []byte) { copy(x[dinf.start+4:], "free") }),
		"a skip box in the moov":                  edit(func(x []byte) { copy(x[dinf.start+4:], "skip") }),
		"no mvhd":                                 edit(func(x []byte) { copy(x[mvhd.start+4:], "xvhd") }),
		"another major brand":                     edit(func(x []byte) { copy(x[8:12], "mp42") }),
		"no video track":                          edit(func(x []byte) { copy(x[hdlr.start+16:], "soun") }),
		"a keyframe table one too long": edit(func(x []byte) {
			binary.BigEndian.PutUint32(x[stss.start+12:], binary.BigEndian.Uint32(x[stss.start+12:])+1)
		}),
		"an empty keyframe table":   replaceBox(t, fin, empty, append(stbl, "stss")...),
		"a chunk offset that wraps": replaceBox(t, fin, co64, append(stbl, "stco")...),
	}
	for name, x := range cases {
		if c := classifyBytes(t, x); c.Class == ClassClosed {
			t.Errorf("%s: %v, want not closed", name, c)
		}
	}
}

// be32 joins 32-bit big-endian words.
func be32(v ...uint32) []byte {
	var b []byte
	for _, x := range v {
		b = binary.BigEndian.AppendUint32(b, x)
	}
	return b
}

// largest records the largest single read from a file of zeros that begins
// with prefix.
type largest struct {
	prefix []byte
	most   int
}

func (l *largest) ReadAt(p []byte, at int64) (int, error) {
	l.most = max(l.most, len(p))
	clear(p)
	if at < int64(len(l.prefix)) {
		copy(p, l.prefix[at:])
	}
	return len(p), nil
}

// A size field that claims most of a large file is not read whole: rule 1
// reads an ftyp only as large as the finished one, and rule 2 reads a first
// moov only when its header could be the recorder's. No read is larger than
// the largest slot, which rule 4 may read.
func TestHugeSizeFieldsAreNotReadWhole(t *testing.T) {
	_, open, rec, _ := written(t)
	hugeMoov := append([]byte(nil), open[:rec.MoovAt()+8]...)
	binary.BigEndian.PutUint32(hugeMoov[rec.MoovAt():], 0x7fffffff)
	for name, prefix := range map[string][]byte{
		"an ftyp of 128 MiB":            append(be32(128<<20), "ftypisom"...),
		"a 64-bit ftyp of 128 MiB":      append(append(be32(1), "ftyp"...), binary.BigEndian.AppendUint64(nil, 128<<20)...),
		"a first moov of size 2^31 - 1": hugeMoov,
	} {
		l := &largest{prefix: prefix}
		c, err := classify(reader{r: l, size: 128 << 20})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if l.most > MaxSlot+12 || c.Class != ClassDamaged {
			t.Errorf("%s: %v, largest read %d bytes; want damaged and no read over %d", name, c, l.most, MaxSlot+12)
		}
	}
}

// A finished moov nested deeper than the recorder writes is not walked to
// the bottom: walking it would overflow the stack and end the process.
func TestDeeplyNestedBoxesAreNotWalked(t *testing.T) {
	fin, _ := finishedBytes(t)
	ft := findBox(t, fin, "ftyp")[0]
	md := findBox(t, fin, "mdat")[0]
	const depth = 200000
	moov := make([]byte, 8+8*depth)
	binary.BigEndian.PutUint32(moov, uint32(len(moov)))
	copy(moov[4:], "moov")
	for i := range depth {
		binary.BigEndian.PutUint32(moov[8+8*i:], uint32(8*(depth-i)))
		copy(moov[12+8*i:], "dinf")
	}
	x := append(append(append([]byte(nil), fin[:ft.end()]...), moov...), fin[md.start:md.end()]...)
	// A small stack, so that a walk without a bound fails here quickly.
	defer debug.SetMaxStack(debug.SetMaxStack(16 << 20))
	if c := classifyBytes(t, x); c.Class == ClassClosed {
		t.Fatalf("%v, want not closed", c)
	}
}

func TestClassifyReportsDuration(t *testing.T) {
	path, openBytes, rec, _ := written(t)

	openC := classifyBytes(t, openBytes)
	if openC.Class != ClassOpen {
		t.Fatalf("open: got %v, want open", openC)
	}
	if !openC.DurationKnown || openC.Duration <= 0 {
		t.Fatalf("open: DurationKnown=%v Duration=%v, want true and > 0", openC.DurationKnown, openC.Duration)
	}

	if err := Finalise(path, rec); err != nil {
		t.Fatal(err)
	}
	closedBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	closedC := classifyBytes(t, closedBytes)
	if closedC.Class != ClassClosed {
		t.Fatalf("closed: got %v, want closed", closedC)
	}
	if !closedC.DurationKnown || closedC.Duration != openC.Duration {
		t.Fatalf("closed: DurationKnown=%v Duration=%v, want true and %v", closedC.DurationKnown, closedC.Duration, openC.Duration)
	}

	damagedC := classifyBytes(t, []byte("not an mp4 file at all!!"))
	if damagedC.Class != ClassDamaged {
		t.Fatalf("damaged: got %v, want damaged", damagedC)
	}
	if damagedC.DurationKnown {
		t.Fatalf("damaged: DurationKnown=true (Duration=%v), want false", damagedC.Duration)
	}
}

func TestMoovDuration(t *testing.T) {
	makeMoov := func(mvhd []byte) []byte {
		var out []byte
		out = binary.BigEndian.AppendUint32(out, uint32(8+len(mvhd)))
		out = append(out, "moov"...)
		out = append(out, mvhd...)
		return out
	}

	// Version 0: timescale at 20, duration (uint32) at 24.
	v0 := make([]byte, 108)
	binary.BigEndian.PutUint32(v0[0:], uint32(len(v0)))
	copy(v0[4:], "mvhd")
	binary.BigEndian.PutUint32(v0[20:], 90000)
	binary.BigEndian.PutUint32(v0[24:], 270000) // 3s
	if dur, ok := moovDuration(makeMoov(v0)); !ok || dur != 3*time.Second {
		t.Fatalf("v0: got (%v, %v), want (3s, true)", dur, ok)
	}

	// Version 1: timescale at 28, duration (uint64) at 32.
	v1 := make([]byte, 120)
	binary.BigEndian.PutUint32(v1[0:], uint32(len(v1)))
	copy(v1[4:], "mvhd")
	v1[8] = 1
	binary.BigEndian.PutUint32(v1[28:], 1000)
	binary.BigEndian.PutUint64(v1[32:], 4500) // 4.5s
	if dur, ok := moovDuration(makeMoov(v1)); !ok || dur != 4500*time.Millisecond {
		t.Fatalf("v1: got (%v, %v), want (4.5s, true)", dur, ok)
	}

	// Large timescale and remainder where rem*1e9 would overflow uint64 without Mul64/Div64.
	v1Large := make([]byte, 120)
	binary.BigEndian.PutUint32(v1Large[0:], uint32(len(v1Large)))
	copy(v1Large[4:], "mvhd")
	v1Large[8] = 1
	binary.BigEndian.PutUint32(v1Large[28:], 0xFFFFFFFF)
	binary.BigEndian.PutUint64(v1Large[32:], 0xFFFFFFFF+0x80000000) // ~1.5s
	if dur, ok := moovDuration(makeMoov(v1Large)); !ok || dur < 1499*time.Millisecond || dur > 1501*time.Millisecond {
		t.Fatalf("v1Large: got (%v, %v), want ~1.5s", dur, ok)
	}

	// Zero timescale -> false.
	v0Zero := append([]byte(nil), v0...)
	binary.BigEndian.PutUint32(v0Zero[20:], 0)
	if _, ok := moovDuration(makeMoov(v0Zero)); ok {
		t.Fatal("zero timescale: got ok=true, want false")
	}

	// Overflowing duration -> false.
	v1Overflow := append([]byte(nil), v1...)
	binary.BigEndian.PutUint32(v1Overflow[28:], 1)
	binary.BigEndian.PutUint64(v1Overflow[32:], math.MaxUint64)
	if _, ok := moovDuration(makeMoov(v1Overflow)); ok {
		t.Fatal("overflow duration: got ok=true, want false")
	}
}
