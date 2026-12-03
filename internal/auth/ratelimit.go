package auth

import (
	"container/list"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	defaultRateLimitMaxEntries = 4096
	rateLimitWindow            = time.Minute
	perKeyFailureLimit         = 5
	globalFailureLimit         = 10
)

// AttemptOutcome specifies how an in-flight RateLimiter attempt concluded.
type AttemptOutcome uint8

const (
	// AttemptCancel releases an in-flight reservation without recording a failure
	// or clearing prior failures.
	AttemptCancel AttemptOutcome = iota
	// AttemptFailure records a failed authentication attempt against both the
	// per-key lockout and the global backstop.
	AttemptFailure
	// AttemptSuccess resets the per-key failure state while preserving the
	// global backstop history.
	AttemptSuccess
)

type rateEntry struct {
	key         string
	failures    []time.Time
	inFlight    int
	lockedUntil time.Time
}

// Attempt represents an atomic in-flight reservation in a RateLimiter.
// Callers must call Finish exactly once (a deferred Finish(AttemptCancel) is
// safe and idempotent after an explicit Finish).
type Attempt struct {
	rl    *RateLimiter
	key   string
	entry *rateEntry
	done  bool
}

// RateLimiter enforces per-client (/32 IPv4, /64 IPv6) lockouts and a global
// failure-rate backstop using a bounded, oldest-evicting table with atomic
// in-flight attempt reservations.
type RateLimiter struct {
	mu             sync.Mutex
	maxEntries     int
	now            func() time.Time
	entries        map[string]*list.Element
	order          *list.List
	globalFailures []time.Time
	globalInFlight int
}

// NewRateLimiter constructs a RateLimiter holding up to maxEntries client
// records (defaulting to 4096 if <= 0) and reading timestamps from now
// (defaulting to time.Now if nil).
func NewRateLimiter(maxEntries int, now func() time.Time) *RateLimiter {
	if maxEntries <= 0 {
		maxEntries = defaultRateLimitMaxEntries
	}
	if now == nil {
		now = time.Now
	}
	return &RateLimiter{
		maxEntries: maxEntries,
		now:        now,
		entries:    make(map[string]*list.Element),
		order:      list.New(),
	}
}

// ClientKey extracts the rate-limit bucket key strictly from RemoteAddr.
// IPv4 and IPv4-mapped IPv6 addresses map to their IPv4 address; IPv6 addresses
// are grouped by their /64 prefix. Forwarded HTTP headers are never used.
func ClientKey(remoteAddr string) string {
	host := strings.TrimSpace(remoteAddr)
	if host == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	} else {
		host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return ""
	}
	addr = addr.Unmap().WithZone("")
	if addr.Is4() {
		return addr.String()
	}
	prefix, err := addr.Prefix(64)
	if err != nil {
		return ""
	}
	return prefix.Masked().String()
}

// BeginAttempt atomically checks per-key and global limits (including currently
// in-flight attempts) and, if allowed, reserves an in-flight slot for key.
func (rl *RateLimiter) BeginAttempt(key string) (*Attempt, bool) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := rl.now()
	cutoff := now.Add(-rateLimitWindow)

	rl.globalFailures = pruneTimestamps(rl.globalFailures, cutoff)
	if len(rl.globalFailures)+rl.globalInFlight >= globalFailureLimit {
		return nil, false
	}

	var entry *rateEntry
	if elem, ok := rl.entries[key]; ok {
		entry = elem.Value.(*rateEntry)
		if !entry.lockedUntil.IsZero() && now.Before(entry.lockedUntil) {
			return nil, false
		}
		entry.failures = pruneTimestamps(entry.failures, cutoff)
		if len(entry.failures)+entry.inFlight >= perKeyFailureLimit {
			return nil, false
		}
		rl.order.MoveToBack(elem)
	} else {
		if len(rl.entries) >= rl.maxEntries {
			if front := rl.order.Front(); front != nil {
				rl.order.Remove(front)
				delete(rl.entries, front.Value.(*rateEntry).key)
			}
		}
		entry = &rateEntry{key: key}
		elem := rl.order.PushBack(entry)
		rl.entries[key] = elem
	}

	rl.globalInFlight++
	entry.inFlight++
	return &Attempt{
		rl:    rl,
		key:   key,
		entry: entry,
	}, true
}

// Finish completes the attempt reservation with outcome. Subsequent calls are
// no-ops.
func (a *Attempt) Finish(outcome AttemptOutcome) {
	if a == nil || a.rl == nil {
		return
	}
	rl := a.rl

	rl.mu.Lock()
	defer rl.mu.Unlock()

	if a.done {
		return
	}
	a.done = true

	rl.globalInFlight--
	a.entry.inFlight--

	now := rl.now()
	cutoff := now.Add(-rateLimitWindow)

	elem, ok := rl.entries[a.key]
	live := ok && elem.Value.(*rateEntry) == a.entry

	switch outcome {
	case AttemptFailure:
		rl.globalFailures = pruneTimestamps(rl.globalFailures, cutoff)
		rl.globalFailures = append(rl.globalFailures, now)
		if live {
			rl.order.MoveToBack(elem)
			a.entry.failures = pruneTimestamps(a.entry.failures, cutoff)
			a.entry.failures = append(a.entry.failures, now)
			if len(a.entry.failures) >= perKeyFailureLimit {
				a.entry.lockedUntil = now.Add(rateLimitWindow)
			} else if !a.entry.lockedUntil.IsZero() && !now.Before(a.entry.lockedUntil) {
				a.entry.lockedUntil = time.Time{}
			}
		}
	case AttemptSuccess:
		if live {
			if a.entry.inFlight == 0 {
				rl.order.Remove(elem)
				delete(rl.entries, a.key)
			} else {
				a.entry.failures = nil
				a.entry.lockedUntil = time.Time{}
			}
		}
	case AttemptCancel:
		if live && a.entry.inFlight == 0 {
			a.entry.failures = pruneTimestamps(a.entry.failures, cutoff)
			if len(a.entry.failures) == 0 && (a.entry.lockedUntil.IsZero() || !now.Before(a.entry.lockedUntil)) {
				rl.order.Remove(elem)
				delete(rl.entries, a.key)
			}
		}
	}
}

func pruneTimestamps(ts []time.Time, cutoff time.Time) []time.Time {
	n := 0
	for _, t := range ts {
		if t.After(cutoff) {
			ts[n] = t
			n++
		}
	}
	return ts[:n]
}
