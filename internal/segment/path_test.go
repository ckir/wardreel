package segment

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseSegmentPathValidAndInvalid(t *testing.T) {
	root := filepath.Join(t.TempDir(), "storage")
	wantTime := time.Date(2026, 11, 29, 14, 5, 10, 0, time.UTC)

	valid := []struct {
		name     string
		rel      []string
		camera   string
		fallback bool
		isTemp   bool
	}{
		{
			name:   "normal",
			rel:    []string{"cam1", "2026", "11", "29", "14", "20261129T140510Z-0123abcd.mp4"},
			camera: "cam1",
		},
		{
			name:     "fallback",
			rel:      []string{"front_door-1", "2026", "11", "29", "14", "20261129T140510Z-deadbeef-fb.mp4"},
			camera:   "front_door-1",
			fallback: true,
		},
		{
			name:   "temp",
			rel:    []string{"cam1", "2026", "11", "29", "14", "20261129T140510Z-0123abcd.mp4.tmp"},
			camera: "cam1",
			isTemp: true,
		},
		{
			name:     "fallback temp",
			rel:      []string{"cam1", "2026", "11", "29", "14", "20261129T140510Z-0123abcd-fb.mp4.tmp"},
			camera:   "cam1",
			fallback: true,
			isTemp:   true,
		},
		{
			name:   "64-char camera id",
			rel:    []string{strings.Repeat("a", 64), "2026", "11", "29", "14", "20261129T140510Z-00000000.mp4"},
			camera: strings.Repeat("a", 64),
		},
	}

	for _, tc := range valid {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			full := filepath.Join(append([]string{root}, tc.rel...)...)
			got, ok := ParsePath(root, full)
			if !ok {
				t.Fatalf("ParsePath(%q, %q) = false, want true", root, full)
			}
			if got.Camera != tc.camera {
				t.Errorf("Camera = %q, want %q", got.Camera, tc.camera)
			}
			if !got.Start.Equal(wantTime) || got.Start.Location() != time.UTC {
				t.Errorf("Start = %v (%v), want %v UTC", got.Start, got.Start.Location(), wantTime)
			}
			if got.Fallback != tc.fallback {
				t.Errorf("Fallback = %v, want %v", got.Fallback, tc.fallback)
			}
			if got.IsTemp != tc.isTemp {
				t.Errorf("IsTemp = %v, want %v", got.IsTemp, tc.isTemp)
			}
		})
	}

	invalid := []struct {
		name string
		full string
	}{
		{"uppercase hex", filepath.Join(root, "cam1", "2026", "11", "29", "14", "20261129T140510Z-0123ABCD.mp4")},
		{"7 hex digits", filepath.Join(root, "cam1", "2026", "11", "29", "14", "20261129T140510Z-0123abc.mp4")},
		{"9 hex digits", filepath.Join(root, "cam1", "2026", "11", "29", "14", "20261129T140510Z-0123abcde.mp4")},
		{"mismatched year", filepath.Join(root, "cam1", "2025", "11", "29", "14", "20261129T140510Z-0123abcd.mp4")},
		{"mismatched month", filepath.Join(root, "cam1", "2026", "10", "29", "14", "20261129T140510Z-0123abcd.mp4")},
		{"mismatched day", filepath.Join(root, "cam1", "2026", "11", "28", "14", "20261129T140510Z-0123abcd.mp4")},
		{"mismatched hour", filepath.Join(root, "cam1", "2026", "11", "29", "15", "20261129T140510Z-0123abcd.mp4")},
		{"too shallow", filepath.Join(root, "cam1", "2026", "11", "29", "20261129T140510Z-0123abcd.mp4")},
		{"too deep", filepath.Join(root, "cam1", "2026", "11", "29", "14", "extra", "20261129T140510Z-0123abcd.mp4")},
		{"non-mp4 extension", filepath.Join(root, "cam1", "2026", "11", "29", "14", "20261129T140510Z-0123abcd.mkv")},
		{"extra suffix", filepath.Join(root, "cam1", "2026", "11", "29", "14", "20261129T140510Z-0123abcd.mp4.bak")},
		{"outside storageDir", filepath.Join(filepath.Dir(root), "other", "cam1", "2026", "11", "29", "14", "20261129T140510Z-0123abcd.mp4")},
		{"storageDir itself", root},
		{"windows device con", filepath.Join(root, "con", "2026", "11", "29", "14", "20261129T140510Z-0123abcd.mp4")},
		{"windows device CON", filepath.Join(root, "CON", "2026", "11", "29", "14", "20261129T140510Z-0123abcd.mp4")},
		{"windows device prn", filepath.Join(root, "prn", "2026", "11", "29", "14", "20261129T140510Z-0123abcd.mp4")},
		{"windows device aux", filepath.Join(root, "aux", "2026", "11", "29", "14", "20261129T140510Z-0123abcd.mp4")},
		{"windows device nul", filepath.Join(root, "nul", "2026", "11", "29", "14", "20261129T140510Z-0123abcd.mp4")},
		{"windows device com1", filepath.Join(root, "com1", "2026", "11", "29", "14", "20261129T140510Z-0123abcd.mp4")},
		{"windows device LPT9", filepath.Join(root, "LPT9", "2026", "11", "29", "14", "20261129T140510Z-0123abcd.mp4")},
		{"camera too long", filepath.Join(root, strings.Repeat("a", 65), "2026", "11", "29", "14", "20261129T140510Z-0123abcd.mp4")},
		{"camera invalid char", filepath.Join(root, "cam.1", "2026", "11", "29", "14", "20261129T140510Z-0123abcd.mp4")},
		{"invalid calendar date", filepath.Join(root, "cam1", "2026", "02", "30", "14", "20260230T140510Z-0123abcd.mp4")},
	}

	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			if got, ok := ParsePath(root, tc.full); ok {
				t.Fatalf("ParsePath(%q, %q) = (%+v, true), want false", root, tc.full, got)
			}
		})
	}
}
