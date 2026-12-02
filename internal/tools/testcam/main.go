// Command testcam plays a clip as an RTSP camera, for trying wardreel by
// hand without real hardware. It is not part of the product.
//
//	go run ./internal/tools/testcam <clip> <h264|h265>
//
// The clip is an Annex-B file, or an MP4. An Annex-B file carries no
// presentation times, so it is played as if every picture were shown when it
// is decoded, which is wrong for a clip with B-frames. From an MP4 the
// presentation time of every picture is taken and sent, as a camera does.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/rtsptest"
)

const usage = "usage: testcam <clip.h264|clip.hevc|clip.mp4> <h264|h265>"

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	codec := media.H264
	switch os.Args[2] {
	case "h264":
	case "h265":
		codec = media.H265
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	o := rtsptest.Options{Addr: "127.0.0.1:8554", Path: os.Args[1], Codec: codec, FPS: 10}
	if strings.EqualFold(filepath.Ext(os.Args[1]), ".mp4") {
		dir, err := os.MkdirTemp("", "testcam")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer os.RemoveAll(dir)
		if o.Path, o.PTS, err = fromMP4(os.Args[1], dir, codec); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	srv, err := rtsptest.StartWith(o)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer srv.Close()
	fmt.Println("camera running at", srv.URL(), "- press Ctrl+C to stop")
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt)
	<-stop
}

// fromMP4 cuts the Annex-B stream out of an MP4, with an access unit
// delimiter before every picture, and reads every picture's presentation
// time, in the file's (decode) order.
func fromMP4(clip, dir string, codec media.Codec) (string, []int64, error) {
	bsf, format := "h264_mp4toannexb,h264_metadata=aud=insert", "h264"
	if codec == media.H265 {
		bsf, format = "hevc_mp4toannexb,hevc_metadata=aud=insert", "hevc"
	}
	out := filepath.Join(dir, "clip."+format)
	if b, err := exec.Command("ffmpeg", "-v", "error", "-y", "-i", clip, "-map", "0:v:0", "-c", "copy",
		"-bsf:v", bsf, "-f", format, out).CombinedOutput(); err != nil {
		return "", nil, fmt.Errorf("ffmpeg: %v\n%s", err, b)
	}
	b, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "packet=pts", "-of", "csv=p=0", clip).Output()
	if err != nil {
		return "", nil, fmt.Errorf("ffprobe: %v", err)
	}
	pts, err := parsePTS(string(b))
	return out, pts, err
}

// parsePTS reads ffprobe's list of packet presentation times, one per line.
// ffprobe may end a line with a comma for a field it has no value for.
func parsePTS(s string) ([]int64, error) {
	var out []int64
	for _, line := range strings.Split(strings.ReplaceAll(s, "\r", ""), "\n") {
		line = strings.TrimRight(strings.TrimSpace(line), ",")
		if line == "" {
			continue
		}
		v, err := strconv.ParseInt(line, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("ffprobe line %q is not a presentation time", line)
		}
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("ffprobe listed no packets")
	}
	return out, nil
}
