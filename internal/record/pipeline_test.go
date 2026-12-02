package record

import (
	"context"
	"io"
	"log/slog"
	"os/exec"
	"strconv"
	"strings"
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

// checkBFrames records a camera that sends B-frames and reads the finished
// files with FFmpeg, which is the judge of what they hold, not our own writer.
func checkBFrames(t *testing.T, codec media.Codec) {
	clip := testclip.MakeCoded(t, codec, testclip.CodedOptions{Seconds: 6, FPS: 10, GOP: 10, BFrames: 2})
	pts := make([]int64, len(clip.Times))
	for i, x := range clip.Times {
		pts[i] = x.PTS
	}
	srv, err := rtsptest.StartWith(rtsptest.Options{
		Addr: "127.0.0.1:0", Path: clip.Path, Codec: codec, FPS: 10, PTS: pts,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	add, get := collectSegments()
	closed := func() (out []segment.Info) {
		for _, i := range get() {
			if i.State == segment.Closed {
				out = append(out, i)
			}
		}
		return out
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{
			URL: srv.URL(), Dir: t.TempDir(), Camera: "cam1", SegmentLen: 2 * time.Second,
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)), OnSegment: add,
		})
	}()
	waitFor(t, 30*time.Second, "two closed files", func() bool { return len(closed()) >= 2 })
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}

	for n, i := range closed() {
		c, err := segment.Classify(i.Path)
		if err != nil || c.Class != segment.ClassClosed {
			t.Errorf("file %d: Classify = %+v, %v; want ClassClosed", n, c, err)
		}
		nums := testclip.Numbers(t, i.Path)
		first := testclip.FirstInDecodeOrder(t, i.Path)
		if len(nums) == 0 {
			t.Errorf("file %d holds no pictures", n)
			continue
		}
		// The clip is numbered from 0 and the test camera plays it in a loop, so
		// a file may begin on any number and the numbers return to 0 after the
		// clip's last picture. What the file must do is keep every picture, in
		// order, once.
		loop := len(clip.Times)
		for k, got := range nums {
			if got != (nums[0]+k)%loop {
				head := nums
				if len(head) > 20 {
					head = head[:20]
				}
				t.Errorf("file %d: picture %d carries number %d, want %d (first in decode order %d); first numbers %v",
					n, k, got, (nums[0]+k)%loop, first, head)
				break
			}
		}
		if nums[0] != first {
			t.Errorf("file %d: first picture shown is %d but first in decode order is %d", n, nums[0], first)
		}
		out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
			"-show_entries", "packet=pts,dts,duration", "-of", "csv=p=0", i.Path).Output()
		if err != nil {
			t.Fatalf("ffprobe: %v", err)
		}
		reordered := false
		for _, line := range strings.Split(strings.ReplaceAll(string(out), "\r", ""), "\n") {
			fields := strings.Split(strings.TrimRight(strings.TrimSpace(line), ","), ",")
			if len(fields) < 3 {
				continue
			}
			pv, e1 := strconv.ParseInt(fields[0], 10, 64)
			dv, e2 := strconv.ParseInt(fields[1], 10, 64)
			dur, e3 := strconv.ParseInt(fields[2], 10, 64)
			if e1 == nil && e2 == nil && pv != dv {
				reordered = true
			}
			if e3 == nil && dur > 0 && dur <= 90 {
				t.Errorf("file %d: packet has squeezed decode duration %d ticks (pts=%d dts=%d)", n, dur, pv, dv)
			}
		}
		if !reordered {
			t.Errorf("file %d: every packet has pts == dts; the B-frame order was not kept", n)
		}
		// With B-frames the first picture is shown a little after it is
		// decoded; the edit list makes the presentation start with it, at 0
		// (spec section 6.8). Without one, players start at the offset or show
		// nothing for the first moment.
		out, err = exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-read_intervals", "%+#1",
			"-show_entries", "frame=pts_time", "-of", "csv=p=0", i.Path).Output()
		if err != nil {
			t.Fatalf("ffprobe: %v", err)
		}
		// ffprobe may end the line with a comma for fields it has no value for.
		if got := strings.TrimRight(strings.TrimSpace(strings.ReplaceAll(string(out), "\r", "")), ","); got != "0.000000" {
			t.Errorf("file %d: first picture presented at %q, want 0.000000", n, got)
		}
	}
}

func TestBFramesReachTheFinishedFile(t *testing.T) {
	t.Run("h264", func(t *testing.T) { checkBFrames(t, media.H264) })
	t.Run("h265", func(t *testing.T) { checkBFrames(t, media.H265) })
}
