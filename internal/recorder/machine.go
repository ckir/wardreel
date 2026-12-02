// Package recorder implements the per-camera recording state machine for
// continuous mode, motion-triggered reach-back and post-trigger recording, and
// bounded fallback recording (spec sections 6.2, 6.4 step 5, and 6.6).
package recorder

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/ckir/wardreel/internal/ringbuf"
	"github.com/ckir/wardreel/internal/segment"
)

// Recording and fallback modes.
const (
	ModeContinuous     = "continuous"
	ModeMotion         = "motion"
	FallbackContinuous = "continuous"
	FallbackPause      = "pause"
)

// State describes a camera's current recording state.
type State string

// Camera recording states.
const (
	StateIdle                  State = "idle"
	StateRecording             State = "recording"
	StatePausedStorage         State = "paused for storage"
	StateFallbackContinuous    State = "continuous fallback"
	StateFallbackPausedSetting State = "fallback paused by setting"
	StateFallbackPausedFloor   State = "fallback paused at the floor"
)

// Config configures a per-camera recording Machine.
type Config struct {
	Mode         string
	FallbackMode string
	PreTrigger   time.Duration
	PostTrigger  time.Duration
	LagBound     time.Duration
	Writer       *segment.Writer
	Now          func() time.Time
}

// Status is a snapshot of a Machine's current recording state and metadata.
type Status struct {
	RecordingState    State
	Mode              string
	FallbackMode      string
	FallbackStartedAt time.Time
	MotionAvailable   bool
	MotionReason      string
	FloorPaused       bool
	StoragePaused     bool
	ActiveZones       []string
}

// Machine is the per-camera recording state machine. It is safe for concurrent
// use from the writer loop, motion loop, retention loop, and status reads.
type Machine struct {
	mu sync.Mutex

	mode         string
	fallbackMode string
	preTrigger   time.Duration
	postTrigger  time.Duration
	lagBound     time.Duration
	writer       *segment.Writer
	now          func() time.Time

	motionAvail       bool
	motionReason      string
	fallbackStartedAt time.Time
	floorPaused       bool
	storagePaused     bool
	openFallback      bool

	activeZones        map[string]bool
	hasPostDeadline    bool
	postDeadline       time.Duration
	hasLastWritten     bool
	lastWrittenArrival time.Duration
}

// NewMachine constructs and validates a per-camera recording Machine.
func NewMachine(cfg Config) (*Machine, error) {
	if cfg.Writer == nil {
		return nil, fmt.Errorf("recorder: Writer is required")
	}
	mode := cfg.Mode
	if mode == "" {
		mode = ModeContinuous
	}
	if mode != ModeContinuous && mode != ModeMotion {
		return nil, fmt.Errorf("recorder: unrecognized mode %q", mode)
	}
	fallbackMode := cfg.FallbackMode
	if fallbackMode == "" {
		fallbackMode = FallbackContinuous
	}
	if fallbackMode != FallbackContinuous && fallbackMode != FallbackPause {
		return nil, fmt.Errorf("recorder: unrecognized fallback mode %q", fallbackMode)
	}
	preTrigger := cfg.PreTrigger
	if preTrigger <= 0 {
		preTrigger = 5 * time.Second
	}
	postTrigger := cfg.PostTrigger
	if postTrigger <= 0 {
		postTrigger = 10 * time.Second
	}
	lagBound := cfg.LagBound
	if lagBound <= 0 {
		lagBound = 2 * time.Second
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}

	return &Machine{
		mode:         mode,
		fallbackMode: fallbackMode,
		preTrigger:   preTrigger,
		postTrigger:  postTrigger,
		lagBound:     lagBound,
		writer:       cfg.Writer,
		now:          now,
		motionAvail:  true,
		activeZones:  make(map[string]bool),
	}, nil
}

// OnMotionStart activates zone at eventStart and writes keyframe-aligned
// reach-back GOPs from buf that have not already been written.
func (m *Machine) OnMotionStart(zone string, eventStart time.Duration, buf *ringbuf.Buffer) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.mode != ModeMotion || !m.motionAvail {
		return nil
	}
	m.activeZones[zone] = true
	m.hasPostDeadline = false
	if m.storagePaused || buf == nil {
		return nil
	}
	if m.openFallback {
		_ = m.writer.Close()
		m.openFallback = false
	}
	target := eventStart - m.preTrigger - m.lagBound
	gops := buf.Since(target)
	m.writer.Fallback = false
	for _, g := range gops {
		if err := m.writeGOPLocked(g); err != nil {
			return err
		}
	}
	return nil
}

// OnMotionStop deactivates zone and arms the post-trigger deadline when no
// zones remain active.
func (m *Machine) OnMotionStop(zone string, eventEnd time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.activeZones, zone)
	if len(m.activeZones) == 0 && m.mode == ModeMotion && m.motionAvail {
		deadline := eventEnd + m.postTrigger
		if !m.hasPostDeadline || deadline > m.postDeadline {
			m.postDeadline = deadline
			m.hasPostDeadline = true
		}
	}
}

// OnGOP processes the next closed keyframe group according to the current mode,
// motion state, fallback setting, and storage pause state.
func (m *Machine) OnGOP(g ringbuf.GOP) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if len(g.Units) > 0 && m.hasLastWritten && g.Start() <= m.lastWrittenArrival {
		return nil
	}
	if m.storagePaused {
		m.openFallback = false
		return m.writer.Close()
	}
	if m.mode == ModeContinuous {
		if m.openFallback {
			_ = m.writer.Close()
			m.openFallback = false
		}
		m.writer.Fallback = false
		return m.writeGOPLocked(g)
	}

	// ModeMotion.
	if !m.motionAvail {
		if m.fallbackMode == FallbackPause || m.floorPaused {
			m.openFallback = false
			return m.writer.Close()
		}
		// Never mix normal and fallback footage in the same segment file.
		if _, open := m.writer.OpenPath(); open && !m.openFallback {
			_ = m.writer.Close()
		}
		m.writer.Fallback = true
		m.openFallback = true
		if err := m.writeGOPLocked(g); err != nil {
			return err
		}
		_, m.openFallback = m.writer.OpenPath()
		return nil
	}

	var closeErr error
	if m.openFallback {
		// Spec section 6.6: close an open fallback segment at the next
		// keyframe before returning to motion mode.
		closeErr = m.writer.Close()
		m.openFallback = false
		m.writer.Fallback = false
	}
	shouldRecord := len(m.activeZones) > 0 || (m.hasPostDeadline && len(g.Units) > 0 && g.Start() < m.postDeadline)
	if shouldRecord {
		m.writer.Fallback = false
		return errors.Join(closeErr, m.writeGOPLocked(g))
	}
	if m.hasPostDeadline && len(g.Units) > 0 && g.Start() >= m.postDeadline {
		m.hasPostDeadline = false
	}
	return errors.Join(closeErr, m.writer.Close())
}

func (m *Machine) writeGOPLocked(g ringbuf.GOP) error {
	if len(g.Units) > 0 && m.hasLastWritten && g.Start() <= m.lastWrittenArrival {
		return nil
	}
	if err := m.writer.WriteGOPWithAudio(g.Params, g.AudioParams, g.Units, g.Audio, g.NextDTS, g.HasNext); err != nil {
		_ = m.writer.Close()
		m.openFallback = false
		return err
	}
	if len(g.Units) > 0 {
		m.lastWrittenArrival = g.Start()
		m.hasLastWritten = true
	}
	return nil
}

// SetMotionAvailable transitions motion detection availability and applies any
// immediate fallback transition rules.
func (m *Machine) SetMotionAvailable(avail bool, reason string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if !avail {
		clear(m.activeZones)
		m.hasPostDeadline = false
		if m.motionAvail {
			m.fallbackStartedAt = m.now().UTC()
		}
		m.motionAvail = false
		m.motionReason = reason
		if m.mode == ModeMotion && m.fallbackMode == FallbackPause {
			m.openFallback = false
			return m.writer.Close()
		}
		return nil
	}

	m.motionAvail = true
	m.motionReason = ""
	m.floorPaused = false
	m.fallbackStartedAt = time.Time{}
	return nil
}

// SetLagBound updates the lag bound used for reach-back calculations when d > 0.
func (m *Machine) SetLagBound(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d > 0 {
		m.lagBound = d
	}
}

// SetStoragePaused pauses or resumes recording for storage unavailability.
func (m *Machine) SetStoragePaused(paused bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.storagePaused = paused
	if paused {
		m.openFallback = false
		return m.writer.Close()
	}
	return nil
}

// PauseFallbackAtFloor pauses a camera in continuous fallback at the storage
// floor (spec section 6.4 step 5), discarding any open fallback segment without
// finalising and returning its path for deletion.
func (m *Machine) PauseFallbackAtFloor() (closedPath string, paused bool, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.mode != ModeMotion || m.motionAvail || m.fallbackMode != FallbackContinuous {
		return "", false, nil
	}
	m.floorPaused = true
	paused = true
	if m.openFallback {
		if _, open := m.writer.OpenPath(); open {
			closedPath, err = m.writer.CloseDiscard()
		}
		m.openFallback = false
		m.writer.Fallback = false
	}
	return closedPath, paused, err
}

// ResumeFallbackFromFloor clears the floor-paused flag if set.
func (m *Machine) ResumeFallbackFromFloor() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.floorPaused {
		m.floorPaused = false
	}
}

// IsInContinuousFallback reports whether the camera is actively in unpaused
// continuous fallback mode.
func (m *Machine) IsInContinuousFallback() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mode == ModeMotion && !m.motionAvail && m.fallbackMode == FallbackContinuous && !m.floorPaused
}

// IsFallbackPausedAtFloor reports whether continuous fallback is paused at the
// storage floor.
func (m *Machine) IsFallbackPausedAtFloor() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mode == ModeMotion && !m.motionAvail && m.fallbackMode == FallbackContinuous && m.floorPaused
}

// IsRecordingNormally reports whether the camera is recording normally (either
// continuous mode or motion mode with motion detection available).
func (m *Machine) IsRecordingNormally() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mode == ModeContinuous || (m.mode == ModeMotion && m.motionAvail)
}

// IsOpenSegment reports whether path matches the currently open segment file.
func (m *Machine) IsOpenSegment(path string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	openPath, open := m.writer.OpenPath()
	return open && filepath.Clean(openPath) == filepath.Clean(path)
}

// Status returns a snapshot of the camera's recording state and metadata.
func (m *Machine) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()

	var zones []string
	if len(m.activeZones) > 0 {
		zones = make([]string, 0, len(m.activeZones))
		for z := range m.activeZones {
			zones = append(zones, z)
		}
		slices.Sort(zones)
	}

	return Status{
		RecordingState:    m.recordingStateLocked(),
		Mode:              m.mode,
		FallbackMode:      m.fallbackMode,
		FallbackStartedAt: m.fallbackStartedAt,
		MotionAvailable:   m.motionAvail,
		MotionReason:      m.motionReason,
		FloorPaused:       m.floorPaused,
		StoragePaused:     m.storagePaused,
		ActiveZones:       zones,
	}
}

func (m *Machine) recordingStateLocked() State {
	if m.storagePaused {
		return StatePausedStorage
	}
	if m.mode == ModeContinuous {
		return StateRecording
	}
	if !m.motionAvail {
		if m.fallbackMode == FallbackPause {
			return StateFallbackPausedSetting
		}
		if m.floorPaused {
			return StateFallbackPausedFloor
		}
		return StateFallbackContinuous
	}
	if len(m.activeZones) > 0 || m.hasPostDeadline {
		return StateRecording
	}
	return StateIdle
}

// Close closes any currently open segment file.
func (m *Machine) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.openFallback = false
	return m.writer.Close()
}
