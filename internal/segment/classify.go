package segment

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"math/bits"
	"os"
	"slices"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
)

// Class is what a segment file's contents show it to be (spec section 6.8,
// "Recovery and reindex"). The first rule that fits applies.
type Class int

// The classes, in the order the rules are tried.
const (
	ClassClosed      Class = iota + 1 // rule 1: an ordinary MP4; nothing to do
	ClassStub                         // rule 2: left by a crash during creation; delete
	ClassOpen                         // rule 3: the open layout; cut any fragment cut short, then finalise
	ClassInterrupted                  // rule 4: finalising was interrupted; finalise again
	ClassDamaged                      // rule 5, or contents not as a rule requires; keep, never modify
	ClassEmpty                        // rule 3 with no complete fragment: delete
)

func (c Class) String() string {
	return [...]string{"", "closed", "stub", "open", "interrupted", "damaged", "empty"}[c]
}

// Classification is the result of reading a file.
type Classification struct {
	Class  Class
	Rule   int    // the rule of spec section 6.8 that applied, 1 to 5, for the log
	Reason string // why, for the log; always set for ClassDamaged and for a cut

	// For ClassOpen and ClassInterrupted: the record rebuilt from the file,
	// and for ClassOpen the length to cut the file to first (its last
	// fragment was cut short, or zero bytes follow it), or 0.
	Record *Record
	CutTo  int64

	// Mismatches counts pictures whose keyframe flag in the fragments
	// disagreed with the picture itself. The picture decides.
	Mismatches []int

	// Duration is the media duration from the moov's mvhd box, when known
	// (ClassClosed, ClassOpen, ClassInterrupted).
	Duration      time.Duration
	DurationKnown bool
}

// openFtyp is the ftyp the recorder writes at the start of every file.
var openFtyp = func() []byte {
	var buf seekablebuffer.Buffer
	init := fmp4.Init{} // no tracks: only the ftyp is taken
	_ = init.Marshal(&buf)
	b := buf.Bytes()
	return append([]byte(nil), b[:binary.BigEndian.Uint32(b)]...)
}()

// Classify reads a segment file and says which rule fits it. It changes
// nothing. An error means the file could not be read (a ReadError, at
// whatever point the reading had reached): the file is not yet classified. A
// file that can be read but not understood is ClassDamaged.
func Classify(path string) (Classification, error) {
	f, err := os.Open(path)
	if err != nil {
		return Classification{}, ReadError{err}
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return Classification{}, ReadError{err}
	}
	return classify(reader{r: f, size: st.Size()})
}

func damaged(rule int, format string, args ...any) (Classification, error) {
	return Classification{Class: ClassDamaged, Rule: rule, Reason: fmt.Sprintf(format, args...)}, nil
}

func classify(rd reader) (Classification, error) {
	if c, ok, err := finished(rd); err != nil || ok {
		return c, err
	}
	if ok, err := stub(rd); err != nil {
		return Classification{}, err
	} else if ok {
		return Classification{Class: ClassStub, Rule: 2}, nil
	}
	F := int64(len(openFtyp))
	if rd.size >= F+24 {
		head, err := rd.bytes(0, F+8)
		if err != nil {
			return Classification{}, err
		}
		slot := int64(binary.BigEndian.Uint32(head[F:]))
		if bytes.HasPrefix(head, openFtyp) && string(head[F+4:F+8]) == "free" && slotOK(F, slot) && F+slot+16 <= rd.size {
			sixteen, err := rd.bytes(F+slot, 16)
			if err != nil {
				return Classification{}, err
			}
			if bytes.Equal(sixteen, openSixteen) {
				if c, fits, err := openLayout(rd, F, slot); err != nil || fits {
					return c, err
				}
			}
		}
	}
	return interrupted(rd)
}

// slotOK reports whether s is a slot size the recorder could have written
// after an ftyp of f bytes.
func slotOK(f, s int64) bool {
	return s >= MinSlot && s <= MaxSlot+12 && (f+s)%16 == 0
}

// finished applies rule 1.
func finished(rd reader) (Classification, bool, error) {
	ft, err := rd.boxAt(0)
	if isRead(err) {
		return Classification{}, false, err
	}
	// The finished ftyp holds at most every finished brand once: nothing
	// larger is read.
	if err != nil || ft.typ != "ftyp" || ft.size < 16 || (ft.size-16)%4 != 0 ||
		ft.size > 16+4*int64(len(finishedBrands)) || ft.end() > rd.size {
		return Classification{}, false, nil
	}
	b, err := rd.bytes(0, ft.size)
	if err != nil {
		return Classification{}, false, err
	}
	if string(b[8:12]) != "isom" {
		return Classification{}, false, nil
	}
	for p := 16; p+4 <= len(b); p += 4 {
		if !slices.Contains(finishedBrands[:], string(b[p:p+4])) {
			return Classification{}, false, nil
		}
	}
	mv, err := rd.boxAt(ft.end())
	if isRead(err) {
		return Classification{}, false, err
	}
	if err != nil || mv.typ != "moov" || mv.end() > rd.size || mv.size > maxFinishedMoov {
		return Classification{}, false, nil
	}
	at := mv.end()
	nx, err := rd.boxAt(at)
	if err != nil {
		return Classification{}, false, readOnly(err)
	}
	if nx.typ == "free" {
		at = nx.end()
		if nx, err = rd.boxAt(at); err != nil {
			return Classification{}, false, readOnly(err)
		}
	}
	if nx.typ != "mdat" || nx.end() != rd.size {
		return Classification{}, false, nil
	}
	moov, err := rd.bytes(mv.start, mv.size)
	if err != nil {
		return Classification{}, false, err
	}
	// An index that is not as rule 1 requires means rule 1 does not fit: a
	// file finalised in place whose index area alone was damaged is restored
	// by rule 4, and anything else is damaged by the rules below.
	if why := finishedIndex(moov, mv.start, nx.payloadStart(), nx.end()); why != "" {
		return Classification{}, false, nil
	}
	dur, ok := moovDuration(moov)
	return Classification{Class: ClassClosed, Rule: 1, Duration: dur, DurationKnown: ok}, true, nil
}

// moovDuration reads the movie header (mvhd) inside moov and converts its
// duration to a time.Duration. It supports version 0 and version 1 mvhd boxes.
func moovDuration(moov []byte) (time.Duration, bool) {
	top, err := readBox(moov, 0, 0, int64(len(moov)))
	if err != nil || top.typ != "moov" {
		return 0, false
	}
	kids, err := children(moov, 0, top)
	if err != nil {
		return 0, false
	}
	mv, err := child(kids, "mvhd")
	if err != nil || mv.hdr != 8 || mv.size < 12 {
		return 0, false
	}
	b := moov[mv.start:mv.end()]
	var scale uint32
	var dur uint64
	switch b[8] {
	case 0:
		if len(b) < 28 {
			return 0, false
		}
		scale = binary.BigEndian.Uint32(b[20:24])
		dur = uint64(binary.BigEndian.Uint32(b[24:28]))
	case 1:
		if len(b) < 40 {
			return 0, false
		}
		scale = binary.BigEndian.Uint32(b[28:32])
		dur = binary.BigEndian.Uint64(b[32:40])
	default:
		return 0, false
	}
	if scale == 0 {
		return 0, false
	}
	sec := dur / uint64(scale)
	rem := dur % uint64(scale)
	const maxSec = uint64(math.MaxInt64 / int64(time.Second))
	if sec > maxSec {
		return 0, false
	}
	hi, lo := bits.Mul64(rem, uint64(time.Second))
	frac, _ := bits.Div64(hi, lo, uint64(scale))
	secNs := sec * uint64(time.Second)
	if frac > uint64(math.MaxInt64)-secNs {
		return 0, false
	}
	return time.Duration(secNs + frac), true
}

// readOnly passes on a read error and drops any other.
func readOnly(err error) error {
	if isRead(err) {
		return err
	}
	return nil
}

// maxFinishedMoov bounds the memory rule 1 reads a finished index into. The
// spec sets no limit; a recorded index this large would need several million
// pictures in one segment. A larger one is not rule 1's, and falls to the
// rules below.
const maxFinishedMoov = 64 << 20

// maxFinishedDepth bounds how deep rule 1 walks into a finished moov. The
// recorder's deepest box is a sample table: moov, trak, mdia, minf, stbl,
// then the table, six levels.
const maxFinishedDepth = 6

// finishedIndex checks a finished file's moov: every box in it with an
// 8-byte header, no deeper than the recorder nests them, no mvex and no
// unused box anywhere inside it, at least one video track with a picture, a
// non-empty keyframe table in every video track, and every chunk inside the
// mdat's payload [lo, hi). It returns what is wrong, or "".
func finishedIndex(moov []byte, base, lo, hi int64) string {
	var walk func(b box, depth int) string
	walk = func(b box, depth int) string {
		if depth > maxFinishedDepth {
			return "nests boxes deeper than the recorder writes them"
		}
		if b.hdr != 8 {
			return "holds a " + b.typ + " box with a 64-bit size"
		}
		switch b.typ {
		case "mvex", "free", "skip":
			return "holds a " + b.typ + " box"
		case "moov", "trak", "mdia", "minf", "stbl", "edts", "dinf":
			kids, err := children(moov, 0, b)
			if err != nil {
				return "cannot be read: " + err.Error()
			}
			for _, k := range kids {
				if why := walk(k, depth+1); why != "" {
					return why
				}
			}
		}
		return ""
	}
	top, err := readBox(moov, 0, 0, int64(len(moov)))
	if err != nil {
		return "cannot be read"
	}
	if why := walk(top, 1); why != "" {
		return why
	}
	kids, _ := children(moov, 0, top)
	if mv, err := child(kids, "mvhd"); err != nil || isHeader(moov[mv.start:mv.end()], "mvhd") != nil {
		return "lacks a version 0 mvhd"
	}
	pictures := 0
	for _, trak := range kids {
		if trak.typ != "trak" {
			continue
		}
		n, video, why := checkTrak(moov, trak, lo, hi)
		if why != "" {
			return why
		}
		if video {
			pictures += n
		}
	}
	if pictures == 0 {
		return "describes no picture"
	}
	return ""
}

// checkTrak checks one track of a finished index and returns its sample
// count and whether it is video.
func checkTrak(moov []byte, trak box, lo, hi int64) (int, bool, string) {
	get := func(parent box, path ...string) (box, bool) {
		b := parent
		for _, typ := range path {
			kids, err := children(moov, 0, b)
			if err != nil {
				return box{}, false
			}
			if b, err = child(kids, typ); err != nil {
				return box{}, false
			}
		}
		return b, true
	}
	hdlr, ok := get(trak, "mdia", "hdlr")
	if !ok || hdlrLeaf(moov[hdlr.start+8:hdlr.end()], hdlr.size) != nil {
		return 0, false, "has a track without a handler"
	}
	video := string(moov[hdlr.start+16:hdlr.start+20]) == "vide"
	stbl, ok := get(trak, "mdia", "minf", "stbl")
	if !ok {
		return 0, false, "has a track without sample tables"
	}
	kids, err := children(moov, 0, stbl)
	if err != nil {
		return 0, false, "has unreadable sample tables"
	}
	table := func(typ string) []byte {
		b, err := child(kids, typ)
		if err != nil {
			return nil
		}
		return moov[b.start:b.end()]
	}
	stsz, stsc := table("stsz"), table("stsc")
	if len(stsz) < 20 || len(stsc) < 16 {
		return 0, false, "lacks stsz or stsc"
	}
	count := int(binary.BigEndian.Uint32(stsz[16:]))
	fixed := binary.BigEndian.Uint32(stsz[12:])
	if fixed == 0 && len(stsz) != 20+4*count || fixed != 0 && len(stsz) != 20 {
		return 0, false, "has an stsz of the wrong length"
	}
	size := func(i int) int64 {
		if fixed != 0 {
			return int64(fixed)
		}
		return int64(binary.BigEndian.Uint32(stsz[20+4*i:]))
	}
	var offs []int64
	if b := table("stco"); b != nil {
		if len(b) < 16 {
			return 0, false, "has an stco of the wrong length"
		}
		n := int(binary.BigEndian.Uint32(b[12:]))
		if len(b) != 16+4*n {
			return 0, false, "has an stco of the wrong length"
		}
		for i := 0; i < n; i++ {
			offs = append(offs, int64(binary.BigEndian.Uint32(b[16+4*i:])))
		}
	} else if b := table("co64"); b != nil {
		if len(b) < 16 {
			return 0, false, "has a co64 of the wrong length"
		}
		n := int(binary.BigEndian.Uint32(b[12:]))
		if len(b) != 16+8*n {
			return 0, false, "has a co64 of the wrong length"
		}
		for i := 0; i < n; i++ {
			offs = append(offs, int64(binary.BigEndian.Uint64(b[16+8*i:])))
		}
	} else {
		return 0, false, "has no chunk offsets"
	}
	n := int(binary.BigEndian.Uint32(stsc[12:]))
	if len(stsc) != 16+12*n || n == 0 {
		return 0, false, "has an stsc of the wrong length"
	}
	sample := 0
	for e := 0; e < n; e++ {
		first := int(binary.BigEndian.Uint32(stsc[16+12*e:])) - 1
		per := int(binary.BigEndian.Uint32(stsc[20+12*e:]))
		last := len(offs)
		if e+1 < n {
			last = int(binary.BigEndian.Uint32(stsc[16+12*(e+1):])) - 1
		}
		// The first entry starts at chunk 1: every chunk is described.
		if first < 0 || e == 0 && first != 0 || first >= last || last > len(offs) || per <= 0 {
			return 0, false, "has an stsc that does not fit its chunks"
		}
		for c := first; c < last; c++ {
			at := offs[c]
			if at < lo || at > hi {
				return 0, false, fmt.Sprintf("puts a chunk at %d, outside the mdat (%d to %d)", at, lo, hi)
			}
			if per > count-sample {
				return 0, false, "has more chunk samples than sizes"
			}
			// Each size is held against the room left, so that nothing
			// added can wrap round, and a fixed size takes one step.
			room := hi - at
			if fixed != 0 {
				if int64(per) > room/int64(fixed) {
					return 0, false, fmt.Sprintf("puts a chunk at %d that ends past the mdat (%d to %d)", at, lo, hi)
				}
				sample += per
				continue
			}
			for k := 0; k < per; k++ {
				s := size(sample)
				if s > room {
					return 0, false, fmt.Sprintf("puts a chunk at %d that ends past the mdat (%d to %d)", at, lo, hi)
				}
				room -= s
				sample++
			}
		}
	}
	if sample != count {
		return 0, false, "has fewer chunk samples than sizes"
	}
	if video {
		stss := table("stss")
		if len(stss) < 16 || binary.BigEndian.Uint32(stss[12:]) == 0 {
			return 0, false, "has a video track with no keyframe table, or an empty one"
		}
		if len(stss) != 16+4*int(binary.BigEndian.Uint32(stss[12:])) {
			return 0, false, "has a keyframe table of the wrong length"
		}
	}
	return count, video, ""
}
