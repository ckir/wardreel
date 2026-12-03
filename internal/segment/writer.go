// Package segment writes keyframe groups to segment files and turns each
// finished segment into an ordinary MP4 (spec section 6.8).
package segment

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"

	"github.com/ckir/wardreel/internal/media"
)

// MaxDrift is how far the camera's clock may wander from the server's within
// one file before a new file is started.
const MaxDrift = time.Second

// MaxStep is the longest time one picture may last. A longer step between
// decode times is a jump of the camera's clock, not a picture. It is far
// above any real frame interval and far below what the duration fields can
// hold. Forward jumps ahead of arrival time beyond MaxStepDrift are also
// caught inside a group, while MaxStep remains the absolute ceiling on any
// single picture duration (and on nextDTS).
const MaxStep = time.Minute

// maxStep is MaxStep in clock ticks.
const maxStep = int64(MaxStep/time.Second) * media.ClockRate

// MaxStepDrift is how much farther a picture's camera decode time may advance
// than its server arrival time within one keyframe group before that step is
// rejected as a clock jump rather than a real frame interval. Measured on a
// real 720p H.264 camera (~3.34 fps, 9 s GOPs), observed per-frame
// (ΔDTS - ΔArrival) spanned [-356.9 ms, +239.0 ms] (p99 |err| = 217.6 ms,
// max intra-GOP cumulative drift 491.3 ms), giving >8× headroom above the
// largest positive spike while catching mid-GOP forward clock jumps far below
// MaxStep (1m).
const MaxStepDrift = 2 * time.Second

// The slot reserved for the final index (spec section 6.8): by default 2 KiB
// for each second of the configured segment length, at least MinSlot,
// rounded up to 4 KiB. A configured size must lie within MinSlot and MaxSlot.
// Confirmed on a real 720p H.264 camera (3,200 B index in a 122,880 B 60 s
// slot, 2.60% used) and on 1080p 10 fps segments (recb1 B-frame 4,429 B /
// 3.60%, recaac1 H.264+AAC 15,708 B / 12.78% in 122,880 B slots); an index
// that does not fit is handled by rewriting the file.
const (
	MinSlot       = 64 << 10
	MaxSlot       = 16 << 20
	slotPerSecond = 2 << 10
)

// DefaultSlot is the slot size for a configured segment length, before the
// padding that aligns the box after it.
func DefaultSlot(segment time.Duration) int64 {
	s := int64(slotPerSecond) * int64((segment+time.Second-1)/time.Second)
	s = (s + 4095) / 4096 * 4096
	return min(max(s, MinSlot), MaxSlot)
}

// slotSize pads a slot so that it ends on a multiple of 16 bytes from the
// start of the file, where the 16-byte box after it begins.
func slotSize(ftyp, base int64) int64 { return base + (16-(ftyp+base)%16)%16 }

// State is where a segment is in its life (spec section 6.3).
type State int

// The states of a segment.
const (
	// Open: being written, or written and waiting to be finalised. The file
	// is in the open layout.
	Open State = iota
	// Closed: finalised; the file is an ordinary MP4.
	Closed
	// Unfinalised: finalising could not complete (no space, an I/O error).
	// The file is intact in the open layout and is tried again later.
	Unfinalised
	// Damaged: a write failed, or the file's contents are not understood.
	Damaged
)

func (s State) String() string {
	switch s {
	case Open:
		return "open"
	case Closed:
		return "closed"
	case Unfinalised:
		return "unfinalised"
	case Damaged:
		return "damaged"
	}
	return "unknown"
}

// Info describes a segment file.
type Info struct {
	Path     string
	Start    time.Time     // wall clock, UTC, when the file's first picture arrived
	Duration time.Duration // media time written
	Bytes    int64
	Fallback bool
	Damaged  bool  // a write or close failed; the file may end in a broken fragment
	Err      error // what failed, when Damaged is set

	// Record describes everything written to the file. It is set for a
	// file that is not damaged and is what finalising works from.
	Record *Record

	// State is Open or Damaged when the writer closes the file; finalising
	// moves it on.
	State State
}

// remove deletes a file. Tests replace it to make a deletion fail.
var remove = os.Remove

// File is what the writer needs of the open segment file. It is an *os.File
// except in tests that make a write or truncate fail.
type File interface {
	io.WriteSeeker
	Truncate(size int64) error
	Close() error
}

// Writer writes one camera's video as a sequence of segment files.
// It is not safe for concurrent use.
type Writer struct {
	Dir    string        // storage folder
	Camera string        // camera identifier, used as a folder name
	MaxLen time.Duration // a new file starts at the first group after this much video

	// Wall converts a unit's arrival time to wall-clock time. A file is named
	// and dated by when its first picture arrived, not by when it was written,
	// so footage written late (from a buffer) lands at the right place on the
	// timeline.
	Wall func(arrival time.Duration) time.Time

	OnClose  func(Info) // called after each file is closed; may be nil
	Fallback bool       // mark files opened from now on as fallback footage

	// Slot is the size reserved for the final index before padding, from
	// MinSlot to MaxSlot. Zero means DefaultSlot(MaxLen).
	Slot int64

	// OpenFile opens a newly created segment file. Nil uses os.OpenFile;
	// tests set it to inject write or truncate failures.
	OpenFile func(path string) (File, error)

	// BeforeCreate, if set, is called after the segment path is chosen and
	// before the file is created on disc. Returning an error prevents the file
	// from being created (e.g. missing storage marker or DB failure).
	BeforeCreate func(path string, start time.Time, fallback bool) error

	// OnCreateAborted, if set, is called when BeforeCreate succeeded but
	// creating or initialising the file failed and no file was left on disc.
	OnCreateAborted func(path string)

	f             File
	info          Info
	params        media.Params
	audioParams   media.AudioParams
	startArrival  time.Duration
	startDTS      int64
	endDTS        int64 // decode time at which the last picture written ends
	hasAudio      bool
	startAudioPTS int64
	endAudioPTS   int64
	audioOffset   int64
	seq           uint32
	damaged       bool
	failure       error // what set damaged
	rec           *Record
}

// WriteGOP appends one keyframe group as one fragment. nextDTS is the decode
// time of the keyframe that follows the group, which fixes how long its last
// picture lasts; pass hasNext false when that is not known.
//
// A new file is started when none is open, when MaxLen is reached, when the
// parameters change, when the camera's clock restarts, or when it has drifted
// more than MaxDrift from the server's.
//
// A group that is refused for its pictures or their decode times leaves the
// writer as it was. Parameter sets that cannot be used are found only when
// the next file is opened, by which time the file before it has been ended.
// After a failed write the file stays open and the caller decides whether to
// Close it: the partly written fragment has been removed, or, where even
// that failed, the file will be reported as damaged when it is closed.
func (w *Writer) WriteGOP(p media.Params, units []media.Unit, nextDTS int64, hasNext bool) error {
	return w.WriteGOPWithAudio(p, media.AudioParams{}, units, nil, nextDTS, hasNext)
}

// WriteGOPWithAudio appends one keyframe group and any audio units that arrived
// during it as one fragment (decision 0002).
func (w *Writer) WriteGOPWithAudio(p media.Params, ap media.AudioParams, units []media.Unit, audio []media.AudioUnit, nextDTS int64, hasNext bool) error {
	if len(units) == 0 || !units[0].Keyframe {
		return fmt.Errorf("segment: a group must start with a keyframe")
	}
	if !p.Complete() {
		return fmt.Errorf("segment: incomplete parameter sets")
	}
	for i, u := range units {
		if len(u.NALUs) == 0 {
			return fmt.Errorf("segment: picture %d of the group has no data", i)
		}
		if i == 0 {
			continue
		}
		if u.DTS <= units[i-1].DTS {
			return fmt.Errorf("segment: decode times do not increase (%d after %d)", u.DTS, units[i-1].DTS)
		}
		if u.DTS-units[i-1].DTS >= maxStep {
			return fmt.Errorf("segment: decode times jump (%d after %d)", u.DTS, units[i-1].DTS)
		}
		// One-sided check: legitimate network stalls (dtArr > dtCam) are kept,
		// while mid-GOP forward clock jumps ahead of arrival are rejected.
		dtCam := ticks(u.DTS - units[i-1].DTS)
		dtArr := u.Arrival - units[i-1].Arrival
		if dtCam-dtArr > MaxStepDrift {
			return fmt.Errorf("segment: decode times jump ahead of arrival (%s camera vs %s arrival)", dtCam, dtArr)
		}
	}
	last := len(units) - 1
	if hasNext && nextDTS <= units[last].DTS {
		hasNext = false // a restarted clock: fall back to the estimate
	}
	if hasNext && nextDTS-units[last].DTS >= maxStep {
		hasNext = false // a clock that jumped ahead: likewise
	}

	if w.f != nil {
		// Decode times never go backwards within a session, so a group that
		// starts before the last picture written has ended is a new camera
		// session.
		restarted := units[0].DTS < w.endDTS
		// Media time comes from the camera's clock, the timeline from the
		// server's. When they have drifted apart by more than MaxDrift since
		// the file began, a new file re-anchors them.
		drift := (units[0].Arrival - w.startArrival) - ticks(units[0].DTS-w.startDTS)
		drifted := drift > MaxDrift || drift < -MaxDrift
		if restarted || drifted || !p.Equal(w.params) || !ap.Equal(w.audioParams) || ticks(units[0].DTS-w.startDTS) >= w.MaxLen {
			// A failure to close the old file has been reported through
			// OnClose, with the file marked damaged. It must not cost the
			// group in hand, which belongs to the next file.
			_ = w.Close()
		}
	}
	if w.f == nil {
		// At the start of a B-frame session, mediacommon's DTSExtractor inserts
		// 90-tick decode-time pauses while it learns the reorder depth. Drop
		// that warm-up group before opening the first file so every segment
		// begins with a steady decode-time lead.
		if hasSqueezedLead(units, nextDTS, hasNext) {
			return nil
		}
		if err := w.open(p, ap, units[0]); err != nil {
			return err
		}
	}

	samples := make([]*fmp4.Sample, len(units))
	for i, u := range units {
		payload, err := h264.AVCC(u.NALUs).Marshal() // length-prefixed NAL units, for both codecs
		if err != nil {
			return fmt.Errorf("segment: %w", err)
		}
		// Whether a picture is a keyframe is decided from the picture, by the
		// rule recovery applies when it rebuilds the index.
		samples[i] = &fmp4.Sample{
			PTSOffset:       int32(u.PTS - u.DTS),
			IsNonSyncSample: !media.IsKeyframe(p.Codec, u.NALUs),
			Payload:         payload,
		}
	}
	// A picture lasts until the next one decodes.
	for i := range samples {
		switch {
		case i < last:
			samples[i].Duration = uint32(units[i+1].DTS - units[i].DTS)
		case hasNext:
			samples[i].Duration = uint32(nextDTS - units[i].DTS)
		case i > 0:
			samples[i].Duration = samples[i-1].Duration // unknown: assume a steady rate
		default:
			samples[i].Duration = media.ClockRate / 25 // a lone picture: assume 25 per second
		}
	}

	offset, err := w.f.Seek(0, io.SeekCurrent)
	if err != nil {
		w.damaged, w.failure = true, err
		return fmt.Errorf("segment: %w", err)
	}
	partTracks := []*fmp4.PartTrack{{
		ID:       1,
		BaseTime: uint64(units[0].DTS - w.startDTS),
		Samples:  samples,
	}}

	var (
		audioSamples    []*fmp4.Sample
		audioBase       uint64
		nextHasAudio    = w.hasAudio
		nextStartAudio  = w.startAudioPTS
		nextAudioOffset = w.audioOffset
		nextEndAudioPTS = w.endAudioPTS
	)
	if w.audioParams.Complete() && len(audio) > 0 {
		var kept []media.AudioUnit
		for _, a := range audio {
			if len(a.Payload) == 0 {
				continue
			}
			if len(kept) > 0 && a.PTS <= kept[len(kept)-1].PTS {
				continue
			}
			if w.hasAudio && a.PTS < w.endAudioPTS {
				continue
			}
			kept = append(kept, a)
		}
		if len(kept) > 0 {
			if !nextHasAudio {
				nextHasAudio = true
				nextStartAudio = kept[0].PTS
				if diff := kept[0].Arrival - w.startArrival; diff > 0 {
					sr := int64(w.audioParams.SampleRate)
					nextAudioOffset = int64(diff/time.Second)*sr + int64(diff%time.Second)*sr/int64(time.Second)
				}
			}
			audioBase = uint64(kept[0].PTS - nextStartAudio + nextAudioOffset)
			audioSamples = make([]*fmp4.Sample, len(kept))
			defDur := uint32(1024)
			if w.audioParams.Codec == media.Opus {
				defDur = 960
			}
			for i, a := range kept {
				var dur uint32
				switch {
				case i+1 < len(kept):
					dur = uint32(kept[i+1].PTS - a.PTS)
				case i > 0:
					dur = audioSamples[i-1].Duration
				default:
					dur = defDur
				}
				audioSamples[i] = &fmp4.Sample{
					Duration: dur,
					Payload:  a.Payload,
				}
			}
			nextEndAudioPTS = kept[len(kept)-1].PTS + int64(audioSamples[len(audioSamples)-1].Duration)
			partTracks = append(partTracks, &fmp4.PartTrack{
				ID:       2,
				BaseTime: audioBase,
				Samples:  audioSamples,
			})
		}
	}

	part := fmp4.Part{SequenceNumber: w.seq, Tracks: partTracks}
	// The fragment is built in memory and written in one call, so that the
	// recorder knows where its samples lie without reading the file back.
	var buf seekablebuffer.Buffer
	if err = part.Marshal(&buf); err != nil {
		return fmt.Errorf("segment: %w", err)
	}
	frag := buf.Bytes()
	moof, err := readBox(frag, 0, 0, int64(len(frag)))
	if err != nil || moof.typ != "moof" {
		return fmt.Errorf("segment: the fragment does not start with a moof")
	}
	if _, err = w.f.Write(frag); err != nil {
		// Remove the partial fragment so the file still ends on a whole one.
		if terr := w.f.Truncate(offset); terr != nil {
			w.damaged, w.failure = true, errors.Join(err, terr)
		} else if _, serr := w.f.Seek(offset, io.SeekStart); serr != nil {
			w.damaged, w.failure = true, errors.Join(err, serr)
		}
		return fmt.Errorf("segment: %w", err)
	}
	w.seq++
	w.endDTS = units[last].DTS + int64(samples[last].Duration)
	run := Run{BaseTime: part.Tracks[0].BaseTime, Offset: offset + moof.size + 8}
	var videoBytes int64
	for _, s := range samples {
		videoBytes += int64(len(s.Payload))
		run.Samples = append(run.Samples, Sample{
			Size: uint32(len(s.Payload)), Duration: s.Duration, PTSOffset: s.PTSOffset, Sync: !s.IsNonSyncSample,
		})
	}
	w.rec.Tracks[0].Runs = append(w.rec.Tracks[0].Runs, run)
	if len(audioSamples) > 0 && len(w.rec.Tracks) > 1 {
		w.hasAudio = nextHasAudio
		w.startAudioPTS = nextStartAudio
		w.audioOffset = nextAudioOffset
		w.endAudioPTS = nextEndAudioPTS
		arun := Run{BaseTime: audioBase, Offset: offset + moof.size + 8 + videoBytes}
		for _, s := range audioSamples {
			arun.Samples = append(arun.Samples, Sample{
				Size: uint32(len(s.Payload)), Duration: s.Duration, Sync: true,
			})
		}
		w.rec.Tracks[1].Runs = append(w.rec.Tracks[1].Runs, arun)
	}
	w.rec.End = offset + int64(len(frag))
	return nil
}

func (w *Writer) open(p media.Params, ap media.AudioParams, first media.Unit) error {
	start := w.Wall(first.Arrival).UTC()
	dir := filepath.Join(w.Dir, w.Camera, start.Format("2006"), start.Format("01"), start.Format("02"), start.Format("15"))
	var suffix [4]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return fmt.Errorf("segment: %w", err)
	}
	name := start.Format("20060102T150405Z") + "-" + hex.EncodeToString(suffix[:])
	if w.Fallback {
		name += "-fb"
	}
	path := filepath.Join(dir, name+".mp4")
	if w.BeforeCreate != nil {
		if err := w.BeforeCreate(path, start, w.Fallback); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		if w.OnCreateAborted != nil {
			w.OnCreateAborted(path)
		}
		return fmt.Errorf("segment: %w", err)
	}
	var f File
	var err error
	if w.OpenFile != nil {
		f, err = w.OpenFile(path)
	} else {
		f, err = os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	}
	if err != nil {
		if w.OnCreateAborted != nil {
			w.OnCreateAborted(path)
		}
		return fmt.Errorf("segment: %w", err)
	}

	var codec codecs.Codec
	if p.Codec == media.H265 {
		codec = &codecs.H265{VPS: p.VPS, SPS: p.SPS, PPS: p.PPS}
	} else {
		codec = &codecs.H264{SPS: p.SPS, PPS: p.PPS}
	}
	initTracks := []*fmp4.InitTrack{{ID: 1, TimeScale: media.ClockRate, Codec: codec}}
	if ap.Complete() {
		var ac codecs.Codec
		switch ap.Codec {
		case media.AAC:
			var asc mpeg4audio.AudioSpecificConfig
			if aerr := asc.Unmarshal(ap.Config); aerr != nil {
				f.Close()
				if rerr := remove(path); rerr != nil {
					if w.OnClose != nil {
						w.OnClose(Info{Path: path, Start: start, Fallback: w.Fallback, Damaged: true, Err: errors.Join(aerr, rerr), State: Damaged})
					}
				} else if w.OnCreateAborted != nil {
					w.OnCreateAborted(path)
				}
				return fmt.Errorf("segment: %w", aerr)
			}
			ac = &codecs.MPEG4Audio{Config: asc}
		case media.Opus:
			ac = &codecs.Opus{ChannelCount: ap.Channels}
		}
		if ac != nil {
			initTracks = append(initTracks, &fmp4.InitTrack{ID: 2, TimeScale: uint32(ap.SampleRate), Codec: ac})
		}
	}
	init := fmp4.Init{Tracks: initTracks}
	rec, head, err := w.head(&init)
	if err == nil {
		_, err = f.Write(head)
	}
	if err != nil {
		f.Close()
		if rerr := remove(path); rerr != nil {
			if w.OnClose != nil {
				// The file could not be taken away again: it exists, so it is reported.
				w.OnClose(Info{Path: path, Start: start, Fallback: w.Fallback, Damaged: true, Err: errors.Join(err, rerr), State: Damaged})
			}
		} else if w.OnCreateAborted != nil {
			w.OnCreateAborted(path)
		}
		return fmt.Errorf("segment: %w", err)
	}
	w.f, w.params, w.audioParams, w.seq, w.damaged, w.failure = f, p, ap, 0, false, nil
	w.hasAudio, w.startAudioPTS, w.endAudioPTS, w.audioOffset = false, 0, 0, 0
	w.startArrival = first.Arrival
	w.startDTS, w.endDTS = first.DTS, first.DTS
	w.info = Info{Path: path, Start: start, Fallback: w.Fallback}
	w.rec = rec
	return nil
}

// head lays out the start of a new file (spec section 6.8, "While open"):
// ftyp, the slot (a free box of zero bytes), a free box of 16 bytes, and the
// first moov. It returns the bytes and the record they begin.
func (w *Writer) head(init *fmp4.Init) (*Record, []byte, error) {
	var buf seekablebuffer.Buffer
	if err := init.Marshal(&buf); err != nil {
		return nil, nil, err
	}
	b := buf.Bytes()
	ftyp, err := readBox(b, 0, 0, int64(len(b)))
	if err != nil || ftyp.typ != "ftyp" {
		return nil, nil, fmt.Errorf("segment: the header does not start with ftyp")
	}
	moov := b[ftyp.size:]
	if mb, err := readBox(moov, 0, 0, int64(len(moov))); err != nil || mb.typ != "moov" || mb.size != int64(len(moov)) {
		return nil, nil, fmt.Errorf("segment: the header is not ftyp followed by moov")
	}
	base := w.Slot
	if base == 0 {
		base = DefaultSlot(w.MaxLen)
	}
	if base < MinSlot || base > MaxSlot {
		return nil, nil, fmt.Errorf("segment: slot of %d bytes is outside %d to %d", base, MinSlot, MaxSlot)
	}
	slot := slotSize(ftyp.size, base)
	out := make([]byte, 0, ftyp.size+slot+16+int64(len(moov)))
	out = append(out, b[:ftyp.size]...)
	out = append(out, freeHeader(slot)...)
	out = append(out, make([]byte, slot-8)...)
	out = append(out, freeHeader(16)...)
	out = append(out, make([]byte, 8)...)
	out = append(out, moov...)
	tracks := make([]Track, len(init.Tracks))
	for i, tr := range init.Tracks {
		tracks[i] = Track{ID: uint32(tr.ID)}
	}
	rec := &Record{
		FtypSize: ftyp.size,
		SlotSize: slot,
		Moov:     append([]byte(nil), moov...),
		Tracks:   tracks,
		End:      int64(len(out)),
	}
	return rec, out, nil
}

// Close finishes the current file, if any. A file that holds no video is
// deleted and not reported. OnClose is called even when closing fails, or
// when an empty file could not be deleted, with Damaged and Err set, so a
// caller never loses track of a file that exists.
func (w *Writer) Close() error {
	if w.f == nil {
		return nil
	}
	f, empty := w.f, w.seq == 0
	w.f = nil
	size, serr := f.Seek(0, io.SeekEnd)
	cerr := f.Close()
	if empty {
		if rerr := remove(w.info.Path); rerr != nil {
			w.info.Bytes, w.info.Damaged, w.info.Err, w.info.State = size, true, rerr, Damaged
			if w.OnClose != nil {
				w.OnClose(w.info)
			}
			return fmt.Errorf("segment: %w", rerr)
		}
		if w.OnCreateAborted != nil {
			w.OnCreateAborted(w.info.Path)
		}
		return nil
	}
	w.info.Bytes = size
	w.info.Duration = ticks(w.endDTS - w.startDTS)
	w.info.Damaged = w.damaged || serr != nil || cerr != nil
	w.info.Err = errors.Join(w.failure, serr, cerr)
	if w.info.Damaged {
		w.info.State = Damaged
	} else {
		w.info.Record, w.info.State = w.rec, Open
	}
	w.rec = nil
	if w.OnClose != nil {
		w.OnClose(w.info)
	}
	if serr != nil {
		return fmt.Errorf("segment: %w", serr)
	}
	if cerr != nil {
		return fmt.Errorf("segment: %w", cerr)
	}
	return nil
}

// OpenPath returns the path of the currently open segment file, if any.
func (w *Writer) OpenPath() (string, bool) {
	if w.f == nil {
		return "", false
	}
	return w.info.Path, true
}

// CloseDiscard closes the currently open segment file without finalising or
// invoking OnClose, returning its path so the caller can delete it.
func (w *Writer) CloseDiscard() (string, error) {
	if w.f == nil {
		return "", nil
	}
	f := w.f
	path := w.info.Path
	w.f = nil
	w.rec = nil
	w.info = Info{}
	w.seq = 0
	w.damaged = false
	w.failure = nil
	if err := f.Close(); err != nil {
		return path, fmt.Errorf("segment: %w", err)
	}
	return path, nil
}

// ticks converts clock ticks to a duration. Whole seconds are converted
// apart from the rest so that long spans do not overflow.
func ticks(n int64) time.Duration {
	return time.Duration(n/media.ClockRate)*time.Second + time.Duration(n%media.ClockRate)*time.Second/media.ClockRate
}

// hasSqueezedLead reports whether a keyframe group carries the 90-tick
// decode-time pause that mediacommon's DTSExtractor emits while learning a
// B-frame stream's reorder depth at the start of a session.
func hasSqueezedLead(units []media.Unit, nextDTS int64, hasNext bool) bool {
	reordered := false
	minStep, maxStepSeen := int64(math.MaxInt64), int64(0)
	for i, u := range units {
		if u.PTS != u.DTS {
			reordered = true
		}
		var step int64
		switch {
		case i+1 < len(units):
			step = units[i+1].DTS - u.DTS
		case hasNext:
			step = nextDTS - u.DTS
		default:
			continue
		}
		minStep = min(minStep, step)
		maxStepSeen = max(maxStepSeen, step)
	}
	return reordered && minStep <= 90 && maxStepSeen >= minStep*10
}
