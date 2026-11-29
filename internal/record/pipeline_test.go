package record

import (
	"context"
	"io"
	"log/slog"
	"os/exec"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/rtsptest"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/testclip"
)

// recordFor runs the whole pipeline against a test camera for d and returns the files written.
func recordFor(t *testing.T, codec media.Codec, d time.Duration) []segment.Info {
	t.Helper()
	clip := testclip.Make(t, codec)
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found; skipping")
	}
	srv, err := rtsptest.Start(clip, codec, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	add, get := collectSegments()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	began := time.Now()
	err = Run(ctx, Options{
		URL: srv.URL(), Dir: t.TempDir(), Camera: "cam1", SegmentLen: 3 * time.Second,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), OnSegment: add,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	infos := get()
	for _, i := range infos {
		// A file is dated by when its first picture arrived, which is during the run.
		if i.Start.Before(began.Add(-time.Second)) || i.Start.After(time.Now()) {
			t.Errorf("%s is dated %s, outside the run", i.Path, i.Start)
		}
	}
	return infos
}

func checkRecording(t *testing.T, codec media.Codec, wantCodec string) {
	// 10 seconds leaves room for a slow connection and still closes two full files.
	infos := recordFor(t, codec, 10*time.Second)
	if len(infos) < 3 {
		t.Fatalf("files = %d, want at least 3 in 10 s with a 3 s limit", len(infos))
	}
	for n, i := range infos {
		got, frames := testclip.Probe(t, i.Path)
		t.Logf("%s: %s, %d frames, %s, %d bytes", i.Path, got, frames, i.Duration, i.Bytes)
		if got != wantCodec {
			t.Errorf("file %d: codec = %q, want %q", n, got, wantCodec)
		}
		if i.Damaged {
			t.Errorf("file %d is reported damaged", n)
		}
		if n == len(infos)-1 {
			// The last file is cut off by the shutdown and may be short.
			if frames < 1 {
				t.Errorf("last file has no frames")
			}
			continue
		}
		// The clip has a keyframe every second and the camera's clock is the
		// test server's counter, so every full file is exactly 3 s and 30
		// frames however slowly this machine runs.
		if i.Duration != 3*time.Second {
			t.Errorf("file %d lasts %s, want 3s", n, i.Duration)
		}
		if frames != 30 {
			t.Errorf("file %d has %d frames, want 30", n, frames)
		}
	}
}

func TestRecordsH264(t *testing.T) { checkRecording(t, media.H264, "h264") }
func TestRecordsH265(t *testing.T) { checkRecording(t, media.H265, "hevc") }
