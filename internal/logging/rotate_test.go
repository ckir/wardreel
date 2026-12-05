package logging

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func readFile(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// smallFile returns a rotating file with a 100-byte limit.
func smallFile(t *testing.T, dir string, onState func(error)) *rotatingFile {
	t.Helper()
	f := newRotatingFile(dir, onState)
	f.maxSize = 100
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// fakeClock replaces now for one test.
func fakeClock(t *testing.T) *time.Time {
	t.Helper()
	clock := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	old := now
	now = func() time.Time { return clock }
	t.Cleanup(func() { now = old })
	return &clock
}

func line(c byte, n int) []byte {
	return []byte(strings.Repeat(string(c), n-1) + "\n")
}

func files(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names
}

func TestRotateBySizeKeepsCount(t *testing.T) {
	dir := t.TempDir()
	f := smallFile(t, dir, nil)
	for i := 0; i < 20; i++ {
		if _, err := f.Write(line(byte('a'+i), 60)); err != nil {
			t.Fatal(err)
		}
	}
	got := files(t, dir)
	if len(got) != FileCount {
		t.Fatalf("files = %v, want %d", got, FileCount)
	}
	// Newest line in the active file, the one before it in .1.
	if !strings.HasPrefix(readFile(t, dir), "t") {
		t.Fatalf("active file holds %q", readFile(t, dir))
	}
	b, _ := os.ReadFile(filepath.Join(dir, FileName+".1"))
	if !strings.HasPrefix(string(b), "s") {
		t.Fatalf(".1 holds %q", b)
	}
	for _, name := range got {
		st, _ := os.Stat(filepath.Join(dir, name))
		if st.Size() > 100 {
			t.Fatalf("%s is %d bytes", name, st.Size())
		}
	}
}

func TestRotateOversizeLineWrittenWhole(t *testing.T) {
	dir := t.TempDir()
	f := smallFile(t, dir, nil)
	_, _ = f.Write(line('a', 10))
	big := line('b', 250)
	if _, err := f.Write(big); err != nil {
		t.Fatal(err)
	}
	if readFile(t, dir) != string(big) {
		t.Fatal("oversize line not alone and whole in a fresh file")
	}
}

func TestRotateAtStartupWhenExistingFileFull(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, FileName), line('x', 100), 0o640); err != nil {
		t.Fatal(err)
	}
	f := smallFile(t, dir, nil)
	_, _ = f.Write(line('y', 10))
	if readFile(t, dir) != string(line('y', 10)) {
		t.Fatalf("active = %q", readFile(t, dir))
	}
	if _, err := os.Stat(filepath.Join(dir, FileName+".1")); err != nil {
		t.Fatal("previous file not rotated to .1")
	}
}

func TestRotateAppendsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	f := smallFile(t, dir, nil)
	_, _ = f.Write([]byte("first\n"))
	_ = f.Close()
	g := smallFile(t, dir, nil)
	_, _ = g.Write([]byte("second\n"))
	if readFile(t, dir) != "first\nsecond\n" {
		t.Fatalf("got %q", readFile(t, dir))
	}
}

func TestRotateRenameFailureKeepsWritingThenTruncates(t *testing.T) {
	dir := t.TempDir()
	clock := fakeClock(t)
	old := renameFile
	renameFile = func(from, to string) error {
		if from == filepath.Join(dir, FileName) {
			return errors.New("sharing violation")
		}
		return old(from, to)
	}
	t.Cleanup(func() { renameFile = old })

	f := smallFile(t, dir, nil)
	_, _ = f.Write(line('a', 60))
	_, _ = f.Write(line('b', 60)) // rotation fails, appended: 120 bytes
	if got := readFile(t, dir); got != string(line('a', 60))+string(line('b', 60)) {
		t.Fatalf("after failed rename: %q", got)
	}
	*clock = clock.Add(2 * time.Second) // retry allowed, fails again
	_, _ = f.Write(line('c', 60))       // 180 bytes
	_, _ = f.Write(line('d', 60))       // would be 240 > 200: truncate first
	got := readFile(t, dir)
	if !strings.HasPrefix(got, `{"time":`) || !strings.Contains(got, "log file truncated: rotation failed") {
		t.Fatalf("no truncation notice: %q", got)
	}
	if !strings.HasSuffix(got, string(line('d', 60))) || strings.Contains(got, "aaa") {
		t.Fatalf("after truncate: %q", got)
	}
}

func TestRotateOpenFailureRetriesAfterReopenEvery(t *testing.T) {
	dir := t.TempDir()
	clock := fakeClock(t)
	oldOpen := openFile
	fail := true
	openFile = func(path string, trunc bool) (fileHandle, int64, error) {
		if fail {
			return nil, 0, errors.New("permission denied")
		}
		return oldOpen(path, trunc)
	}
	t.Cleanup(func() { openFile = oldOpen })

	var states []error
	f := smallFile(t, dir, func(err error) { states = append(states, err) })
	if f.Err() != "permission denied" {
		t.Fatalf("Err = %q", f.Err())
	}
	if _, err := f.Write([]byte("x\n")); !errors.Is(err, errFileUnavailable) {
		t.Fatalf("write err = %v", err)
	}
	fail = false
	if _, err := f.Write([]byte("x\n")); err == nil {
		t.Fatal("reopened before ReopenEvery")
	}
	*clock = clock.Add(ReopenEvery)
	if _, err := f.Write([]byte("ok\n")); err != nil {
		t.Fatal(err)
	}
	if f.Err() != "" || readFile(t, dir) != "ok\n" {
		t.Fatalf("not recovered: err=%q file=%q", f.Err(), readFile(t, dir))
	}
	if len(states) != 2 || states[0] == nil || states[1] != nil {
		t.Fatalf("state transitions = %v, want [err, nil]", states)
	}
}

// failingHandle fails every write.
type failingHandle struct{}

func (failingHandle) Write([]byte) (int, error) { return 0, errors.New("disk full") }
func (failingHandle) Close() error              { return nil }

func TestRotateWriteFailureMarksUnhealthy(t *testing.T) {
	dir := t.TempDir()
	fakeClock(t)
	oldOpen := openFile
	openFile = func(string, bool) (fileHandle, int64, error) { return failingHandle{}, 0, nil }
	t.Cleanup(func() { openFile = oldOpen })

	var states []error
	f := smallFile(t, dir, func(err error) { states = append(states, err) })
	if _, err := f.Write([]byte("x\n")); err == nil {
		t.Fatal("write succeeded")
	}
	if f.Err() != "disk full" || len(states) != 1 || states[0] == nil {
		t.Fatalf("err=%q states=%v", f.Err(), states)
	}
}

func TestRotateFailedRenameKeepsHistory(t *testing.T) {
	dir := t.TempDir()
	clock := fakeClock(t)
	base := filepath.Join(dir, FileName)
	hist := map[string]string{}
	for i := 1; i < FileCount; i++ {
		p := base + "." + string(rune('0'+i))
		hist[p] = "history " + string(rune('0'+i)) + "\n"
		if err := os.WriteFile(p, []byte(hist[p]), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	old := renameFile
	failActive := true
	renameFile = func(from, to string) error {
		if failActive && from == base {
			return errors.New("sharing violation")
		}
		return old(from, to)
	}
	t.Cleanup(func() { renameFile = old })

	f := smallFile(t, dir, nil)
	var want strings.Builder
	for i := 0; i < 6; i++ {
		l := line(byte('a'+i), 30) // 6*30 stays under 2*maxSize: no truncation
		want.Write(l)
		if _, err := f.Write(l); err != nil {
			t.Fatal(err)
		}
		*clock = clock.Add(2 * renameRetryAfter) // every write may retry rotation
		for p, content := range hist {
			b, err := os.ReadFile(p)
			if err != nil || string(b) != content {
				t.Fatalf("after write %d: %s = %q, %v; want %q", i, p, b, err, content)
			}
		}
	}
	if got := readFile(t, dir); got != want.String() {
		t.Fatalf("active = %q, want %q", got, want.String())
	}

	failActive = false
	if _, err := f.Write(line('z', 30)); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, dir); got != string(line('z', 30)) {
		t.Fatalf("active after rotation = %q", got)
	}
	b, _ := os.ReadFile(base + ".1")
	if string(b) != want.String() {
		t.Fatalf(".1 = %q, want %q", b, want.String())
	}
	for i := 2; i < FileCount; i++ {
		b, _ := os.ReadFile(base + "." + string(rune('0'+i)))
		if w := hist[base+"."+string(rune('0'+i-1))]; string(b) != w {
			t.Fatalf(".%d = %q, want %q", i, b, w)
		}
	}
	if got := files(t, dir); len(got) != FileCount {
		t.Fatalf("files = %v, want %d", got, FileCount)
	}
}

func TestRotateLeftoverTempIsKept(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, FileName)
	if err := os.WriteFile(base+".rotating", []byte("crashed\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(base, line('x', 100), 0o640); err != nil {
		t.Fatal(err)
	}
	f := smallFile(t, dir, nil)
	_, _ = f.Write(line('y', 10))
	b1, _ := os.ReadFile(base + ".1")
	b2, _ := os.ReadFile(base + ".2")
	if string(b1) != string(line('x', 100)) || string(b2) != "crashed\n" {
		t.Fatalf(".1 = %q, .2 = %q", b1, b2)
	}
	if _, err := os.Stat(base + ".rotating"); err == nil {
		t.Fatal("temp file left behind")
	}
}
