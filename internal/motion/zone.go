// Package motion implements polygon zone masks and background-differencing
// motion detection.
package motion

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/ckir/wardreel/internal/store"
)

// Point is a normalized [0..1] 2D coordinate in frame space.
type Point struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// CompiledZone holds a zone name and the precomputed flat pixel indices
// (y*width + x) belonging to it for a given frame resolution.
type CompiledZone struct {
	Name   string
	Pixels []int
}

func validCoord(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

// ParsePolygon parses a polygon from JSON in either [[x, y], ...] format or
// fallback [{"x": ..., "y": ...}, ...] format.
func ParsePolygon(pointsJSON string) ([]Point, error) {
	var pairs [][]*float64
	if err := json.Unmarshal([]byte(pointsJSON), &pairs); err == nil {
		if len(pairs) < 3 {
			return nil, fmt.Errorf("motion: polygon has %d vertices, want at least 3", len(pairs))
		}
		pts := make([]Point, len(pairs))
		for i, pair := range pairs {
			if len(pair) != 2 {
				return nil, fmt.Errorf("motion: vertex %d has %d coordinates, want 2", i, len(pair))
			}
			if pair[0] == nil || pair[1] == nil {
				return nil, fmt.Errorf("motion: vertex %d missing x or y coordinate", i)
			}
			if !validCoord(*pair[0]) || !validCoord(*pair[1]) {
				return nil, fmt.Errorf("motion: vertex %d has non-finite coordinate", i)
			}
			pts[i] = Point{X: *pair[0], Y: *pair[1]}
		}
		return pts, nil
	}

	var objs []struct {
		X *float64 `json:"x"`
		Y *float64 `json:"y"`
	}
	if err := json.Unmarshal([]byte(pointsJSON), &objs); err != nil {
		return nil, fmt.Errorf("motion: invalid polygon JSON: %w", err)
	}
	if len(objs) < 3 {
		return nil, fmt.Errorf("motion: polygon has %d vertices, want at least 3", len(objs))
	}
	pts := make([]Point, len(objs))
	for i, o := range objs {
		if o.X == nil || o.Y == nil {
			return nil, fmt.Errorf("motion: vertex %d missing x or y coordinate", i)
		}
		if !validCoord(*o.X) || !validCoord(*o.Y) {
			return nil, fmt.Errorf("motion: vertex %d has non-finite coordinate", i)
		}
		pts[i] = Point{X: *o.X, Y: *o.Y}
	}
	return pts, nil
}

// PointInPolygon reports whether (px, py) lies inside poly using ray casting.
func PointInPolygon(px, py float64, poly []Point) bool {
	if len(poly) < 3 {
		return false
	}
	inside := false
	j := len(poly) - 1
	for i := 0; i < len(poly); i++ {
		xi, yi := poly[i].X, poly[i].Y
		xj, yj := poly[j].X, poly[j].Y
		if (yi > py) != (yj > py) {
			xIntersect := (xj-xi)*(py-yi)/(yj-yi) + xi
			if px < xIntersect {
				inside = !inside
			}
		}
		j = i
	}
	return inside
}

type parsedIncludeZone struct {
	name string
	poly []Point
}

func validateAndParseZones(zones []store.Zone) ([]parsedIncludeZone, [][]Point, error) {
	var includes []parsedIncludeZone
	var excludes [][]Point
	seenInclude := make(map[string]struct{})
	for _, z := range zones {
		switch z.Mode {
		case "include", "exclude":
		default:
			return nil, nil, fmt.Errorf("motion: zone %q has invalid mode %q", z.Name, z.Mode)
		}
		poly, err := ParsePolygon(z.PointsJSON)
		if err != nil {
			return nil, nil, fmt.Errorf("motion: zone %q: %w", z.Name, err)
		}
		if z.Mode == "include" {
			if strings.TrimSpace(z.Name) == "" {
				return nil, nil, errors.New("motion: include zone name must not be empty")
			}
			if _, dup := seenInclude[z.Name]; dup {
				return nil, nil, fmt.Errorf("motion: duplicate include zone name %q", z.Name)
			}
			seenInclude[z.Name] = struct{}{}
			includes = append(includes, parsedIncludeZone{name: z.Name, poly: poly})
		} else {
			excludes = append(excludes, poly)
		}
	}
	return includes, excludes, nil
}

// CompileZones rasterizes include/exclude polygon zones into pixel index lists
// for a width x height frame. If no include zones exist, a synthetic "all"
// zone covering all non-excluded pixels is returned.
func CompileZones(width, height int, zones []store.Zone) ([]CompiledZone, error) {
	if width <= 0 || height <= 0 || width > math.MaxInt/height {
		return nil, errors.New("motion: invalid frame dimensions")
	}
	includes, excludes, err := validateAndParseZones(zones)
	if err != nil {
		return nil, err
	}

	total := width * height
	excluded := make([]bool, total)
	if len(excludes) > 0 {
		for y := 0; y < height; y++ {
			py := (float64(y) + 0.5) / float64(height)
			rowBase := y * width
			for x := 0; x < width; x++ {
				px := (float64(x) + 0.5) / float64(width)
				for _, poly := range excludes {
					if PointInPolygon(px, py, poly) {
						excluded[rowBase+x] = true
						break
					}
				}
			}
		}
	}

	if len(includes) == 0 {
		pixels := make([]int, 0, total)
		for idx := 0; idx < total; idx++ {
			if !excluded[idx] {
				pixels = append(pixels, idx)
			}
		}
		return []CompiledZone{{Name: "all", Pixels: pixels}}, nil
	}

	compiled := make([]CompiledZone, 0, len(includes))
	for _, inc := range includes {
		var pixels []int
		for y := 0; y < height; y++ {
			py := (float64(y) + 0.5) / float64(height)
			rowBase := y * width
			for x := 0; x < width; x++ {
				idx := rowBase + x
				if excluded[idx] {
					continue
				}
				px := (float64(x) + 0.5) / float64(width)
				if PointInPolygon(px, py, inc.poly) {
					pixels = append(pixels, idx)
				}
			}
		}
		compiled = append(compiled, CompiledZone{Name: inc.name, Pixels: pixels})
	}
	return compiled, nil
}
