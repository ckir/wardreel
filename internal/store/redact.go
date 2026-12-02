package store

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
)

// rtspCredPattern matches embedded credentials in rtsp:// and rtsps:// URLs
// (including passwords containing '@'), stopping before the first '/' or
// whitespace so '@' inside paths or query strings is untouched.
var rtspCredPattern = regexp.MustCompile(`(?i)(rtsps?://)([^\s/]+)@`)

// SecretRegistry holds non-empty secret strings that RedactHandler scrubs from
// structured log output. It is safe for concurrent use.
type SecretRegistry struct {
	mu      sync.RWMutex
	secrets []string
}

// Set replaces the registered secrets with a deduplicated, longest-first list
// of non-empty strings.
func (r *SecretRegistry) Set(secrets []string) {
	if r == nil {
		return
	}
	seen := make(map[string]struct{}, len(secrets))
	cleaned := make([]string, 0, len(secrets))
	for _, s := range secrets {
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		cleaned = append(cleaned, s)
	}
	sort.Slice(cleaned, func(i, j int) bool {
		return len(cleaned[i]) > len(cleaned[j])
	})

	r.mu.Lock()
	r.secrets = cleaned
	r.mu.Unlock()
}

// Add registers an additional non-empty secret string.
func (r *SecretRegistry) Add(secret string) {
	if r == nil || secret == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if slices.Contains(r.secrets, secret) {
		return
	}
	r.secrets = append(r.secrets, secret)
	sort.Slice(r.secrets, func(i, j int) bool {
		return len(r.secrets[i]) > len(r.secrets[j])
	})
}

func (r *SecretRegistry) scrub(s string) string {
	if r == nil {
		return s
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, secret := range r.secrets {
		s = strings.ReplaceAll(s, secret, "***")
	}
	return s
}

type redactedError string

func (e redactedError) Error() string { return string(e) }

// RedactHandler wraps an slog.Handler and strips RTSP URL credentials as well
// as any secrets registered in SecretRegistry from messages and attributes.
type RedactHandler struct {
	inner   slog.Handler
	secrets *SecretRegistry
}

// NewRedactHandler returns a RedactHandler wrapping inner. secrets may be nil
// if only URL credential scrubbing is needed.
func NewRedactHandler(inner slog.Handler, secrets *SecretRegistry) *RedactHandler {
	return &RedactHandler{
		inner:   inner,
		secrets: secrets,
	}
}

func (h *RedactHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *RedactHandler) Handle(ctx context.Context, r slog.Record) error {
	nr := slog.NewRecord(r.Time, r.Level, h.scrub(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		nr.AddAttrs(h.scrubAttr(a))
		return true
	})
	return h.inner.Handle(ctx, nr)
}

func (h *RedactHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	scrubbed := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		scrubbed[i] = h.scrubAttr(a)
	}
	return &RedactHandler{
		inner:   h.inner.WithAttrs(scrubbed),
		secrets: h.secrets,
	}
}

func (h *RedactHandler) WithGroup(name string) slog.Handler {
	return &RedactHandler{
		inner:   h.inner.WithGroup(name),
		secrets: h.secrets,
	}
}

func (h *RedactHandler) scrub(s string) string {
	s = rtspCredPattern.ReplaceAllString(s, "${1}***@")
	return h.secrets.scrub(s)
}

func (h *RedactHandler) scrubAttr(a slog.Attr) slog.Attr {
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, h.scrub(v.String()))
	case slog.KindGroup:
		group := v.Group()
		out := make([]slog.Attr, len(group))
		for i, ga := range group {
			out[i] = h.scrubAttr(ga)
		}
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(out...)}
	case slog.KindAny:
		switch val := v.Any().(type) {
		case error:
			return slog.Any(a.Key, redactedError(h.scrub(val.Error())))
		case fmt.Stringer:
			return slog.String(a.Key, h.scrub(val.String()))
		case string:
			return slog.String(a.Key, h.scrub(val))
		}
	}
	return slog.Attr{Key: a.Key, Value: v}
}
