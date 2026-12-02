package segment

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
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
			at := last + int64(binary.BigEndian.Uint32(b[last:])) // the mdat after the last moof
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

	// A cut file whose index does not fit the slot, with no room to rewrite
	// it: the cut stands, the file stays in the open layout, and the outcome
	// says so.
	big := bigRecording(t, false)
	whole, err := os.ReadFile(big.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(big.Path, append(whole, 0, 0, 0), 0o644); err != nil {
		t.Fatal(err)
	}
	bc, err := Classify(big.Path)
	if err != nil || bc.CutTo != int64(len(whole)) {
		t.Fatalf("big file with three stray bytes: %v, %v", bc, err)
	}
	noRoom := func(string) (uint64, error) { return 0, nil }
	out, err = Repair(ctx, big.Path, bc, noRoom)
	var re RepairError
	if out != Cut || !errors.As(err, &re) {
		t.Errorf("cut, then no room to rewrite: %v, %v", out, err)
	}
	if again, err := Classify(big.Path); err != nil || again.Class != ClassOpen || again.CutTo != 0 {
		t.Errorf("after the cut: %v, %v; want open with nothing more to cut", again, err)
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

// A box whose stated size runs past the end of the file, whether the file
// ends on a child boundary or inside its last child, is cut short only if
// the remaining room fits a box the grammar allows (or if that child reaches
// the box's end with every required part already present); otherwise its
// size is wrong, and the file is damaged, never deleted or cut (spec
// section 6.8).
func TestGrownBoxEndingAtAChildIsDamage(t *testing.T) {
	_, b, rec, _ := written(t)
	starts := fragmentStarts(t, b)
	mv := rec.MoovAt()
	moov := append([]byte(nil), b[:mv+int64(len(rec.Moov))]...)
	binary.BigEndian.PutUint32(moov[mv:], uint32(len(rec.Moov))+20) // nothing may follow the mvex
	mvexAt := mv + int64(bytes.Index(rec.Moov, []byte("mvex"))) - 4
	moovInMvex := append([]byte(nil), b[:mvexAt+12]...)
	binary.BigEndian.PutUint32(moovInMvex[mv:], uint32(len(rec.Moov))+20)
	shrunkMoov := append([]byte(nil), b[:mv+20]...)
	binary.BigEndian.PutUint32(shrunkMoov[mv:], 116) // fits mvhd only, no trak or mvex
	first := append([]byte(nil), b[:starts[0]+24]...)
	binary.BigEndian.PutUint32(first[starts[0]:], 25) // one byte left: no traf fits
	third := append([]byte(nil), b[:starts[2]+24]...)
	binary.BigEndian.PutUint32(third[starts[2]:], 28) // four bytes left: no traf fits
	thirdSize := binary.BigEndian.Uint32(b[starts[2]:])
	thirdInTraf := append([]byte(nil), b[:starts[2]+36]...)
	binary.BigEndian.PutUint32(thirdInTraf[starts[2]:], thirdSize+1) // one byte left after traf
	shrunkMoof := append([]byte(nil), b[:starts[2]+12]...)
	binary.BigEndian.PutUint32(shrunkMoof[starts[2]:], 24) // fits mfhd only, no traf
	for name, x := range map[string][]byte{
		"a first moov grown past its mvex":                moov,
		"a first moov grown past its mvex, cut in mvex":   moovInMvex,
		"a first moov shrunk to mvhd only, cut in mvhd":   shrunkMoov,
		"the first moof with room for no traf":            first,
		"the third moof with room for no traf":            third,
		"the third moof grown by 1 byte, cut in traf":     thirdInTraf,
		"the third moof shrunk to mfhd only, cut in mfhd": shrunkMoof,
	} {
		if c := classifyBytes(t, x); c.Class != ClassDamaged {
			t.Errorf("%s: %v, want damaged", name, c)
		}
	}
}

// A trun whose size cannot hold a whole number of samples, in a fragment the
// file ends inside, is damage, not a fragment cut short.
func TestTrunTooSmallForASampleIsDamage(t *testing.T) {
	_, b, _, _ := written(t)
	starts := fragmentStarts(t, b)
	for _, i := range []int{0, 2} {
		at := starts[i] + int64(bytes.Index(b[starts[i]:], []byte("trun"))) - 4
		x := append([]byte(nil), b[:at+12]...)
		binary.BigEndian.PutUint32(x[at:], 12)
		if c := classifyBytes(t, x); c.Class != ClassDamaged {
			t.Errorf("fragment %d: %v, want damaged", i+1, c)
		}
	}
	// Cut after the flags, before the sample count: a size of 20 bytes
	// holds no sample, and a size one word more than a whole number of
	// samples holds none either.
	at := starts[2] + int64(bytes.Index(b[starts[2]:], []byte("trun"))) - 4
	size := int64(binary.BigEndian.Uint32(b[at:]))
	count := int64(binary.BigEndian.Uint32(b[at+12:]))
	per := (size - 20) / count // bytes a sample
	for _, bad := range []int64{20, 20 + per + 4} {
		x := append([]byte(nil), b[:at+12]...)
		binary.BigEndian.PutUint32(x[at:], uint32(bad))
		if c := classifyBytes(t, x); c.Class != ClassDamaged {
			t.Errorf("a trun of %d bytes, cut after its flags: %v, want damaged", bad, c)
		}
	}
	// Cut right after the trun header (before the flags): 40 bytes leaves
	// 20 bytes for samples, which fits neither 2, 3 nor 4 words a sample.
	impossible := append([]byte(nil), b[:at+8]...)
	binary.BigEndian.PutUint32(impossible[at:], 40)
	if c := classifyBytes(t, impossible); c.Class != ClassDamaged {
		t.Errorf("a trun of 40 bytes, cut after its header: %v, want damaged", c)
	}
	// Cut after the third payload byte: p[2] already carries the 0x400 and
	// 0x800 bits, fixing the sample width to 3+ words, so 28 bytes (2 words)
	// cannot fit one sample.
	threeBytes := append([]byte(nil), b[:at+11]...)
	binary.BigEndian.PutUint32(threeBytes[at:], 28)
	threeBytes[at+10] |= 0x04 // 0x400: sample flags present -> at least 3 words/sample
	if c := classifyBytes(t, threeBytes); c.Class != ClassDamaged {
		t.Errorf("a trun of 28 bytes with 0x400 set, cut at 3 payload bytes: %v, want damaged", c)
	}
}

// Decode times so large that converting them to the movie timescale would
// wrap round make the index impossible: the file is damaged.
func TestDecodeTimePastTheRangeIsDamage(t *testing.T) {
	_, b, _, _ := written(t)
	x := append([]byte(nil), b...)
	for _, s := range fragmentStarts(t, b) {
		at := s + int64(bytes.Index(x[s:], []byte("tfdt"))) - 4
		if x[at+8] != 1 {
			t.Fatalf("a tfdt of version %d", x[at+8])
		}
		binary.BigEndian.PutUint64(x[at+12:], binary.BigEndian.Uint64(x[at+12:])+math.MaxUint64/1000+1)
	}
	if c := classifyBytes(t, x); c.Class != ClassDamaged {
		t.Fatalf("%v, want damaged", c)
	}
}
