package segment

import (
	"encoding/binary"
	"fmt"
)

// box is an ISO base media file box found in a byte slice.
type box struct {
	typ   string
	start int64 // offset of the box's first byte
	size  int64 // whole box, header included
	hdr   int64 // header size: 8, or 16 for a 64-bit size
}

func (b box) end() int64          { return b.start + b.size }
func (b box) payloadStart() int64 { return b.start + b.hdr }

// errBox reports a box whose header cannot be right.
type errBox struct {
	at  int64
	why string
}

func (e errBox) Error() string { return fmt.Sprintf("segment: box at %d: %s", e.at, e.why) }

// readBox reads the header of the box starting at buf[at-base:], where base
// is the file offset of buf[0] and limit the file offset the box must not
// pass. A size of 0 ("to the end") is refused: no box wardreel reads may use
// it.
func readBox(buf []byte, base, at, limit int64) (box, error) {
	i := at - base
	if i < 0 || i+8 > int64(len(buf)) || at+8 > limit {
		return box{}, errBox{at, "header cut short"}
	}
	size := int64(binary.BigEndian.Uint32(buf[i:]))
	hdr := int64(8)
	switch size {
	case 0:
		return box{}, errBox{at, "size 0"}
	case 1:
		if i+16 > int64(len(buf)) || at+16 > limit {
			return box{}, errBox{at, "64-bit header cut short"}
		}
		u := binary.BigEndian.Uint64(buf[i+8:])
		if u > 1<<62 {
			return box{}, errBox{at, "size out of range"}
		}
		size, hdr = int64(u), 16
	}
	if size < hdr {
		return box{}, errBox{at, "size smaller than its header"}
	}
	return box{typ: string(buf[i+4 : i+8]), start: at, size: size, hdr: hdr}, nil
}

// children lists the boxes inside parent, which must lie wholly in buf. It
// fails if they do not fill the parent exactly.
func children(buf []byte, base int64, parent box) ([]box, error) {
	var out []box
	for at := parent.payloadStart(); at < parent.end(); {
		b, err := readBox(buf, base, at, parent.end())
		if err != nil {
			return nil, err
		}
		if b.end() > parent.end() {
			return nil, errBox{at, "ends beyond its parent " + parent.typ}
		}
		out = append(out, b)
		at = b.end()
	}
	return out, nil
}

// child returns the only box of the given type among bs.
func child(bs []box, typ string) (box, error) {
	found := -1
	for i, b := range bs {
		if b.typ == typ {
			if found >= 0 {
				return box{}, fmt.Errorf("segment: more than one %s box", typ)
			}
			found = i
		}
	}
	if found < 0 {
		return box{}, fmt.Errorf("segment: no %s box", typ)
	}
	return bs[found], nil
}

// mk builds a box from its type and payload parts.
func mk(typ string, parts ...[]byte) []byte {
	n := 8
	for _, p := range parts {
		n += len(p)
	}
	out := make([]byte, 8, n)
	binary.BigEndian.PutUint32(out, uint32(n))
	copy(out[4:], typ)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// u32 encodes values as big-endian 32-bit words.
func u32(vals ...uint32) []byte {
	out := make([]byte, 4*len(vals))
	for i, v := range vals {
		binary.BigEndian.PutUint32(out[4*i:], v)
	}
	return out
}

// u64 encodes values as big-endian 64-bit words.
func u64(vals ...uint64) []byte {
	out := make([]byte, 8*len(vals))
	for i, v := range vals {
		binary.BigEndian.PutUint64(out[8*i:], v)
	}
	return out
}

// freeHeader is the 8-byte header of a free box of the given whole size.
func freeHeader(size int64) []byte {
	return append(u32(uint32(size)), "free"...)
}

// mdat64Header is the 16-byte header of an mdat box with a 64-bit size.
func mdat64Header(size int64) []byte {
	return append(append(u32(1), "mdat"...), u64(uint64(size))...)
}
