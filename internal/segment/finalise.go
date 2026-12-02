package segment

import (
	"errors"
	"fmt"
	"os"
)

// ErrNoFit is returned by Finalise when the index does not fit the slot. The
// file is untouched; it has to be rewritten instead (Rewrite).
var ErrNoFit = errors.New("segment: the index does not fit the slot")

// ftypMinor is the minor version of both the open and the finished ftyp, as
// spec section 6.8 sets it: the third write changes only the brands.
const ftypMinor = 1

// finishedBrands are the brands of a finished file's ftyp, in order, repeated
// from the start when there is room for more (spec section 6.8, write 3).
var finishedBrands = [...]string{"isom", "iso2", "mp41", "mp42"}

// finishedFtyp is the ftyp of a finished file whose open ftyp was size bytes.
func finishedFtyp(size int64) []byte {
	payload := append([]byte("isom"), u32(ftypMinor)...)
	for i := 0; 8+int64(len(payload))+4 <= size; i++ {
		payload = append(payload, finishedBrands[i%len(finishedBrands)]...)
	}
	return mk("ftyp", payload)
}

// fits reports whether an index of m bytes can be written into a slot of s
// bytes: exactly, or with room for the header of a free box after it.
func fits(m, s int64) bool { return m == s || m <= s-8 }

// Finalise turns a segment file that is in the open layout into an ordinary
// MP4 in place (spec section 6.8, "Finalising"), by three writes, each
// followed by a sync:
//
//  1. the final moov, except its header, at F+8, then the header of a free
//     box filling the rest of the slot;
//  2. a 64-bit mdat header over the 16-byte free box, reaching to the end;
//  3. the finished ftyp and the moov header, over the ftyp and the slot's
//     header, in one write.
//
// Until the third write the file is still in the open layout. Because the
// same record always gives the same index, the writes can be repeated on a
// file where some of them have already been done.
//
// The file must end where the record says. When the index does not fit the
// slot, Finalise returns ErrNoFit and changes nothing.
func Finalise(path string, r *Record) error {
	moov, err := BuildIndex(r, 0)
	if err != nil {
		return err
	}
	if !fits(int64(len(moov)), r.SlotSize) {
		return ErrNoFit
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("segment: %w", err)
	}
	err = finalise(file, r, moov)
	if cerr := file.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("segment: %w", cerr)
	}
	return err
}

// write is one of the three finalising writes.
type write struct {
	at   int64
	data []byte
}

// finalWrites returns the three writes that finalise a file in place, in
// order, for an index that fits the slot.
func finalWrites(r *Record, moov []byte) ([]write, error) {
	m, f, s := int64(len(moov)), r.FtypSize, r.SlotSize
	first := append([]byte(nil), moov[8:]...)
	if m < s {
		first = append(first, freeHeader(s-m)...)
	}
	head := append(finishedFtyp(f), moov[:8]...)
	if int64(len(head)) != f+8 {
		return nil, fmt.Errorf("segment: ftyp of %d bytes cannot be rewritten", f)
	}
	return []write{
		{f + 8, first},
		{f + s, mdat64Header(r.End - (f + s))},
		{0, head},
	}, nil
}

func finalise(file *os.File, r *Record, moov []byte) error {
	st, err := file.Stat()
	if err != nil {
		return fmt.Errorf("segment: %w", err)
	}
	if st.Size() != r.End {
		return fmt.Errorf("segment: file is %d bytes, the record says %d", st.Size(), r.End)
	}
	writes, err := finalWrites(r, moov)
	if err != nil {
		return err
	}
	for _, w := range writes {
		if _, err := file.WriteAt(w.data, w.at); err != nil {
			return fmt.Errorf("segment: %w", err)
		}
		if err := file.Sync(); err != nil {
			return fmt.Errorf("segment: %w", err)
		}
	}
	return nil
}
