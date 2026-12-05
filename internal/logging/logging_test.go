package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/parser"
	"go/token"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/store"
)

func TestParseLevelAndName(t *testing.T) {
	cases := map[string]slog.Level{
		"debug": slog.LevelDebug, "INFO": slog.LevelInfo, "warn": slog.LevelWarn,
		"Warning": slog.LevelWarn, "error": slog.LevelError,
	}
	for in, want := range cases {
		got, err := ParseLevel(in)
		if err != nil || got != want {
			t.Fatalf("ParseLevel(%q) = %v, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "trace", "fatal"} {
		if _, err := ParseLevel(bad); err == nil {
			t.Fatalf("ParseLevel(%q) accepted", bad)
		}
	}
	for l, want := range map[slog.Level]string{slog.LevelDebug: "debug", slog.LevelInfo: "info", slog.LevelWarn: "warn", slog.LevelError: "error"} {
		if LevelName(l) != want {
			t.Fatalf("LevelName(%v) = %q", l, LevelName(l))
		}
	}
}

func TestParseFormat(t *testing.T) {
	for _, ok := range []string{"text", "json"} {
		if _, err := ParseFormat(ok); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ParseFormat("xml"); err == nil {
		t.Fatal("xml accepted")
	}
	if _, err := New(Config{Format: "xml", Stderr: &bytes.Buffer{}}); err == nil {
		t.Fatal("New accepted xml")
	}
}

func TestNewFileIsJSONStderrIsText(t *testing.T) {
	dir := t.TempDir()
	var stderr bytes.Buffer
	l, err := New(Config{Format: FormatText, Level: slog.LevelInfo, Dir: dir, Stderr: &stderr})
	if err != nil {
		t.Fatal(err)
	}
	l.Logger.With(KeyComponent, "main").Info("hello", "k", "v")
	l.Logger.Debug("hidden")
	_ = l.Close(context.Background())

	if !strings.Contains(stderr.String(), "component=main") || strings.Contains(stderr.String(), "hidden") {
		t.Fatalf("stderr: %q", stderr.String())
	}
	var buf bytes.Buffer
	buf.WriteString(readFile(t, dir))
	got := lines(t, &buf)
	if len(got) != 1 || got[0]["msg"] != "hello" || got[0][KeyComponent] != "main" {
		t.Fatalf("file: %v", got)
	}
	if l.FilePath() == "" || l.FileError() != "" {
		t.Fatalf("path=%q err=%q", l.FilePath(), l.FileError())
	}
}

func TestNewJSONStderr(t *testing.T) {
	var stderr bytes.Buffer
	l, _ := New(Config{Format: FormatJSON, Level: slog.LevelInfo, Stderr: &stderr})
	l.Logger.Info("hi")
	_ = l.Close(context.Background())
	if got := lines(t, &stderr); len(got) != 1 || got[0]["msg"] != "hi" {
		t.Fatalf("got %v", got)
	}
	if l.FilePath() != "" {
		t.Fatal("file sink enabled with empty Dir")
	}
}

func TestConsoleSkipsLevelRingAndFile(t *testing.T) {
	dir := t.TempDir()
	var stderr bytes.Buffer
	l, err := New(Config{Format: FormatJSON, Level: slog.LevelError, Dir: dir, Stderr: &stderr})
	if err != nil {
		t.Fatal(err)
	}
	l.Logger.Error("kept")
	l.Console.With(KeyComponent, "main").Info("console only", "code", "c0ffee")
	_ = l.Close(context.Background())

	got := lines(t, &stderr)
	if len(got) != 2 || got[1]["msg"] != "console only" || got[1][KeyComponent] != "main" || got[1]["level"] != "INFO" {
		t.Fatalf("stderr: %v", got)
	}
	if f := readFile(t, dir); strings.Contains(f, "c0ffee") || !strings.Contains(f, "kept") {
		t.Fatalf("file: %q", f)
	}
	entries, _, _ := l.Ring.Query(Query{MinLevel: slog.LevelDebug})
	for _, e := range entries {
		if e.Msg == "console only" {
			t.Fatal("console line reached the ring")
		}
	}
}

func TestNewLevelChangeReachesAllSinks(t *testing.T) {
	dir := t.TempDir()
	var stderr bytes.Buffer
	l, _ := New(Config{Format: FormatText, Level: slog.LevelInfo, Dir: dir, Stderr: &stderr})
	l.Level.Set(slog.LevelDebug)
	l.Logger.Debug("dbg")
	_ = l.Close(context.Background())
	if !strings.Contains(stderr.String(), "dbg") || !strings.Contains(readFile(t, dir), "dbg") {
		t.Fatal("debug line missing from a sink")
	}
	if e, _, _ := l.Ring.Query(Query{MinLevel: slog.LevelDebug}); len(e) != 1 {
		t.Fatalf("ring: %+v", e)
	}
}

func TestNewUnopenableFileIsReported(t *testing.T) {
	old := openFile
	openFile = func(string, bool) (fileHandle, int64, error) { return nil, 0, errors.New("access denied") }
	t.Cleanup(func() { openFile = old })
	var stderr bytes.Buffer
	l, err := New(Config{Format: FormatText, Level: slog.LevelInfo, Dir: t.TempDir(), Stderr: &stderr})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close(context.Background())
	if l.FileError() != "access denied" {
		t.Fatalf("FileError = %q", l.FileError())
	}
	e, _, _ := l.Ring.Query(Query{MinLevel: slog.LevelError})
	if len(e) != 1 || e[0].Msg != "log file unavailable" || e[0].Component != "logging" {
		t.Fatalf("ring: %+v", e)
	}
}

func TestNewReportsDrops(t *testing.T) {
	old := DropReportEvery
	DropReportEvery = 20 * time.Millisecond
	t.Cleanup(func() { DropReportEvery = old })
	bw := &blockingWriter{release: make(chan struct{})}
	l, _ := New(Config{Format: FormatText, Level: slog.LevelInfo, Stderr: bw})
	for i := 0; i < QueueLen+100; i++ {
		l.Logger.Info("flood")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		e, _, _ := l.Ring.Query(Query{MinLevel: slog.LevelWarn})
		if len(e) > 0 {
			if e[0].Msg != "log lines dropped" || e[0].Attrs["sink"] != "stderr" {
				t.Fatalf("got %+v", e[0])
			}
			close(bw.release)
			_ = l.Close(context.Background())
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(bw.release)
	t.Fatal("no drop report")
}

func TestRedactionCoversEverySink(t *testing.T) {
	dir := t.TempDir()
	var stderr bytes.Buffer
	secrets := &store.SecretRegistry{}
	secrets.Set([]string{"hunter2"})
	l, err := New(Config{Format: FormatJSON, Level: slog.LevelDebug, Dir: dir, Stderr: &stderr,
		Redact: func(h slog.Handler) slog.Handler { return store.NewRedactHandler(h, secrets) }})
	if err != nil {
		t.Fatal(err)
	}
	l.Logger.WithGroup("g").Info("msg hunter2",
		"attr", "x hunter2",
		"err", errors.New("boom hunter2"),
		"url", "rtsp://admin:pw@cam/stream",
	)
	if err := l.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	file := readFile(t, dir)
	entries, _, _ := l.Ring.Query(Query{})
	ringJSON, _ := json.Marshal(entries)
	for name, out := range map[string]string{"stderr": stderr.String(), "file": file, "ring": string(ringJSON)} {
		if strings.Contains(out, "hunter2") || strings.Contains(out, "admin:pw") {
			t.Errorf("%s leaked a secret: %s", name, out)
		}
		if !strings.Contains(out, "***") {
			t.Errorf("%s shows no redaction marker: %s", name, out)
		}
	}
}

// TestPackageImportsStandardLibraryOnly pins the dependency rule: importing
// store would link SQLite into every package that tags its logger.
func TestPackageImportsStandardLibraryOnly(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		af, err := parser.ParseFile(fset, f, src, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range af.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			if strings.Contains(path, ".") {
				t.Errorf("%s imports %s; internal/logging must use the standard library only", f, path)
			}
		}
	}
}
