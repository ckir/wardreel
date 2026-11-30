// Package segment writes keyframe groups to fragmented MP4 files.
package segment

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"

	"github.com/ckir/wardreel/internal/media"
)

// MaxDrift is how far the camera's clock may wander from the server's within
// one file before a new file is started.
const MaxDrift = time.Second

// Info describes a segment file.
type Info struct {
	Path     string
	Start    time.Time     // wall clock, UTC, when the file's first picture arrived
	Duration time.Duration // media time written
	Bytes    int64
	Fallback bool
	Damaged  bool // a write or close failed; the file may end in a broken fragment
}

// file is what the writer needs of the open segment file. It is an *os.File
// except in tests that make a write fail.
type file interface {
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

	f            file
	info         Info
	params       media.Params
	startArrival time.Duration
	startDTS     int64
	lastDTS      int64 // decode time of the last picture written
	endDTS       int64 // decode time at which the last picture written ends
	seq          uint32
	damaged      bool
}

// WriteGOP appends one keyframe group as one fragment. nextDTS is the decode
// time of the keyframe that follows the group, which fixes how long its last
// picture lasts; pass hasNext false when that is not known.
//
// A new file is started when none is open, when MaxLen is reached, when the
// parameters change, when the camera's clock restarts, or when it has drifted
// more than MaxDrift from the server's.
//
// After an error the open file is intact up to the previous group and stays
// open; the caller decides whether to Close it.
func (w *Writer) WriteGOP(p media.Params, units []media.Unit, nextDTS int64, hasNext bool) error {
	if len(units) == 0 || !units[0].Keyframe {
		return fmt.Errorf("segment: a group must start with a keyframe")
	}
	if !p.Complete() {
		return fmt.Errorf("segment: incomplete parameter sets")
	}
	// No picture lasts as long as a whole file. A longer step between decode
	// times is a jump of the camera's clock, and would also overflow the
	// duration fields.
	maxStep := int64(w.MaxLen) * media.ClockRate / int64(time.Second)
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
		if maxStep > 0 && u.DTS-units[i-1].DTS >= maxStep {
			return fmt.Errorf("segment: decode times jump (%d after %d)", u.DTS, units[i-1].DTS)
		}
	}
	last := len(units) - 1
	if hasNext && nextDTS <= units[last].DTS {
		hasNext = false // a restarted clock: fall back to the estimate
	}
	if hasNext && maxStep > 0 && nextDTS-units[last].DTS >= maxStep {
		hasNext = false // a clock that jumped ahead: likewise
	}

	if w.f != nil {
		// Decode times never go backwards within a session, so a group that
		// does not follow the last picture written is a new camera session.
		restarted := units[0].DTS <= w.lastDTS
		// Media time comes from the camera's clock, the timeline from the
		// server's. When they have drifted apart by more than MaxDrift since
		// the file began, a new file re-anchors them.
		drift := (units[0].Arrival - w.startArrival) - ticks(units[0].DTS-w.startDTS)
		drifted := drift > MaxDrift || drift < -MaxDrift
		if restarted || drifted || !p.Equal(w.params) || ticks(units[0].DTS-w.startDTS) >= w.MaxLen {
			// A failure to close the old file has been reported through
			// OnClose, with the file marked damaged. It must not cost the
			// group in hand, which belongs to the next file.
			_ = w.Close()
		}
	}
	if w.f == nil {
		if err := w.open(p, units[0]); err != nil {
			return err
		}
	}

	samples := make([]*fmp4.Sample, len(units))
	for i, u := range units {
		var s *fmp4.Sample
		var err error
		if p.Codec == media.H265 {
			s, err = fmp4.NewSampleH265(int32(u.PTS-u.DTS), u.NALUs)
		} else {
			s, err = fmp4.NewSampleH264(int32(u.PTS-u.DTS), u.NALUs)
		}
		if err != nil {
			return fmt.Errorf("segment: %w", err)
		}
		samples[i] = s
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
		w.damaged = true
		return fmt.Errorf("segment: %w", err)
	}
	part := fmp4.Part{SequenceNumber: w.seq, Tracks: []*fmp4.PartTrack{{
		ID:       1,
		BaseTime: uint64(units[0].DTS - w.startDTS),
		Samples:  samples,
	}}}
	if err = part.Marshal(w.f); err != nil {
		// Remove the partial fragment so the file still ends on a whole one.
		if terr := w.f.Truncate(offset); terr != nil {
			w.damaged = true
		} else if _, serr := w.f.Seek(offset, io.SeekStart); serr != nil {
			w.damaged = true
		}
		return fmt.Errorf("segment: %w", err)
	}
	w.seq++
	w.lastDTS = units[last].DTS
	w.endDTS = units[last].DTS + int64(samples[last].Duration)
	return nil
}

func (w *Writer) open(p media.Params, first media.Unit) error {
	start := w.Wall(first.Arrival).UTC()
	dir := filepath.Join(w.Dir, w.Camera, start.Format("2006"), start.Format("01"), start.Format("02"), start.Format("15"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("segment: %w", err)
	}
	var suffix [4]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return fmt.Errorf("segment: %w", err)
	}
	name := start.Format("20060102T150405Z") + "-" + hex.EncodeToString(suffix[:])
	if w.Fallback {
		name += "-fb"
	}
	path := filepath.Join(dir, name+".mp4")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("segment: %w", err)
	}

	var codec codecs.Codec
	if p.Codec == media.H265 {
		codec = &codecs.H265{VPS: p.VPS, SPS: p.SPS, PPS: p.PPS}
	} else {
		codec = &codecs.H264{SPS: p.SPS, PPS: p.PPS}
	}
	init := fmp4.Init{Tracks: []*fmp4.InitTrack{{ID: 1, TimeScale: media.ClockRate, Codec: codec}}}
	if err = init.Marshal(f); err != nil {
		f.Close()
		os.Remove(path)
		return fmt.Errorf("segment: %w", err)
	}
	w.f, w.params, w.seq, w.damaged = f, p, 0, false
	w.startArrival = first.Arrival
	w.startDTS, w.endDTS = first.DTS, first.DTS
	w.lastDTS = first.DTS - 1
	w.info = Info{Path: path, Start: start, Fallback: w.Fallback}
	return nil
}

// Close finishes the current file, if any. A file that holds no video is
// deleted and not reported. OnClose is called even when closing fails, with
// Damaged set, so a caller never loses track of a file that exists.
func (w *Writer) Close() error {
	if w.f == nil {
		return nil
	}
	f, empty := w.f, w.seq == 0
	w.f = nil
	size, serr := f.Seek(0, io.SeekEnd)
	cerr := f.Close()
	if empty {
		if rerr := os.Remove(w.info.Path); rerr != nil {
			return fmt.Errorf("segment: %w", rerr)
		}
		return nil
	}
	w.info.Bytes = size
	w.info.Duration = ticks(w.endDTS - w.startDTS)
	w.info.Damaged = w.damaged || serr != nil || cerr != nil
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

func ticks(n int64) time.Duration {
	return time.Duration(n) * time.Second / media.ClockRate
}
