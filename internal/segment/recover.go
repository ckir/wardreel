package segment

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
)

// stub applies rule 2: a file left by a crash during creation. It is empty,
// or it is, from its first byte to its last, the beginning of the head the
// recorder writes in one piece: the open ftyp, a slot header of a size the
// recorder can write, zero bytes, the 16-byte free box, and the beginning of
// a first moov that follows the grammar as far as its bytes go and whose
// stated end lies beyond the end of the file.
func stub(rd reader) (bool, error) {
	if rd.size == 0 {
		return true, nil
	}
	F := int64(len(openFtyp))
	b, err := rd.bytes(0, min(rd.size, F+8))
	if err != nil {
		return false, err
	}
	if !bytes.HasPrefix(openFtyp, b[:min(int64(len(b)), F)]) {
		return false, nil
	}
	if rd.size <= F {
		return true, nil
	}
	h := b[F:]
	if len(h) < 8 {
		return slotHeaderBegins(F, h), nil
	}
	S := int64(binary.BigEndian.Uint32(h))
	if string(h[4:8]) != "free" || !slotOK(F, S) {
		return false, nil
	}
	// Every slot byte present is zero.
	for at := F + 8; at < min(rd.size, F+S); at += 1 << 20 {
		chunk, err := rd.bytes(at, min(1<<20, min(rd.size, F+S)-at))
		if err != nil {
			return false, err
		}
		if !allZero(chunk) {
			return false, nil
		}
	}
	if rd.size <= F+S {
		return true, nil
	}
	got, err := rd.bytes(F+S, min(16, rd.size-(F+S)))
	if err != nil {
		return false, err
	}
	if !bytes.HasPrefix(openSixteen, got) {
		return false, nil
	}
	at := F + S + 16
	if rd.size <= at {
		return true, nil
	}
	mh, err := rd.bytes(at, min(rd.size-at, 8))
	if err != nil {
		return false, err
	}
	if len(mh) < 8 {
		return headerBegins(mh, []string{"moov"}, maxFirstMoov), nil
	}
	size := int64(binary.BigEndian.Uint32(mh))
	// Only a header the recorder could have written is read on from, so
	// that what is read is less than maxFirstMoov.
	if string(mh[4:8]) != "moov" || size < 8 || size > maxFirstMoov {
		return false, nil
	}
	if at+size <= rd.size {
		return false, nil // the first moov is complete: not a stub
	}
	mb, err := rd.bytes(at, rd.size-at) // less than the moov's size
	if err != nil {
		return false, err
	}
	_, err = checkBox("moov", mb, maxFirstMoov)
	return err == nil, nil
}

// openSixteen is the 16-byte box after the slot, as the recorder writes it
// when it creates a file.
var openSixteen = append(freeHeader(16), make([]byte, 8)...)

// slotHeaderBegins reports whether h, fewer than 8 bytes, can begin the
// header of a slot the recorder could have written after an ftyp of f bytes.
func slotHeaderBegins(f int64, h []byte) bool {
	n := min(len(h), 4)
	lo, hi := int64(0), int64(0)
	for i := range 4 {
		lo <<= 8
		hi <<= 8
		if i < n {
			lo |= int64(h[i])
			hi |= int64(h[i])
		} else {
			hi |= 0xff
		}
	}
	lo, hi = max(lo, MinSlot), min(hi, MaxSlot+12)
	first := lo + (16-(f+lo)%16)%16 // the first size from lo that ends on a multiple of 16
	if first > hi {
		return false
	}
	return len(h) <= 4 || bytes.HasPrefix([]byte("free"), h[4:])
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// readFirstMoov reads the first moov at the given offset and checks it against
// the grammar. why says what is wrong when there is no complete first moov
// there that follows the grammar; err is only a read error.
func readFirstMoov(rd reader, at int64) (moov []byte, tracks []trackInfo, why string, err error) {
	if at+8 > rd.size {
		return nil, nil, "the file ends before the first moov", nil
	}
	h, err := rd.bytes(at, 8)
	if err != nil {
		return nil, nil, "", err
	}
	size := int64(binary.BigEndian.Uint32(h))
	if string(h[4:8]) != "moov" || size < 8 || size > maxFirstMoov || at+size > rd.size {
		return nil, nil, fmt.Sprintf("no complete first moov at %d", at), nil
	}
	moov, err = rd.bytes(at, size)
	if err != nil {
		return nil, nil, "", err
	}
	if _, err := checkBox("moov", moov, maxFirstMoov); err != nil {
		return nil, nil, "the first moov is not one the recorder writes: " + err.Error(), nil
	}
	if tracks, err = moovTracks(moov); err != nil {
		return nil, nil, "the first moov is not one the recorder writes: " + err.Error(), nil
	}
	return moov, tracks, "", nil
}

// openLayout applies rule 3 to a file whose head is the open layout with a
// slot of S bytes. fits is false when the rule does not apply: the first moov
// is not complete or does not follow the grammar.
func openLayout(rd reader, F, S int64) (c Classification, fits bool, err error) {
	moov, tracks, why, err := readFirstMoov(rd, F+S+16)
	if err != nil || why != "" {
		return Classification{}, false, err
	}
	c, err = rebuild(rd, F, S, moov, tracks, F+S+16+int64(len(moov)), true)
	if err != nil {
		return Classification{}, true, err
	}
	c.Rule = 3
	if c.Class == ClassDamaged {
		return c, true, nil
	}
	if c.Record == nil {
		c.Class = ClassEmpty
		if c.Reason == "" {
			c.Reason = "no complete fragment"
		}
		return c, true, nil
	}
	c.Class = ClassOpen
	return c, true, nil
}

// interrupted applies rule 4: finalising was interrupted.
func interrupted(rd reader) (Classification, error) {
	F := int64(len(openFtyp))
	if rd.size < F+16 {
		return damaged(5, "too short to be a segment")
	}
	b, err := rd.bytes(0, F+16)
	if err != nil {
		return Classification{}, err
	}
	fin := finishedFtyp(F)
	for i := int64(0); i < F; i++ {
		if b[i] != openFtyp[i] && b[i] != fin[i] {
			return damaged(5, "not a segment: the file starts with bytes neither of the recorder's ftyps has")
		}
	}
	// The first moov is looked for first where the slot's own header says
	// the slot ends, after the 16 bytes there.
	moovAt := int64(-1)
	if X := int64(binary.BigEndian.Uint32(b[F:])); string(b[F+4:F+8]) == "free" && slotOK(F, X) && F+X+16+16 <= rd.size {
		ok, err := slotPlace(rd, F, X, b[F+8:F+16])
		if err != nil {
			return Classification{}, err
		}
		if ok {
			moovAt = F + X + 16
		}
	}
	// Otherwise directly after the 64-bit mdat header that the second write
	// put after the slot, looked for at every multiple of 16 from 64 KiB to
	// 16 MiB + 4 KiB.
	if moovAt < 0 {
		lo, hi := int64(MinSlot), min(int64(MaxSlot+4<<10), rd.size-16)
		if hi >= lo {
			region, err := rd.bytes(lo, hi-lo+16)
			if err != nil {
				return Classification{}, err
			}
			for off := lo; off <= hi; off += 16 {
				i := off - lo
				if binary.BigEndian.Uint32(region[i:]) == 1 && string(region[i+4:i+8]) == "mdat" &&
					int64(binary.BigEndian.Uint64(region[i+8:])) == rd.size-off && off >= F+MinSlot {
					moovAt = off + 16
					break
				}
			}
		}
	}
	if moovAt < 0 {
		return damaged(5, "no first moov found where finalising would have left it")
	}
	moov, tracks, why, err := readFirstMoov(rd, moovAt)
	if err != nil {
		return Classification{}, err
	}
	if why != "" {
		return damaged(4, "finalising was interrupted, but %s", why)
	}
	c, err := rebuild(rd, F, moovAt-16-F, moov, tracks, moovAt+int64(len(moov)), false)
	if err != nil {
		return Classification{}, err
	}
	c.Rule = 4
	if c.Class == ClassDamaged {
		return c, nil
	}
	if c.Record == nil {
		return damaged(4, "finalising was interrupted, but no fragment follows the first moov")
	}
	c.Class = ClassInterrupted
	return c, nil
}

// slotPlace reports whether the first moov may be taken from after a slot
// of X bytes, as the slot's own header says: the 8 bytes at F+8 (got) must
// be the size and type of that moov's mvhd, which the first write put there
// and synced before the second write started, and each of the 16 bytes at
// F+X must be the byte that either the open layout or the second write puts
// there.
func slotPlace(rd reader, F, X int64, got []byte) (bool, error) {
	mvhd, err := rd.bytes(F+X+16+8, 8)
	if err != nil {
		return false, err
	}
	if !bytes.Equal(mvhd, got) || string(got[4:8]) != "mvhd" {
		return false, nil
	}
	sixteen, err := rd.bytes(F+X, 16)
	if err != nil {
		return false, err
	}
	second := mdat64Header(rd.size - (F + X))
	for i, c := range sixteen {
		if c != openSixteen[i] && c != second[i] {
			return false, nil
		}
	}
	return true, nil
}

// rebuild reads the fragments that follow the first moov, from offset from,
// and builds the record a normal close would have had. With mayCut (rule 3),
// complete fragments may be followed by a fragment cut short by the end of
// the file or by bytes that are all zero, and CutTo says where those begin;
// without it (rule 4), complete fragments must reach exactly the end of the
// file. A file whose contents are not as expected is reported as
// ClassDamaged; a nil Record means no complete fragment was found. An error
// is a read error.
func rebuild(rd reader, F, S int64, moov []byte, tracks []trackInfo, from int64, mayCut bool) (Classification, error) {
	rule := 3
	if !mayCut {
		rule = 4
	}
	bad := func(format string, args ...any) (Classification, error) {
		return damaged(rule, format, args...)
	}
	rec := &Record{FtypSize: F, SlotSize: S, Moov: append([]byte(nil), moov...)}
	for _, t := range tracks {
		rec.Tracks = append(rec.Tracks, Track{ID: t.id})
	}
	cut := func(at int64, why string) (Classification, error) {
		if !mayCut {
			return bad("the fragments do not reach the end of the file: %s at %d", why, at)
		}
		c, err := finish(rd, rec, tracks, at, rule)
		if err == nil && c.Class != ClassDamaged {
			c.Reason = fmt.Sprintf("%s at %d, %d bytes", why, at, rd.size-at)
		}
		return c, err
	}
	p := from
	for p < rd.size {
		rem := rd.size - p
		h, err := rd.bytes(p, min(rem, 8))
		if err != nil {
			return Classification{}, err
		}
		if allZero(h) {
			// Zeros where a fragment would begin: after a power cut a file
			// can be longer than what reached the disc. Only zeros to the end.
			zero, err := zerosToEnd(rd, p)
			if err != nil {
				return Classification{}, err
			}
			if zero {
				return cut(p, "zero bytes after the last complete fragment")
			}
			return bad("zero bytes at %d, where a fragment should be, followed by other bytes", p)
		}
		if rem < 8 {
			if headerBegins(h, []string{"moof"}, maxMoof) {
				return cut(p, "the beginning of a moof header")
			}
			return bad("%d bytes at %d that begin no moof", rem, p)
		}
		size := int64(binary.BigEndian.Uint32(h))
		if string(h[4:8]) != "moof" || size < 8 || size > maxMoof {
			return bad("a %q box of %d bytes at %d where a fragment should be", h[4:8], size, p)
		}
		mb, err := rd.bytes(p, min(rem, size))
		if err != nil {
			return Classification{}, err
		}
		if _, err := checkMoof(mb); err != nil {
			return bad("the moof at %d: %v", p, err)
		}
		if p+size > rd.size {
			return cut(p, "a moof cut short")
		}
		mf := box{typ: "moof", start: p, size: size, hdr: 8}
		fr, err := readMoof(mb, mf, tracks)
		if err != nil {
			return bad("the fragment at %d: %v", p, err)
		}
		if 8+fr.dataSize > 0xffffffff {
			return bad("the moof at %d calls for an mdat too large for an 8-byte header", p)
		}
		want := append(u32(uint32(8+fr.dataSize)), "mdat"...)
		at := mf.end()
		mh, err := rd.bytes(at, min(8, rd.size-at))
		if err != nil {
			return Classification{}, err
		}
		if !bytes.HasPrefix(want, mh) {
			return bad("the box at %d is not the mdat of %d bytes its moof calls for", at, 8+fr.dataSize)
		}
		if len(mh) < 8 {
			return cut(p, "a fragment cut short in its mdat header")
		}
		md := box{typ: "mdat", start: at, size: 8 + fr.dataSize, hdr: 8}
		if md.end() > rd.size {
			return cut(p, "a fragment cut short in its mdat")
		}
		for _, t := range tracks {
			run, ok := fr.runs[t.id]
			if !ok {
				continue
			}
			end := run.Offset
			for _, s := range run.Samples {
				end += int64(s.Size)
			}
			if run.Offset < md.payloadStart() || end > md.end() {
				return bad("the fragment at %d places samples outside its mdat", p)
			}
			for i := range rec.Tracks {
				if rec.Tracks[i].ID == t.id {
					rec.Tracks[i].Runs = append(rec.Tracks[i].Runs, run)
				}
			}
		}
		p = md.end()
	}
	return finish(rd, rec, tracks, 0, rule)
}

// zerosToEnd reports whether every byte from at to the end of the file is
// zero.
func zerosToEnd(rd reader, at int64) (bool, error) {
	for ; at < rd.size; at += 1 << 20 {
		b, err := rd.bytes(at, min(1<<20, rd.size-at))
		if err != nil {
			return false, err
		}
		if !allZero(b) {
			return false, nil
		}
	}
	return true, nil
}

// finish completes a rebuilt record: it checks each picture's keyframe flag
// against the picture itself, which decides, notes where the file is to be
// cut, and builds the index. The index is built before anything is cut, so a
// file whose index cannot be built is damaged and is not modified.
func finish(rd reader, rec *Record, tracks []trackInfo, cutTo int64, rule int) (Classification, error) {
	c := Classification{CutTo: cutTo}
	any := false
	for ti, t := range tracks {
		tr := &rec.Tracks[ti]
		if len(tr.Runs) > 0 {
			any = true
		}
		if !t.video {
			continue
		}
		n, keys := 0, 0
		for ri := range tr.Runs {
			run := &tr.Runs[ri]
			at := run.Offset
			for si := range run.Samples {
				s := &run.Samples[si]
				n++
				key, err := pictureIsKeyframe(rd, at, s.Size, t.codec)
				if err != nil {
					if isRead(err) {
						return Classification{}, err
					}
					return damaged(rule, "track %d picture %d: %v", t.id, n, err)
				}
				if key != s.Sync {
					c.Mismatches = append(c.Mismatches, n)
					s.Sync = key
				}
				if key {
					keys++
				}
				at += int64(s.Size)
			}
		}
		if n > 0 && keys == 0 {
			return damaged(rule, "track %d: no picture is a keyframe", t.id)
		}
	}
	if !any {
		return c, nil
	}
	rec.End = rd.size
	if cutTo > 0 {
		rec.End = cutTo
	}
	moov, err := BuildIndex(rec, 0)
	if err != nil {
		return damaged(rule, "the index cannot be built: %v", err)
	}
	c.Duration, c.DurationKnown = moovDuration(moov)
	c.Record = rec
	return c, nil
}

// Outcome is what Repair did to a file.
type Outcome int

// The outcomes of Repair.
const (
	Untouched Outcome = iota // closed or damaged, or could not be cut: left as it is
	Deleted                  // a creation stub, or an open file with no complete fragment
	Finalised                // now an ordinary MP4
	Cut                      // cut back to its last complete fragment, then not finalised
)

// RepairError is returned when a file should have been finalised and could
// not be, for lack of space or an I/O error: the segment is unfinalised. The
// Outcome says whether the file was cut first (Cut) or not (Untouched); a
// cut file keeps the open layout and classifies the same way again.
type RepairError struct{ Err error }

func (e RepairError) Error() string { return fmt.Sprintf("segment: could not finalise: %v", e.Err) }
func (e RepairError) Unwrap() error { return e.Err }

func (c Classification) String() string {
	return fmt.Sprintf("%s (%s)", c.Class, c.Reason)
}

// Repair acts on a classification of the file at path (spec section 6.8,
// "Recovery and reindex"): it deletes a creation stub and an open file with
// no complete fragment; it cuts off a fragment cut short and finalises an
// open file; it finalises again a file whose finalising was interrupted,
// rewriting either when the index does not fit; and it leaves closed and
// damaged files untouched. A file that should have been finalised and could
// not be is left as it is and a RepairError is returned: the segment is
// unfinalised.
func Repair(ctx context.Context, path string, c Classification, free FreeSpace) (Outcome, error) {
	switch c.Class {
	case ClassClosed, ClassDamaged:
		return Untouched, nil
	case ClassStub, ClassEmpty:
		if err := os.Remove(path); err != nil {
			return Untouched, RepairError{err}
		}
		return Deleted, nil
	case ClassOpen, ClassInterrupted:
		if c.CutTo > 0 {
			if err := os.Truncate(path, c.CutTo); err != nil {
				return Untouched, RepairError{err}
			}
		}
		if err := FinaliseOrRewrite(ctx, path, c.Record, free); err != nil {
			if c.CutTo > 0 {
				return Cut, RepairError{err}
			}
			return Untouched, RepairError{err}
		}
		return Finalised, nil
	}
	return Untouched, fmt.Errorf("segment: unknown class %d", c.Class)
}
