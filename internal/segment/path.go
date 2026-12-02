package segment

import (
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// PathInfo is the metadata parsed from a segment file's path under storageDir
// (spec section 6.2 & 6.8).
type PathInfo struct {
	Camera   string
	Start    time.Time // UTC
	Fallback bool
	IsTemp   bool
}

var (
	cameraIDRE    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	winReservedRE = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9]|lpt[0-9])$`)
	segmentFileRE = regexp.MustCompile(`^(\d{8}T\d{6}Z)-([0-9a-f]{8})(-fb)?\.mp4(\.tmp)?$`)
)

// ParsePath validates fullPath against the segment path grammar relative to
// storageDir:
//
//	<storageDir>/<camera-id>/YYYY/MM/DD/HH/<YYYYMMDD>T<HHMMSS>Z-<8-hex>[-fb].mp4[.tmp]
//
// It returns the parsed PathInfo and true if fullPath strictly matches, or
// zero and false otherwise.
func ParsePath(storageDir, fullPath string) (PathInfo, bool) {
	rel, err := filepath.Rel(filepath.Clean(storageDir), filepath.Clean(fullPath))
	if err != nil {
		return PathInfo{}, false
	}
	slash := filepath.ToSlash(rel)
	if slash == "." || slash == ".." || strings.HasPrefix(slash, "../") || strings.HasPrefix(slash, "/") {
		return PathInfo{}, false
	}
	parts := strings.Split(slash, "/")
	if len(parts) != 6 {
		return PathInfo{}, false
	}
	camera, yyyy, mm, dd, hh, filename := parts[0], parts[1], parts[2], parts[3], parts[4], parts[5]
	if !cameraIDRE.MatchString(camera) || winReservedRE.MatchString(camera) {
		return PathInfo{}, false
	}
	m := segmentFileRE.FindStringSubmatch(filename)
	if m == nil {
		return PathInfo{}, false
	}
	start, err := time.Parse("20060102T150405Z", m[1])
	if err != nil {
		return PathInfo{}, false
	}
	start = start.UTC()
	if yyyy != start.Format("2006") || mm != start.Format("01") || dd != start.Format("02") || hh != start.Format("15") {
		return PathInfo{}, false
	}
	return PathInfo{
		Camera:   camera,
		Start:    start,
		Fallback: m[3] != "",
		IsTemp:   m[4] != "",
	}, true
}
