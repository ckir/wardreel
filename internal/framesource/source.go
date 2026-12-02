// Package framesource decodes camera video streams into low-rate greyscale frames
// for motion analysis, and probes the system FFmpeg binary at start-up.
package framesource

import "time"

// Frame is a single decoded greyscale (luma-only) frame.
type Frame struct {
	Width   int
	Height  int
	Gray    []byte
	Arrival time.Time
}

// Status reports the health and counters of a frame source.
type Status struct {
	Available      bool
	Reason         string
	Restarts       int64
	FramesFed      uint64
	FramesReturned uint64
	FramesDropped  uint64
}

// Source produces decoded greyscale frames from a camera stream.
type Source interface {
	Frames() <-chan Frame
	Status() Status
	Close() error
}
