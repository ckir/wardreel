package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/rtsptest"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/testclip"
)

func TestUsageErrors(t *testing.T) {
	cases := map[string][]string{
		"no arguments":    {},
		"unknown command": {"serve"},
		"no address":      {"record", "--out", "x"},
		"no folder":       {"record", "--url", "rtsp://h/s"},
		"stray argument":  {"record", "--url", "rtsp://h/s", "--out", "x", "extra"},
		"unknown flag":    {"record", "--nope"},
	}
	for name, args := range cases {
		var stderr bytes.Buffer
		if code := run(context.Background(), args, &stderr); code != 2 {
			t.Errorf("%s: exit code %d, want 2", name, code)
		}
		if !strings.Contains(stderr.String(), "usage: wardreel record") {
			t.Errorf("%s: usage not printed", name)
		}
	}
}

func TestBadCameraNameFails(t *testing.T) {
	var stderr bytes.Buffer
	code := run(context.Background(), []string{"record", "--url", "rtsp://h/s", "--out", t.TempDir(), "--camera", "../x"}, &stderr)
	if code != 1 {
		t.Fatalf("exit code %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "camera name") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

// Being told to stop is not a failure: the command exits with 0 even when the
// camera was never reached.
func TestStopRequestExitsCleanly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	var stderr bytes.Buffer
	code := run(ctx, []string{"record", "--url", "rtsp://127.0.0.1:1/none", "--out", t.TempDir()}, &stderr)
	if code != 0 {
		t.Fatalf("exit code %d, want 0; stderr: %s", code, stderr.String())
	}
}

func TestOptionsComeFromTheCommandLine(t *testing.T) {
	var stderr bytes.Buffer
	o, ok := options([]string{"record", "--url", "rtsp://h/s", "--out", "d", "--camera", "yard", "--segment", "90s", "--udp"}, &stderr)
	if !ok {
		t.Fatalf("not accepted: %s", stderr.String())
	}
	if o.URL != "rtsp://h/s" || o.Dir != "d" || o.Camera != "yard" || o.SegmentLen != 90*time.Second || !o.UDP {
		t.Fatalf("options = %+v", o)
	}
	o, ok = options([]string{"record", "--url", "rtsp://h/s", "--out", "d"}, &stderr)
	if !ok || o.Camera != "camera" || o.SegmentLen != time.Minute || o.UDP {
		t.Fatalf("defaults = %+v", o)
	}
}

func TestReportSaysWhatHappenedToASegment(t *testing.T) {
	var out bytes.Buffer
	log := slog.New(slog.NewTextHandler(&out, nil))
	report(log, "yard", segment.Info{Path: "a.mp4", State: segment.Closed, Duration: 5 * time.Second, Bytes: 1234})
	good := out.String()
	for _, want := range []string{"level=INFO", "segment closed", "camera=yard", "path=a.mp4", "state=closed", "duration=5s", "bytes=1234"} {
		if !strings.Contains(good, want) {
			t.Errorf("good segment: %q not in %s", want, good)
		}
	}
	out.Reset()
	report(log, "yard", segment.Info{Path: "b.mp4", State: segment.Damaged, Duration: 3 * time.Second, Bytes: 99, Damaged: true, Err: errors.New("disc gone")})
	bad := out.String()
	for _, want := range []string{"level=ERROR", "camera=yard", "path=b.mp4", "state=damaged", "duration=3s", "bytes=99", "disc gone"} {
		if !strings.Contains(bad, want) {
			t.Errorf("damaged segment: %q not in %s", want, bad)
		}
	}
}

// The command tells the operator about every file it closes.
func TestRecordingLogsItsClosedSegments(t *testing.T) {
	clip := testclip.Make(t, media.H264)
	srv, err := rtsptest.Start(clip, media.H264, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var stderr bytes.Buffer
	code := run(ctx, []string{"record", "--url", srv.URL(), "--out", t.TempDir(), "--camera", "yard"}, &stderr)
	if code != 0 {
		t.Fatalf("exit code %d; stderr: %s", code, stderr.String())
	}
	// The file open at the stop is finalised within the shutdown limit.
	if got := stderr.String(); !strings.Contains(got, "segment closed") || !strings.Contains(got, "camera=yard") ||
		!strings.Contains(got, ".mp4") || !strings.Contains(got, "state=closed") {
		t.Fatalf("no finalised segment in the log: %s", got)
	}
}
