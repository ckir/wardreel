package framesource

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
)

var (
	reH264Decoder = regexp.MustCompile(`(?m)^\s*V\S*\s+h264(?:\s|$)`)
	reH265Decoder = regexp.MustCompile(`(?m)^\s*V\S*\s+hevc(?:\s|$)`)
)

// FFmpegInfo describes the probed FFmpeg binary and its decoder capabilities.
type FFmpegInfo struct {
	Path    string
	Version string
	HasH264 bool
	HasH265 bool
}

// ProbeFFmpeg locates FFmpeg (using explicitPath directly if non-empty, or
// searching PATH otherwise) and runs it to read its version and check for H.264
// and H.265 video decoders.
func ProbeFFmpeg(ctx context.Context, explicitPath string) (FFmpegInfo, error) {
	path := explicitPath
	if path == "" {
		var err error
		path, err = exec.LookPath("ffmpeg")
		if err != nil {
			return FFmpegInfo{}, fmt.Errorf("ffmpeg not found in PATH: %w", err)
		}
	}

	verOut, err := exec.CommandContext(ctx, path, "-version").Output()
	if err != nil {
		return FFmpegInfo{}, fmt.Errorf("probe ffmpeg version (%s): %w", path, err)
	}
	version := firstLine(string(verOut))

	decOut, err := exec.CommandContext(ctx, path, "-hide_banner", "-decoders").Output()
	if err != nil {
		return FFmpegInfo{}, fmt.Errorf("probe ffmpeg decoders (%s): %w", path, err)
	}

	hasH264, hasH265 := parseFFmpegDecoders(decOut)
	return FFmpegInfo{
		Path:    path,
		Version: version,
		HasH264: hasH264,
		HasH265: hasH265,
	}, nil
}

func parseFFmpegDecoders(out []byte) (hasH264, hasH265 bool) {
	return reH264Decoder.Match(out), reH265Decoder.Match(out)
}

func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			return line
		}
	}
	return ""
}
