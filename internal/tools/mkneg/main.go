// Command mkneg makes the negative controls for the seek test (seekcheck)
// from an ordinary MP4 with one video track. Every change is made in place,
// so no sample moves and the chunk offsets stay right:
//
//	mkneg <in.mp4> <out-prefix>
//
// writes <out-prefix>-emptystss.mp4, whose keyframe table has no entries (the
// freed bytes become a free box inside the sample table), and
// <out-prefix>-elst2.mp4, whose presentation starts two pictures late (the
// edit list's media time moved on by two picture durations). A browser that
// seeks correctly in the input must fail the seek test on both.
package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: mkneg <in.mp4> <out-prefix>")
		os.Exit(2)
	}
	msg, err := run(os.Args[1], os.Args[2])
	if err != nil {
		fmt.Fprintln(os.Stderr, "mkneg:", err)
		os.Exit(1)
	}
	fmt.Println(msg)
}

// find returns the offset and size of the box at path inside buf[start:end].
func find(buf []byte, start, end int, path ...string) (int, int, error) {
	for p := start; p+8 <= end; {
		size := int(binary.BigEndian.Uint32(buf[p:]))
		hdr := 8
		if size == 1 {
			if p+16 > end {
				return 0, 0, fmt.Errorf("box at %d is cut short", p)
			}
			size, hdr = int(binary.BigEndian.Uint64(buf[p+8:])), 16
		}
		if size < hdr || size > end-p {
			return 0, 0, fmt.Errorf("box at %d has size %d", p, size)
		}
		if string(buf[p+4:p+8]) == path[0] {
			if len(path) == 1 {
				return p, size, nil
			}
			return find(buf, p+hdr, p+size, path[1:]...)
		}
		p += size
	}
	return 0, 0, fmt.Errorf("no %s box", path[0])
}

func run(in, prefix string) (string, error) {
	buf, err := os.ReadFile(in)
	if err != nil {
		return "", err
	}
	stbl := []string{"moov", "trak", "mdia", "minf", "stbl"}

	// The picture duration, from the first stts entry, in media time units.
	at, size, err := find(buf, 0, len(buf), append(stbl, "stts")...)
	if err != nil {
		return "", err
	}
	if size < 24 || binary.BigEndian.Uint32(buf[at+12:]) == 0 {
		return "", errors.New("stts has no entries")
	}
	frame := binary.BigEndian.Uint32(buf[at+20:])

	a := append([]byte(nil), buf...)
	at, size, err = find(a, 0, len(a), append(stbl, "stss")...)
	if err != nil {
		return "", err
	}
	if size < 24 {
		return "", errors.New("stss too small to leave room for a free box")
	}
	binary.BigEndian.PutUint32(a[at:], 16)   // stss: header, version and flags, entry count
	binary.BigEndian.PutUint32(a[at+12:], 0) // no entries
	binary.BigEndian.PutUint32(a[at+16:], uint32(size-16))
	copy(a[at+20:], "free")
	if err = os.WriteFile(prefix+"-emptystss.mp4", a, 0o644); err != nil {
		return "", err
	}

	b := append([]byte(nil), buf...)
	at, _, err = find(b, 0, len(b), "moov", "trak", "edts", "elst")
	if err != nil {
		return "", err
	}
	if b[at+8] != 0 || binary.BigEndian.Uint32(b[at+12:]) != 1 {
		return "", errors.New("expected an elst of version 0 with one entry")
	}
	mt := binary.BigEndian.Uint32(b[at+20:])
	binary.BigEndian.PutUint32(b[at+20:], mt+2*frame)
	if err = os.WriteFile(prefix+"-elst2.mp4", b, 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("picture %d ticks; edit list media time %d -> %d; keyframe table emptied (%d bytes freed)",
		frame, mt, mt+2*frame, size-16), nil
}
