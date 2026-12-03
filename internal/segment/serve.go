package segment

import (
	"encoding/binary"
	"fmt"
	"os"
	"slices"
)

const maxOpenFtypSize = 1024

var openCompatibleBrands = [...]string{"mp41", "mp42", "isom", "hlsf"}

// ValidateOpenHead checks that path begins with the open segment layout
// created by Writer.open() up to and including the 16-byte free box and a
// following moov box that fits within the file (spec sections 6.5 and 6.8).
// It reads only the box headers and the ftyp box without loading the rest of
// the file into memory.
func ValidateOpenHead(path string) error {
	f, err := OpenForRead(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return ValidateOpenHeadFile(f)
}

// ValidateOpenHeadFile checks that f begins with the open segment layout
// created by Writer.open() up to and including the 16-byte free box and a
// following moov box that fits within the file (spec sections 6.5 and 6.8).
// It uses f.Stat and f.ReadAt so the file's current seek offset is unchanged.
func ValidateOpenHeadFile(f *os.File) error {
	st, err := f.Stat()
	if err != nil {
		return fmt.Errorf("segment: stat %q: %w", f.Name(), err)
	}
	fileSize := st.Size()

	ftyp, err := readBoxAt(f, 0, fileSize)
	if err != nil {
		return err
	}
	if ftyp.typ != "ftyp" || ftyp.hdr != 8 || ftyp.size < 20 || (ftyp.size-16)%4 != 0 || ftyp.size > maxOpenFtypSize || ftyp.end() > fileSize {
		return fmt.Errorf("segment: invalid open ftyp box (type=%q size=%d hdr=%d)", ftyp.typ, ftyp.size, ftyp.hdr)
	}

	ftypBytes := make([]byte, ftyp.size)
	if _, err := f.ReadAt(ftypBytes, 0); err != nil {
		return fmt.Errorf("segment: read ftyp: %w", err)
	}
	if string(ftypBytes[8:12]) != "mp42" {
		return fmt.Errorf("segment: unexpected ftyp major brand %q", string(ftypBytes[8:12]))
	}
	for p := 16; p+4 <= len(ftypBytes); p += 4 {
		brand := string(ftypBytes[p : p+4])
		if !slices.Contains(openCompatibleBrands[:], brand) {
			return fmt.Errorf("segment: unexpected ftyp compatible brand %q", brand)
		}
	}

	slot, err := readBoxAt(f, ftyp.end(), fileSize)
	if err != nil {
		return err
	}
	if slot.typ != "free" || slot.hdr != 8 || slot.end() > fileSize {
		return fmt.Errorf("segment: invalid open slot box (type=%q size=%d hdr=%d)", slot.typ, slot.size, slot.hdr)
	}

	free16, err := readBoxAt(f, slot.end(), fileSize)
	if err != nil {
		return err
	}
	if free16.typ != "free" || free16.hdr != 8 || free16.size != 16 || free16.end() > fileSize {
		return fmt.Errorf("segment: invalid 16-byte free box (type=%q size=%d hdr=%d)", free16.typ, free16.size, free16.hdr)
	}

	moov, err := readBoxAt(f, free16.end(), fileSize)
	if err != nil {
		return err
	}
	if moov.typ != "moov" || moov.hdr != 8 || moov.end() > fileSize {
		return fmt.Errorf("segment: invalid open moov box (type=%q size=%d hdr=%d)", moov.typ, moov.size, moov.hdr)
	}
	return nil
}

func readBoxAt(f *os.File, at, limit int64) (box, error) {
	if at+8 > limit {
		return box{}, errBox{at, "header cut short"}
	}
	var hdr [16]byte
	if _, err := f.ReadAt(hdr[:8], at); err != nil {
		return box{}, fmt.Errorf("segment: read box header at %d: %w", at, err)
	}
	n := 8
	if binary.BigEndian.Uint32(hdr[:4]) == 1 {
		if at+16 > limit {
			return box{}, errBox{at, "64-bit header cut short"}
		}
		if _, err := f.ReadAt(hdr[8:16], at+8); err != nil {
			return box{}, fmt.Errorf("segment: read 64-bit box header at %d: %w", at, err)
		}
		n = 16
	}
	return readBox(hdr[:n], at, at, limit)
}
