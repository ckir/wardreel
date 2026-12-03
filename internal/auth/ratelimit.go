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

type rateEntry struct {
	key         string
	failures    []time.Time
	lockedUntil time.Time
}

// RateLimiter enforces per-client (/32 IPv4, /64 IPv6) lockouts and a global
// failure-rate backstop using a bounded, oldest-evicting table.
type RateLimiter struct {
	mu             sync.Mutex
	maxEntries     int
	now            func() time.Time
	entries        map[string]*list.Element
	order          *list.List
	globalFailures []time.Time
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

// Allow reports whether key is permitted to attempt setup or login.
func (rl *RateLimiter) Allow(key string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := rl.now()
	cutoff := now.Add(-rateLimitWindow)

	rl.globalFailures = pruneTimestamps(rl.globalFailures, cutoff)
	if len(rl.globalFailures) >= globalFailureLimit {
		return false
	}

	elem, ok := rl.entries[key]
	if !ok {
		return true
	}
	entry := elem.Value.(*rateEntry)
	if !entry.lockedUntil.IsZero() && now.Before(entry.lockedUntil) {
		return false
	}
	entry.failures = pruneTimestamps(entry.failures, cutoff)
	if len(entry.failures) >= perKeyFailureLimit {
		return false
	}
	if len(entry.failures) == 0 {
		rl.order.Remove(elem)
		delete(rl.entries, key)
	}
	return true
}

// RecordFailure records a failed setup or login attempt for key against both
// the per-key lockout counter and the global backstop.
func (rl *RateLimiter) RecordFailure(key string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := rl.now()
	cutoff := now.Add(-rateLimitWindow)

	rl.globalFailures = pruneTimestamps(rl.globalFailures, cutoff)
	rl.globalFailures = append(rl.globalFailures, now)

	var entry *rateEntry
	if elem, ok := rl.entries[key]; ok {
		rl.order.MoveToBack(elem)
		entry = elem.Value.(*rateEntry)
		entry.failures = pruneTimestamps(entry.failures, cutoff)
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

	entry.failures = append(entry.failures, now)
	if len(entry.failures) >= perKeyFailureLimit {
		entry.lockedUntil = now.Add(rateLimitWindow)
	}
}

// Reset clears the per-key failure state on a successful authentication without
// resetting the global backstop window.
func (rl *RateLimiter) Reset(key string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	if elem, ok := rl.entries[key]; ok {
		rl.order.Remove(elem)
		delete(rl.entries, key)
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
