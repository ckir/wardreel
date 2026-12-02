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
	// The open ftyp: major brand mp42, minor version 1, compatible brands
	// mp41, mp42, isom and hlsf.
	ftyp := b[:top[0].size]
	if string(ftyp[8:12]) != "mp42" || binary.BigEndian.Uint32(ftyp[12:]) != 1 || string(ftyp[16:]) != "mp41mp42isomhlsf" {
		t.Fatalf("open ftyp %q", ftyp[8:])
	}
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
		if n := filesIn(t, w.Dir); n != 0 {
			t.Errorf("slot of %d bytes: %d file(s) left", slot, n)
		}
	}
}

// The first of the three writes puts the index, less its header, at F+8:
// alone when the index is as large as the slot, otherwise followed by the
// header of a free box covering the rest of the slot, whose payload is the
// slot's own zero bytes (spec section 6.8).
func TestFinalWritesFillTheSlot(t *testing.T) {
	_, _, rec, _ := written(t)
	for _, m := range []int64{rec.SlotSize, rec.SlotSize - 8, rec.SlotSize - 16, 1000} {
		moov := make([]byte, m)
		binary.BigEndian.PutUint32(moov, uint32(m))
		copy(moov[4:], "moov")
		writes, err := finalWrites(rec, moov)
		if err != nil {
			t.Fatal(err)
		}
		first := writes[0]
		end, want := first.at+int64(len(first.data)), rec.FtypSize+m
		if m < rec.SlotSize {
			want += 8 // the free box's header
		}
		if first.at != rec.FtypSize+8 || end != want {
			t.Errorf("index of %d bytes: the first write covers %d to %d, want %d to %d", m, first.at, end, rec.FtypSize+8, want)
		}
		if m == rec.SlotSize {
			continue
		}
		free := first.data[m-8:]
		if string(free[4:8]) != "free" || int64(binary.BigEndian.Uint32(free)) != rec.SlotSize-m {
			t.Errorf("index of %d bytes: no free box of %d bytes after it", m, rec.SlotSize-m)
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
