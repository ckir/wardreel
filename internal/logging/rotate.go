package logging

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// File budget: the active file plus FileCount-1 rotated files of at most
// FileMaxBytes each; if rotation keeps failing the active file is truncated
// at 2*FileMaxBytes.
const (
	FileName     = "wardreel.log"
	FileMaxBytes = 10 << 20
	FileCount    = 5
)

// ReopenEvery is how long an unhealthy file sink waits before trying to open
// the file again. A variable so tests can shorten it.
var ReopenEvery = 30 * time.Second

// renameRetryAfter is the minimum gap between rotation attempts after a
// failed rename.
const renameRetryAfter = time.Second

// fileHandle is the part of *os.File the writer uses.
type fileHandle interface {
	io.Writer
	io.Closer
}

// Test seams.
var (
	renameFile = os.Rename
	removeFile = os.Remove
	// openFile opens path for appending, emptying it first when trunc is
	// set. Truncation reopens rather than calling Truncate: on Windows an
	// O_APPEND handle has no write-data access and Truncate is denied.
	openFile = func(path string, trunc bool) (fileHandle, int64, error) {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			return nil, 0, err
		}
		flag := os.O_CREATE | os.O_WRONLY | os.O_APPEND
		if trunc {
			flag |= os.O_TRUNC
		}
		f, err := os.OpenFile(path, flag, 0o640)
		if err != nil {
			return nil, 0, err
		}
		st, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, 0, err
		}
		return f, st.Size(), nil
	}
	now = time.Now
)

var errFileUnavailable = errors.New("log file unavailable")

// rotatingFile is written by one goroutine (an asyncWriter) and read for
// health by others.
type rotatingFile struct {
	path    string
	maxSize int64
	count   int
	// onState is called outside the lock when the sink turns unhealthy
	// (err != nil) or recovers (err == nil).
	onState func(err error)

	mu          sync.Mutex
	fh          fileHandle
	size        int64
	errText     string
	nextReopen  time.Time
	renameAfter time.Time
}

func newRotatingFile(dir string, onState func(error)) *rotatingFile {
	f := &rotatingFile{
		path:    filepath.Join(dir, FileName),
		maxSize: FileMaxBytes,
		count:   FileCount,
		onState: onState,
	}
	f.mu.Lock()
	err := f.open()
	f.mu.Unlock()
	if err != nil && onState != nil {
		onState(err)
	}
	return f
}

// open must be called with mu held.
func (f *rotatingFile) open() error { return f.openMode(false) }

// openMode must be called with mu held.
func (f *rotatingFile) openMode(trunc bool) error {
	fh, size, err := openFile(f.path, trunc)
	if err != nil {
		f.fh = nil
		f.errText = err.Error()
		f.nextReopen = now().Add(ReopenEvery)
		return err
	}
	f.fh, f.size, f.errText = fh, size, ""
	return nil
}

func (f *rotatingFile) Write(p []byte) (int, error) {
	var stateErr error
	notify := false
	f.mu.Lock()
	n, err := f.writeLocked(p, &stateErr, &notify)
	f.mu.Unlock()
	if notify && f.onState != nil {
		f.onState(stateErr)
	}
	return n, err
}

func (f *rotatingFile) writeLocked(p []byte, stateErr *error, notify *bool) (int, error) {
	if f.fh == nil {
		if now().Before(f.nextReopen) {
			return 0, errFileUnavailable
		}
		if err := f.open(); err != nil {
			return 0, errFileUnavailable
		}
		*stateErr, *notify = nil, true
	}
	if f.size > 0 && f.size+int64(len(p)) > f.maxSize && !now().Before(f.renameAfter) {
		f.rotate()
		if f.fh == nil {
			*stateErr, *notify = errors.New(f.errText), true
			return 0, errFileUnavailable
		}
	}
	if f.size > 0 && f.size+int64(len(p)) > 2*f.maxSize {
		_ = f.fh.Close()
		if err := f.openMode(true); err != nil {
			*stateErr, *notify = err, true
			return 0, errFileUnavailable
		}
		line := fmt.Sprintf(`{"time":%q,"level":"WARN","msg":"log file truncated: rotation failed","component":"logging"}`+"\n",
			now().Format(time.RFC3339Nano))
		if n, err := io.WriteString(f.fh, line); err == nil {
			f.size += int64(n)
		}
	}
	n, err := f.fh.Write(p)
	f.size += int64(n)
	if err != nil {
		_ = f.fh.Close()
		f.fh = nil
		f.errText = err.Error()
		f.nextReopen = now().Add(ReopenEvery)
		*stateErr, *notify = err, true
		return n, err
	}
	return n, nil
}

// rotatingSuffix names the temporary file the active file is renamed to
// before the history is shifted.
const rotatingSuffix = ".rotating"

// rotate moves the active file to path.1, shifting path.N to path.N+1 and
// dropping the oldest, then reopens path. The active file is renamed to a
// temporary sibling first: if that fails (on Windows any handle opened without
// FILE_SHARE_DELETE blocks it) nothing has been shifted, so the history stays
// intact, the active file is reopened and appended to, and the next attempt
// waits renameRetryAfter. A temporary file left by a crash is promoted to
// path.1 first rather than overwritten, so its lines survive. Must be called
// with mu held.
func (f *rotatingFile) rotate() {
	_ = f.fh.Close()
	f.fh = nil
	tmp := f.path + rotatingSuffix
	if _, err := os.Lstat(tmp); err == nil {
		if err := f.shiftIn(tmp); err != nil {
			f.renameAfter = now().Add(renameRetryAfter)
			_ = f.open()
			return
		}
	}
	if err := renameFile(f.path, tmp); err != nil {
		f.renameAfter = now().Add(renameRetryAfter)
		_ = f.open()
		return
	}
	// If this fails the data stays in tmp and the next rotation promotes it.
	if err := f.shiftIn(tmp); err != nil {
		f.renameAfter = now().Add(renameRetryAfter)
	}
	_ = f.open()
}

// shiftIn drops path.(count-1), shifts path.i to path.i+1 and renames src to
// path.1. Must be called with mu held.
func (f *rotatingFile) shiftIn(src string) error {
	// Errors are ignored: a missing file is normal, and a stuck one is
	// replaced by the rename below.
	_ = removeFile(fmt.Sprintf("%s.%d", f.path, f.count-1))
	for i := f.count - 2; i >= 1; i-- {
		_ = renameFile(fmt.Sprintf("%s.%d", f.path, i), fmt.Sprintf("%s.%d", f.path, i+1))
	}
	return renameFile(src, f.path+".1")
}

// Err returns "" while the sink is healthy, else the last error text.
func (f *rotatingFile) Err() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.errText
}

// Path returns the active file's path.
func (f *rotatingFile) Path() string { return f.path }

// Close closes the active file.
func (f *rotatingFile) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fh == nil {
		return nil
	}
	err := f.fh.Close()
	f.fh = nil
	return err
}
