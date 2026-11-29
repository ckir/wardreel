// Package testclip makes short synthetic video clips for tests and inspects
// recorded files. It needs FFmpeg; tests that use it are skipped without it.
package testclip

import (
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ckir/wardreel/internal/media"
)

// Make writes a 4-second, 10 frames per second, 320x180 test pattern as an
// Annex-B file with a keyframe every second, no B-frames, and an access unit
// delimiter before every picture. It returns the file's path.
func Make(t *testing.T, codec media.Codec) string {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found; skipping")
	}
	out := filepath.Join(t.TempDir(), "clip.bin")
	args := []string{"-v", "error", "-y", "-f", "lavfi", "-i", "testsrc=d=4:r=10:s=320x180"}
	if codec == media.H265 {
		args = append(args, "-c:v", "libx265",
			"-x265-params", "keyint=10:min-keyint=10:bframes=0:log-level=error",
			"-pix_fmt", "yuv420p", "-bsf:v", "hevc_metadata=aud=insert", "-f", "hevc", out)
	} else {
		args = append(args, "-c:v", "libx264", "-g", "10", "-keyint_min", "10", "-bf", "0",
			"-pix_fmt", "yuv420p", "-bsf:v", "h264_metadata=aud=insert", "-f", "h264", out)
	}
	if b, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v\n%s", err, b)
	}
	return out
}

// PixelFormat returns the pixel format of the first video stream in a file.
// Cameras send 4:2:0 video, and browsers' hardware decoders accept little
// else, so the test clips must be yuv420p. FFmpeg's test pattern is RGB and
// is encoded as 4:4:4 or RGB unless told otherwise.
func PixelFormat(t *testing.T, path string) string {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=pix_fmt", "-of", "default=nw=1:nk=1", path).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// Probe returns the codec name and the number of decodable video frames in a file.
func Probe(t *testing.T, path string) (codec string, frames int) {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-count_frames",
		"-show_entries", "stream=codec_name,nb_read_frames", "-of", "default=nw=1", path).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe: %v\n%s", err, out)
	}
	for _, line := range strings.Split(strings.ReplaceAll(string(out), "\r", ""), "\n") {
		k, v, _ := strings.Cut(line, "=")
		switch k {
		case "codec_name":
			codec = v
		case "nb_read_frames":
			frames, _ = strconv.Atoi(v)
		}
	}
	return codec, frames
}
