package motion

import (
	"math"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/ckir/wardreel/internal/framesource"
	"github.com/ckir/wardreel/internal/store"
)

// EventKind identifies whether a motion event marks the start or stop of motion.
type EventKind int

const (
	// EventStart indicates motion exceeded threshold and passed start debounce.
	EventStart EventKind = iota
	// EventStop indicates an active motion event ended after stop quiet elapsed.
	EventStop
)

// String returns "start", "stop", or "unknown".
func (k EventKind) String() string {
	switch k {
	case EventStart:
		return "start"
	case EventStop:
		return "stop"
	default:
		return "unknown"
	}
}

// Event represents a per-zone motion transition emitted by Detector.
type Event struct {
	Kind      EventKind
	CameraID  string
	ZoneName  string
	Time      time.Time
	PeakScore float64
}

// Config configures a Detector for one camera.
type Config struct {
	CameraID           string
	Zones              []store.Zone
	PixelThreshold     int
	ZonePercent        float64
	BGWeight           float64
	GlobalResetPercent float64
	StartDelay         time.Duration
	StopQuiet          time.Duration
	KeyframeOnly       bool
}

type zoneState struct {
	pending      bool
	pendingSince time.Time
	pendingPeak  float64
	active       bool
	activePeak   float64
	inQuiet      bool
	quietSince   time.Time
}

// Detector tracks a running-average greyscale background and evaluates per-zone
// motion transitions with start debounce, stop quiet period, and global-change reset.
type Detector struct {
	mu         sync.Mutex
	cfg        Config
	width      int
	height     int
	bg         []float32
	changedBuf []bool
	zones      []CompiledZone
	states     []zoneState
	lastLevels map[string]float64
}

const (
	defaultPixelThreshold     = 25
	defaultZonePercent        = 1.0
	defaultBGWeight           = 0.05
	defaultGlobalResetPercent = 80.0
	defaultStartDelay         = 500 * time.Millisecond
	defaultStopQuiet          = 5 * time.Second
)

// NewDetector validates zone configuration, applies defaults to zero-valued
// fields, and returns an initialized Detector.
func NewDetector(cfg Config) (*Detector, error) {
	if _, _, err := validateAndParseZones(cfg.Zones); err != nil {
		return nil, err
	}
	cfg.Zones = slices.Clone(cfg.Zones)
	if cfg.PixelThreshold <= 0 {
		cfg.PixelThreshold = defaultPixelThreshold
	} else if cfg.PixelThreshold > 255 {
		cfg.PixelThreshold = 255
	}
	if !(cfg.ZonePercent > 0) || math.IsInf(cfg.ZonePercent, 0) {
		cfg.ZonePercent = defaultZonePercent
	}
	if !(cfg.BGWeight > 0 && cfg.BGWeight <= 1) {
		cfg.BGWeight = defaultBGWeight
	}
	if !(cfg.GlobalResetPercent > 0) || math.IsInf(cfg.GlobalResetPercent, 0) {
		cfg.GlobalResetPercent = defaultGlobalResetPercent
	}
	if cfg.StartDelay <= 0 {
		cfg.StartDelay = defaultStartDelay
	}
	if cfg.StopQuiet <= 0 {
		cfg.StopQuiet = defaultStopQuiet
	}

	return &Detector{
		cfg:        cfg,
		lastLevels: make(map[string]float64),
	}, nil
}

// Process analyzes one decoded greyscale frame and returns any motion start/stop
// events triggered by it.
func (d *Detector) Process(frame framesource.Frame) []Event {
	if frame.Width <= 0 || frame.Height <= 0 || frame.Width > math.MaxInt/frame.Height {
		return nil
	}
	totalPixels := frame.Width * frame.Height
	if len(frame.Gray) < totalPixels {
		return nil
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if d.bg == nil || d.width != frame.Width || d.height != frame.Height {
		return d.initOrResizeLocked(frame, totalPixels)
	}

	thresh := float64(d.cfg.PixelThreshold)
	wholeChanged := 0
	for i := 0; i < totalPixels; i++ {
		diff := math.Abs(float64(frame.Gray[i]) - float64(d.bg[i]))
		changed := diff > thresh
		d.changedBuf[i] = changed
		if changed {
			wholeChanged++
		}
	}

	wholePct := float64(wholeChanged) * 100.0 / float64(totalPixels)
	if wholePct > d.cfg.GlobalResetPercent {
		for i := 0; i < totalPixels; i++ {
			d.bg[i] = float32(frame.Gray[i])
		}
		for i := range d.states {
			d.states[i].pending = false
			d.states[i].pendingPeak = 0
		}
		for idx := range d.zones {
			d.lastLevels[d.zones[idx].Name] = 0
		}
		return nil
	}

	w := float32(d.cfg.BGWeight)
	oneMinusW := 1 - w
	for i := 0; i < totalPixels; i++ {
		d.bg[i] = oneMinusW*d.bg[i] + w*float32(frame.Gray[i])
	}

	var events []Event
	for idx := range d.zones {
		if ev, ok := d.stepZoneLocked(idx, frame.Arrival); ok {
			events = append(events, ev)
		}
	}

	return events
}

func (d *Detector) initOrResizeLocked(frame framesource.Frame, totalPixels int) []Event {
	var flushed []Event
	if d.bg != nil {
		flushed = d.flushLocked(frame.Arrival)
	}
	compiled, err := CompileZones(frame.Width, frame.Height, d.cfg.Zones)
	if err != nil {
		return flushed
	}
	d.width = frame.Width
	d.height = frame.Height
	d.zones = compiled
	d.states = make([]zoneState, len(compiled))
	d.lastLevels = make(map[string]float64, len(compiled))
	for idx := range compiled {
		d.lastLevels[compiled[idx].Name] = 0
	}
	d.bg = make([]float32, totalPixels)
	d.changedBuf = make([]bool, totalPixels)
	for i := 0; i < totalPixels; i++ {
		d.bg[i] = float32(frame.Gray[i])
	}
	return flushed
}

func (d *Detector) stepZoneLocked(idx int, arrival time.Time) (Event, bool) {
	z := &d.zones[idx]
	var score float64
	var exceeded bool
	if len(z.Pixels) > 0 {
		changedInZone := 0
		for _, pix := range z.Pixels {
			if d.changedBuf[pix] {
				changedInZone++
			}
		}
		score = float64(changedInZone) * 100.0 / float64(len(z.Pixels))
		exceeded = changedInZone > 0 && score >= d.cfg.ZonePercent
	}
	d.lastLevels[z.Name] = score

	st := &d.states[idx]
	if !st.active {
		if !exceeded {
			st.pending = false
			st.pendingPeak = 0
			return Event{}, false
		}
		if d.cfg.KeyframeOnly {
			st.active = true
			st.pending = false
			st.pendingPeak = 0
			st.activePeak = score
			st.inQuiet = false
			return Event{
				Kind:      EventStart,
				CameraID:  d.cfg.CameraID,
				ZoneName:  z.Name,
				Time:      arrival,
				PeakScore: score,
			}, true
		}
		if !st.pending {
			st.pending = true
			st.pendingSince = arrival
			st.pendingPeak = score
		} else if score > st.pendingPeak {
			st.pendingPeak = score
		}
		if arrival.Sub(st.pendingSince) >= d.cfg.StartDelay {
			st.active = true
			st.pending = false
			st.activePeak = st.pendingPeak
			st.pendingPeak = 0
			st.inQuiet = false
			return Event{
				Kind:      EventStart,
				CameraID:  d.cfg.CameraID,
				ZoneName:  z.Name,
				Time:      st.pendingSince,
				PeakScore: st.activePeak,
			}, true
		}
		return Event{}, false
	}

	if exceeded {
		st.inQuiet = false
		if score > st.activePeak {
			st.activePeak = score
		}
		return Event{}, false
	}

	if !st.inQuiet {
		st.inQuiet = true
		st.quietSince = arrival
	}
	if arrival.Sub(st.quietSince) >= d.cfg.StopQuiet {
		st.active = false
		st.inQuiet = false
		peak := st.activePeak
		st.activePeak = 0
		return Event{
			Kind:      EventStop,
			CameraID:  d.cfg.CameraID,
			ZoneName:  z.Name,
			Time:      arrival,
			PeakScore: peak,
		}, true
	}
	return Event{}, false
}

// Flush emits EventStop at now for all currently active zones and resets all
// pending and active tracking state.
func (d *Detector) Flush(now time.Time) []Event {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.flushLocked(now)
}

func (d *Detector) flushLocked(now time.Time) []Event {
	var events []Event
	for idx := range d.zones {
		z := &d.zones[idx]
		if d.states[idx].active {
			events = append(events, Event{
				Kind:      EventStop,
				CameraID:  d.cfg.CameraID,
				ZoneName:  z.Name,
				Time:      now,
				PeakScore: d.states[idx].activePeak,
			})
		}
		d.states[idx] = zoneState{}
		d.lastLevels[z.Name] = 0
	}
	d.bg = nil
	return events
}

// ActiveZones returns a sorted list of zone names that currently have active motion.
func (d *Detector) ActiveZones() []string {
	d.mu.Lock()
	defer d.mu.Unlock()

	var out []string
	for idx := range d.zones {
		if d.states[idx].active {
			out = append(out, d.zones[idx].Name)
		}
	}
	sort.Strings(out)
	return out
}

// LastLevels returns a defensive copy of the most recent per-zone changed
// pixel percentage.
func (d *Detector) LastLevels() map[string]float64 {
	d.mu.Lock()
	defer d.mu.Unlock()

	out := make(map[string]float64, len(d.lastLevels))
	for k, v := range d.lastLevels {
		out[k] = v
	}
	return out
}

// Levels returns a thread-safe copy of the most recent per-zone changed pixel
// percentage.
func (d *Detector) Levels() map[string]float64 {
	return d.LastLevels()
}
