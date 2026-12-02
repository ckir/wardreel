package record

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/rtsptest"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/testclip"
)

func probeStreams(t *testing.T, path string) []string {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error",
		"-show_entries", "stream=codec_name", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	var codecs []string
	for _, line := range strings.Split(strings.ReplaceAll(string(out), "\r", ""), "\n") {
		c := strings.TrimRight(strings.TrimSpace(line), ",")
		if c != "" {
			codecs = append(codecs, c)
		}
	}
	return codecs
}

func checkAudioRecording(t *testing.T, ac media.AudioCodec, wantAudio string) {
	t.Helper()
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found; skipping")
	}
	clip := testclip.Make(t, media.H264)
	srv, err := rtsptest.StartWith(rtsptest.Options{
		Path:       clip,
		Codec:      media.H264,
		FPS:        10,
		AudioCodec: ac,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	add, get := collectSegments()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = Run(ctx, Options{
		URL:        srv.URL(),
		Dir:        t.TempDir(),
		Camera:     "cam1",
		SegmentLen: 2 * time.Second,
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		OnSegment:  add,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	infos := get()
	if len(infos) == 0 {
		t.Fatal("no segments recorded")
	}
	for n, i := range infos {
		if i.State != segment.Closed || i.Damaged {
			t.Errorf("file %d: state %v, damaged %v; want closed", n, i.State, i.Damaged)
		}
		c, err := segment.Classify(i.Path)
		if err != nil || c.Class != segment.ClassClosed {
			t.Errorf("file %d: Classify = %+v, %v; want ClassClosed", n, c, err)
		}
		codecs := probeStreams(t, i.Path)
		if len(codecs) != 2 || codecs[0] != "h264" || codecs[1] != wantAudio {
			t.Errorf("file %d: streams = %v, want [h264 %s]", n, codecs, wantAudio)
		}
	}
}

func TestRecordsVideoWithAACAudio(t *testing.T) {
	checkAudioRecording(t, media.AAC, "aac")
}

func TestRecordsVideoWithOpusAudio(t *testing.T) {
	checkAudioRecording(t, media.Opus, "opus")
}

// G.711 cannot be stored unmodified in fMP4 (decision 0002): video is recorded
// normally and the skipped audio is reported in the log.
func TestRecordsVideoAndReportsSkippedG711Audio(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not found; skipping")
	}
	clip := testclip.Make(t, media.H264)
	srv, err := rtsptest.StartWith(rtsptest.Options{
		Path:      clip,
		Codec:     media.H264,
		FPS:       10,
		AudioG711: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	var logBuf bytes.Buffer
	var logMu sync.Mutex
	lw := &lockedWriter{w: &logBuf, mu: &logMu}

	add, get := collectSegments()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	err = Run(ctx, Options{
		URL:        srv.URL(),
		Dir:        t.TempDir(),
		Camera:     "cam1",
		SegmentLen: 2 * time.Second,
		Log:        slog.New(slog.NewTextHandler(lw, nil)),
		OnSegment:  add,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	infos := get()
	if len(infos) == 0 {
		t.Fatal("no segments recorded")
	}
	for n, i := range infos {
		if i.State != segment.Closed || i.Damaged {
			t.Errorf("file %d: state %v, damaged %v; want closed", n, i.State, i.Damaged)
		}
		codecs := probeStreams(t, i.Path)
		if len(codecs) != 1 || codecs[0] != "h264" {
			t.Errorf("file %d: streams = %v, want [h264]", n, codecs)
		}
	}
	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	if !strings.Contains(logs, "audio not recorded: G.711") {
		t.Errorf("expected 'audio not recorded: G.711' in log, got:\n%s", logs)
	}
}
