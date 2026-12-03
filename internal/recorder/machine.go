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

// ErrFallbackPausedAtFloor is returned by the wrapped Writer.BeforeCreate hook
// when continuous fallback is paused at the storage floor, aborting segment
// creation before invoking the caller's floor check (preventing writeMu<->runMu
// deadlocks).
var ErrFallbackPausedAtFloor = errors.New("recorder: fallback paused at free-space floor")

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
	// Writer is required. Writer.OnClose, Writer.BeforeCreate, and
	// Writer.OnCreateAborted must be configured before calling NewMachine
	// because NewMachine wraps them to track open-segment state and enforce
	// floor-pause guards.
	Writer *segment.Writer
	// OnFloorDiscard is optionally called after CloseDiscard closes an open
	// fallback segment that was opened concurrently with a floor pause, so the
	// caller can delete the file and its DB row without finalising.
	OnFloorDiscard func(path string)
	Now            func() time.Time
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
//
// Lock hierarchy: writeMu serializes all m.writer operations; mu is a strict
// leaf lock protecting state fields and cached open-segment metadata, and is
// never held across any m.writer call (which may invoke BeforeCreate/OnClose
// callbacks that re-enter Machine read/floor-pause methods).
type Machine struct {
	writeMu sync.Mutex
	mu      sync.Mutex

	mode           string
	fallbackMode   string
	preTrigger     time.Duration
	postTrigger    time.Duration
	lagBound       time.Duration
	writer         *segment.Writer
	onFloorDiscard func(path string)
	now            func() time.Time

	motionAvail       bool
	motionReason      string
	fallbackStartedAt time.Time
	floorPaused       bool
	storagePaused     bool
	openPath          string
	openFallback      bool

	activeZones        map[string]bool
	hasPostDeadline    bool
	postDeadline       time.Duration
	hasStaleDeadline   bool
	staleDeadline      time.Duration
	hasLastWritten     bool
	lastWrittenArrival time.Duration
}

// NewMachine constructs and validates a per-camera recording Machine.
// cfg.Writer.OnClose, cfg.Writer.BeforeCreate, and cfg.Writer.OnCreateAborted
// must already be set before calling NewMachine.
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

	m := &Machine{
		mode:           mode,
		fallbackMode:   fallbackMode,
		preTrigger:     preTrigger,
		postTrigger:    postTrigger,
		lagBound:       lagBound,
		writer:         cfg.Writer,
		onFloorDiscard: cfg.OnFloorDiscard,
		now:            now,
		motionAvail:    true,
		activeZones:    make(map[string]bool),
	}

	// Keep cached openPath/openFallback accurate when Writer auto-rotates
	// inside WriteGOPWithAudio (closing the prior segment before BeforeCreate).
	origOnClose := cfg.Writer.OnClose
	cfg.Writer.OnClose = func(info segment.Info) {
		m.mu.Lock()
		m.openPath = ""
		m.openFallback = false
		m.hasStaleDeadline = false
		m.staleDeadline = 0
		m.mu.Unlock()
		if origOnClose != nil {
			origOnClose(info)
		}
	}

	origOnCreateAborted := cfg.Writer.OnCreateAborted
	cfg.Writer.OnCreateAborted = func(path string) {
		m.mu.Lock()
		if m.openPath == filepath.Clean(path) {
			m.openPath = ""
			m.openFallback = false
		}
		m.mu.Unlock()
		if origOnCreateAborted != nil {
			origOnCreateAborted(path)
		}
	}

	// Abort fallback segment creation immediately when already paused at the
	// floor before invoking origBeforeCreate (which may call Runner.CheckFloor).
	// Record openPath/openFallback immediately upon BeforeCreate returning nil
	// so retention.IsOpenSegment protects the newly created file before fragment 0
	// completes.
	origBeforeCreate := cfg.Writer.BeforeCreate
	cfg.Writer.BeforeCreate = func(path string, start time.Time, fallback bool) error {
		if fallback && m.IsFallbackPausedAtFloor() {
			return ErrFallbackPausedAtFloor
		}
		if origBeforeCreate != nil {
			if err := origBeforeCreate(path, start, fallback); err != nil {
				return err
			}
		}
		m.mu.Lock()
		m.openPath = filepath.Clean(path)
		m.openFallback = fallback
		m.mu.Unlock()
		return nil
	}

	return m, nil
}

// OnMotionStart activates zone at eventStart and writes keyframe-aligned
// reach-back GOPs from buf that have not already been written.
func (m *Machine) OnMotionStart(zone string, eventStart time.Duration, buf *ringbuf.Buffer) error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	m.mu.Lock()
	if m.mode != ModeMotion || !m.motionAvail {
		m.mu.Unlock()
		return nil
	}
	var hasCheckDeadline bool
	var checkDeadline time.Duration
	switch {
	case m.hasStaleDeadline && m.hasPostDeadline:
		hasCheckDeadline = true
		checkDeadline = min(m.staleDeadline, m.postDeadline)
	case m.hasStaleDeadline:
		hasCheckDeadline = true
		checkDeadline = m.staleDeadline
	case m.hasPostDeadline:
		hasCheckDeadline = true
		checkDeadline = m.postDeadline
	}
	m.activeZones[zone] = true
	m.hasPostDeadline = false
	m.hasStaleDeadline = false
	m.staleDeadline = 0
	if m.storagePaused || buf == nil {
		if hasCheckDeadline && m.openPath != "" {
			m.hasStaleDeadline = true
			m.staleDeadline = checkDeadline
		}
		m.mu.Unlock()
		return nil
	}
	needCloseFallback := m.openFallback
	target := eventStart - m.preTrigger - m.lagBound
	hasLast := m.hasLastWritten
	lastArrival := m.lastWrittenArrival
	m.mu.Unlock()

	var closeErr error
	if needCloseFallback {
		closeErr = errors.Join(closeErr, m.writer.Close())
		m.syncOpenState(false)
	}

	gops := buf.Since(target)
	m.writer.Fallback = false
	for _, g := range gops {
		if len(g.Units) > 0 && hasLast && g.Start() <= lastArrival {
			continue
		}
		if hasCheckDeadline {
			// If OnMotionStart races ahead of OnGOP after post-trigger expired,
			// close the stale segment before starting the new motion event.
			if len(g.Units) > 0 && g.Start() >= checkDeadline {
				closeErr = errors.Join(closeErr, m.writer.Close())
				m.syncOpenState(false)
			}
			hasCheckDeadline = false
		}
		if err := m.writeGOP(g, false); err != nil {
			return errors.Join(closeErr, err)
		}
		if len(g.Units) > 0 {
			lastArrival = g.Start()
			hasLast = true
		}
	}
	if hasCheckDeadline {
		// No unwritten closed GOP was available yet; preserve the deadline so
		// the next unwritten GOP arriving at OnGOP splits cleanly if expired.
		m.mu.Lock()
		if m.openPath != "" {
			m.hasStaleDeadline = true
			m.staleDeadline = checkDeadline
		}
		m.mu.Unlock()
	}
	return closeErr
}

// OnMotionStop deactivates zone and arms the post-trigger deadline when no
// zones remain active.
func (m *Machine) OnMotionStop(zone string, eventEnd time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, active := m.activeZones[zone]; !active {
		return
	}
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
	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	m.mu.Lock()
	if len(g.Units) > 0 && m.hasLastWritten && g.Start() <= m.lastWrittenArrival {
		m.mu.Unlock()
		return nil
	}
	storagePaused := m.storagePaused
	mode := m.mode
	motionAvail := m.motionAvail
	fallbackMode := m.fallbackMode
	floorPaused := m.floorPaused
	openFallback := m.openFallback
	active := len(m.activeZones) > 0
	hasPost := m.hasPostDeadline
	postDeadline := m.postDeadline
	wasStale := false
	var staleDeadline time.Duration
	if mode == ModeMotion && motionAvail && m.hasStaleDeadline {
		wasStale = true
		staleDeadline = m.staleDeadline
		m.hasStaleDeadline = false
		m.staleDeadline = 0
	}
	m.mu.Unlock()

	if storagePaused {
		err := m.writer.Close()
		m.syncOpenState(false)
		return err
	}
	if mode == ModeContinuous {
		var closeErr error
		if openFallback {
			closeErr = m.writer.Close()
			m.syncOpenState(false)
		}
		m.writer.Fallback = false
		return errors.Join(closeErr, m.writeGOP(g, false))
	}

	// ModeMotion.
	if !motionAvail {
		if fallbackMode == FallbackPause || floorPaused {
			err := m.writer.Close()
			m.syncOpenState(false)
			return err
		}
		// Never mix normal and fallback footage in the same segment file.
		var closeErr error
		if _, open := m.writer.OpenPath(); open && !openFallback {
			closeErr = m.writer.Close()
			m.syncOpenState(false)
		}
		m.writer.Fallback = true
		werr := m.writeGOP(g, true)
		// If PauseFallbackAtFloor() flipped floorPaused while opening, discard
		// the newly opened fallback segment without finalising.
		m.mu.Lock()
		nowFloorPaused := m.floorPaused && m.openPath != ""
		m.mu.Unlock()
		if nowFloorPaused {
			closedPath, derr := m.writer.CloseDiscard()
			m.writer.Fallback = false
			m.syncOpenState(false)
			if closedPath != "" && m.onFloorDiscard != nil {
				m.onFloorDiscard(closedPath)
			}
			closeErr = errors.Join(closeErr, derr)
		}
		return errors.Join(closeErr, werr)
	}

	var closeErr error
	if openFallback {
		// Spec section 6.6: close an open fallback segment at the next
		// keyframe before returning to motion mode.
		closeErr = m.writer.Close()
		m.writer.Fallback = false
		m.syncOpenState(false)
	} else if wasStale && len(g.Units) > 0 && g.Start() >= staleDeadline {
		closeErr = m.writer.Close()
		m.syncOpenState(false)
	}
	shouldRecord := active || (hasPost && len(g.Units) > 0 && g.Start() < postDeadline)
	if shouldRecord {
		m.writer.Fallback = false
		return errors.Join(closeErr, m.writeGOP(g, false))
	}
	if hasPost && len(g.Units) > 0 && g.Start() >= postDeadline {
		m.mu.Lock()
		m.hasPostDeadline = false
		m.mu.Unlock()
	}
	cerr := m.writer.Close()
	m.syncOpenState(false)
	return errors.Join(closeErr, cerr)
}

func (m *Machine) writeGOP(g ringbuf.GOP, fallback bool) error {
	if err := m.writer.WriteGOPWithAudio(g.Params, g.AudioParams, g.Units, g.Audio, g.NextDTS, g.HasNext); err != nil {
		closeErr := m.writer.Close()
		m.syncOpenState(false)
		return errors.Join(err, closeErr)
	}
	openPath, open := m.writer.OpenPath()
	m.mu.Lock()
	if len(g.Units) > 0 {
		m.lastWrittenArrival = g.Start()
		m.hasLastWritten = true
	}
	m.openPath = openPath
	m.openFallback = open && fallback
	m.mu.Unlock()
	return nil
}

func (m *Machine) syncOpenState(fallback bool) {
	openPath, open := m.writer.OpenPath()
	m.mu.Lock()
	m.openPath = openPath
	m.openFallback = open && fallback
	if !open {
		m.hasStaleDeadline = false
		m.staleDeadline = 0
	}
	m.mu.Unlock()
}

// SetMotionAvailable transitions motion detection availability and applies any
// immediate fallback transition rules.
func (m *Machine) SetMotionAvailable(avail bool, reason string) error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	if !avail {
		m.mu.Lock()
		clear(m.activeZones)
		m.hasPostDeadline = false
		if m.motionAvail && m.mode == ModeMotion && m.fallbackMode == FallbackContinuous {
			m.fallbackStartedAt = m.now().UTC()
		}
		m.motionAvail = false
		m.motionReason = reason
		needClose := m.mode == ModeMotion && m.fallbackMode == FallbackPause
		m.mu.Unlock()

		if needClose {
			err := m.writer.Close()
			m.syncOpenState(false)
			return err
		}
		return nil
	}

	m.mu.Lock()
	m.motionAvail = true
	m.motionReason = ""
	m.floorPaused = false
	m.fallbackStartedAt = time.Time{}
	m.mu.Unlock()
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
	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	m.mu.Lock()
	m.storagePaused = paused
	m.mu.Unlock()

	if paused {
		err := m.writer.Close()
		m.syncOpenState(false)
		return err
	}
	return nil
}

// PauseFallbackAtFloor pauses a camera in continuous fallback at the storage
// floor (spec section 6.4 step 5), discarding any open fallback segment without
// finalising and returning its path for deletion.
func (m *Machine) PauseFallbackAtFloor() (closedPath string, paused bool, err error) {
	m.mu.Lock()
	if m.mode != ModeMotion || m.motionAvail || m.fallbackMode != FallbackContinuous {
		m.mu.Unlock()
		return "", false, nil
	}
	m.floorPaused = true
	needDiscard := m.openFallback && m.openPath != ""
	m.mu.Unlock()

	if !needDiscard {
		return "", true, nil
	}

	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	m.mu.Lock()
	stillOpenFallback := m.openFallback && !m.motionAvail && m.floorPaused
	stillPaused := m.floorPaused
	m.mu.Unlock()

	if !stillOpenFallback {
		return "", stillPaused, nil
	}
	if _, open := m.writer.OpenPath(); open {
		closedPath, err = m.writer.CloseDiscard()
	}
	m.writer.Fallback = false
	m.syncOpenState(false)
	return closedPath, stillPaused, err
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
	if path == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.openPath != "" && filepath.Clean(m.openPath) == filepath.Clean(path)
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
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	err := m.writer.Close()
	m.syncOpenState(false)
	return err
}
