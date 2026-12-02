package testclip

import (
	"bytes"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ckir/wardreel/internal/media"
)

// AUTime is the presentation and decode time of one access unit, in 90 kHz ticks.
type AUTime struct{ PTS, DTS int64 }

// Coded is a clip whose pictures carry their own number, so a test can tell
// which pictures a recording holds and in what order.
type Coded struct {
	Path  string   // Annex-B file, an access unit delimiter before every picture; numbered from 0
	MP4   string   // the MP4 the Annex-B file was cut from, as FFmpeg wrote it
	Times []AUTime // one per access unit, in decode order, as ffprobe lists the MP4's packets
}

// CodedOptions describe the clip. A zero field takes its default.
type CodedOptions struct {
	Seconds, FPS, Width, Height, GOP, BFrames int // defaults 4 s, 10 fps, 320x180, GOP 10, no B-frames
}

// codeStrip draws the picture number into the top ninth of every picture:
// 16 equal cells, the first always white, the last always black, and cells 1
// to 14 holding bits 0 to 13 of the number, lowest first, white for 1.
const codeStrip = `format=gray,geq=lum='if(eq(X\,0)\,255\,if(eq(X\,15)\,0\,255*mod(floor(N/pow(2\,X-1))\,2)))'`

// MakeCoded encodes a numbered clip. B-frames are only possible if the clip is
// encoded straight to MP4: a raw Annex-B stream carries no presentation times,
// so muxing it afterwards would give every picture a presentation time equal
// to its decode time and lose the B-frame order. The Annex-B file is then cut
// from the MP4, and its access units are in the same order as the MP4's packets.
func MakeCoded(t *testing.T, codec media.Codec, o CodedOptions) Coded {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not found; skipping")
		}
	}
	def := func(v *int, d int) {
		if *v == 0 {
			*v = d
		}
	}
	def(&o.Seconds, 4)
	def(&o.FPS, 10)
	def(&o.Width, 320)
	def(&o.Height, 180)
	def(&o.GOP, 10)

	dir := t.TempDir()
	mp4 := filepath.Join(dir, "clip.mp4")
	bin := filepath.Join(dir, "clip.bin")
	graph := fmt.Sprintf("[1]%s,scale=%d:%d:flags=neighbor[s];[0][s]overlay=0:0,format=yuv420p",
		codeStrip, o.Width, o.Height/9)
	args := []string{"-v", "error", "-y",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=d=%d:r=%d:s=%dx%d", o.Seconds, o.FPS, o.Width, o.Height),
		"-f", "lavfi", "-i", fmt.Sprintf("color=c=black:s=16x1:r=%d:d=%d", o.FPS, o.Seconds),
		"-filter_complex", graph}
	annexB := "h264_mp4toannexb,h264_metadata=aud=insert"
	format := "h264"
	if codec == media.H265 {
		args = append(args, "-c:v", "libx265", "-x265-params",
			fmt.Sprintf("keyint=%d:min-keyint=%d:bframes=%d:scenecut=0:log-level=error", o.GOP, o.GOP, o.BFrames))
		annexB = "hevc_mp4toannexb,hevc_metadata=aud=insert"
		format = "hevc"
	} else {
		args = append(args, "-c:v", "libx264", "-g", strconv.Itoa(o.GOP), "-keyint_min", strconv.Itoa(o.GOP),
			"-bf", strconv.Itoa(o.BFrames), "-x264-params", "scenecut=0")
	}
	args = append(args, "-pix_fmt", "yuv420p", "-video_track_timescale", "90000", mp4)
	run(t, "ffmpeg", args...)
	run(t, "ffmpeg", "-v", "error", "-y", "-i", mp4, "-c", "copy", "-bsf:v", annexB, "-f", format, bin)

	out := run(t, "ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "packet=pts,dts", "-of", "csv=p=0", mp4)
	var times []AUTime
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r", ""), "\n") {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		p, d, ok := strings.Cut(line, ",")
		pts, err1 := strconv.ParseInt(p, 10, 64)
		dts, err2 := strconv.ParseInt(strings.TrimRight(d, ","), 10, 64)
		if !ok || err1 != nil || err2 != nil {
			t.Fatalf("ffprobe packet line %q is not pts,dts", line)
		}
		times = append(times, AUTime{PTS: pts, DTS: dts})
	}
	return Coded{Path: bin, MP4: mp4, Times: times}
}

// Numbers returns the number drawn on every picture of a file, in display
// order. A picture whose strip cannot be read is -1. FFmpeg is told to pass
// pictures through unchanged: its default constant-rate output duplicates and
// drops pictures around a gap in the timestamps, which would hide the very
// gaps a test looks for.
func Numbers(t *testing.T, path string) []int {
	t.Helper()
	return readNumbers(t, path, false)
}

// FirstInDecodeOrder returns the number on the first picture a decoder
// outputs for the file, ignoring the MP4 edit list that normally hides the
// pictures a B-frame delay puts before time zero.
func FirstInDecodeOrder(t *testing.T, path string) int {
	t.Helper()
	n := readNumbers(t, path, true)
	if len(n) != 1 {
		t.Fatalf("first picture of %s: got %d pictures", path, len(n))
	}
	return n[0]
}

func readNumbers(t *testing.T, path string, first bool) []int {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found; skipping")
	}
	var args []string
	args = append(args, "-v", "error")
	if first {
		args = append(args, "-ignore_editlist", "1")
	}
	args = append(args, "-i", path, "-fps_mode", "passthrough")
	if first {
		args = append(args, "-frames:v", "1")
	}
	args = append(args, "-vf", "crop=iw:ih/9:0:0,scale=16:1:flags=area,format=gray", "-f", "rawvideo", "-")
	raw := run(t, "ffmpeg", args...)
	var nums []int
	for off := 0; off+16 <= len(raw); off += 16 {
		row := raw[off : off+16]
		n := -1
		if row[0] > 128 && row[15] < 128 {
			n = 0
			for i := 1; i <= 14; i++ {
				if row[i] > 128 {
					n |= 1 << (i - 1)
				}
			}
		}
		nums = append(nums, n)
	}
	return nums
}

// run executes a tool and returns its standard output, failing the test with
// its error output if it does not succeed.
func run(t *testing.T, name string, args ...string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s: %v\n%s", name, err, stderr.String())
	}
	return stdout.String()
}
