package logging

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Format selects the stderr encoding. The file is always JSON.
type Format string

// Supported formats.
const (
	FormatText Format = "text"
	FormatJSON Format = "json"
)

// QueueLen is the number of lines each async sink buffers before dropping.
const QueueLen = 4096

// DropReportEvery is how often dropped-line counts are reported. A variable
// so tests can shorten it.
var DropReportEvery = 5 * time.Second

// ParseFormat parses "text" or "json".
func ParseFormat(s string) (Format, error) {
	switch Format(s) {
	case FormatText, FormatJSON:
		return Format(s), nil
	}
	return "", fmt.Errorf("invalid log format %q (want text or json)", s)
}

// ParseLevel parses debug, info, warn (or warning) and error, case-insensitively.
func ParseLevel(s string) (slog.Level, error) {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	}
	return 0, fmt.Errorf("invalid log level %q (want debug, info, warn or error)", s)
}

// LevelName returns the lower-case name ParseLevel accepts for l.
func LevelName(l slog.Level) string {
	switch {
	case l < slog.LevelInfo:
		return "debug"
	case l < slog.LevelWarn:
		return "info"
	case l < slog.LevelError:
		return "warn"
	}
	return "error"
}

// Config configures New.
type Config struct {
	Format Format
	Level  slog.Level
	Dir    string // "" disables the file sink
	Stderr io.Writer
	// Redact, when set, wraps the fan-out handler so every sink sees the
	// same redacted records. It is a function rather than a registry so this
	// package stays free of the store (and SQLite) dependency.
	Redact func(slog.Handler) slog.Handler
}

// Logging owns the root logger and its sinks.
type Logging struct {
	Logger *slog.Logger
	Level  *slog.LevelVar
	Ring   *Ring
	// Console writes only to the console, in the configured format, whatever
	// the level: for lines that must be seen but never kept, such as the
	// one-time setup code. It skips the level gate, redaction, the ring and
	// the file, so callers add their own component.
	Console *slog.Logger

	stderr *asyncWriter
	file   *asyncWriter
	rf     *rotatingFile

	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

// New builds the root logger. It fails only for an invalid Format; a log file
// that cannot be opened leaves the file sink unhealthy (see FileError).
func New(cfg Config) (*Logging, error) {
	if _, err := ParseFormat(string(cfg.Format)); err != nil {
		return nil, err
	}
	l := &Logging{
		Level: new(slog.LevelVar),
		Ring:  NewRing(RingSize),
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
	}
	l.Level.Set(cfg.Level)
	all := &slog.HandlerOptions{Level: slog.LevelDebug}

	l.stderr = newAsyncWriter(cfg.Stderr, QueueLen)
	var stderrH slog.Handler = slog.NewTextHandler(l.stderr, all)
	if cfg.Format == FormatJSON {
		stderrH = slog.NewJSONHandler(l.stderr, all)
	}
	l.Console = slog.New(stderrH)
	children := []slog.Handler{ringHandler{l.Ring}, stderrH}

	// The file sink reports its health through the logger it feeds, which
	// exists only after the handlers are built.
	var self *slog.Logger
	var selfMu sync.Mutex
	onState := func(err error) {
		selfMu.Lock()
		lg := self
		selfMu.Unlock()
		if lg == nil {
			return
		}
		if err != nil {
			lg.Error("log file unavailable", "err", err)
		} else {
			lg.Info("log file available again")
		}
	}
	if cfg.Dir != "" {
		l.rf = newRotatingFile(cfg.Dir, onState)
		l.file = newAsyncWriter(l.rf, QueueLen)
		children = append(children, slog.NewJSONHandler(l.file, all))
	}

	var root slog.Handler = newFanout(l.Level, children...)
	if cfg.Redact != nil {
		root = cfg.Redact(root)
	}
	l.Logger = slog.New(root)
	selfMu.Lock()
	self = l.Logger.With(KeyComponent, "logging")
	selfMu.Unlock()
	if l.rf != nil {
		if msg := l.rf.Err(); msg != "" {
			self.Error("log file unavailable", "err", errors.New(msg))
		}
	}
	go l.reportDrops(self)
	return l, nil
}

func (l *Logging) reportDrops(lg *slog.Logger) {
	defer close(l.done)
	t := time.NewTicker(DropReportEvery)
	defer t.Stop()
	var lastStderr, lastFile uint64
	for {
		select {
		case <-l.stop:
			return
		case <-t.C:
			s, f := l.Dropped()
			if s > lastStderr {
				lg.Warn("log lines dropped", "sink", "stderr", "count", s-lastStderr)
				lastStderr = s
			}
			if f > lastFile {
				lg.Warn("log lines dropped", "sink", "file", "count", f-lastFile)
				lastFile = f
			}
		}
	}
}

// Dropped returns the lines lost so far by the stderr and file sinks.
func (l *Logging) Dropped() (stderr, file uint64) {
	stderr = l.stderr.Dropped()
	if l.file != nil {
		file = l.file.Dropped()
	}
	return stderr, file
}

// FilePath returns the active log file path, or "" when the file sink is
// disabled.
func (l *Logging) FilePath() string {
	if l.rf == nil {
		return ""
	}
	return l.rf.Path()
}

// FileError returns "" while the file sink is healthy or disabled, else the
// last open or write error.
func (l *Logging) FileError() string {
	if l.rf == nil {
		return ""
	}
	return l.rf.Err()
}

// Close stops the drop reporter, drains both sinks until ctx ends and closes
// the log file. Lines logged after Close are discarded.
func (l *Logging) Close(ctx context.Context) error {
	var errs []error
	l.closeOnce.Do(func() {
		close(l.stop)
		<-l.done
		errs = append(errs, l.stderr.Close(ctx))
		if l.file != nil {
			err := l.file.Close(ctx)
			errs = append(errs, err)
			if err == nil {
				// Only once drained: a still-blocked write holds rf's lock.
				errs = append(errs, l.rf.Close())
			}
		}
	})
	return errors.Join(errs...)
}
