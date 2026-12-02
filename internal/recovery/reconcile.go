package recovery

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/ckir/wardreel/internal/finalise"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/storage"
	"github.com/ckir/wardreel/internal/store"
)

// ReconcileSummary reports what Reconcile found and queued.
type ReconcileSummary struct {
	TempDeleted        int
	MissingRowsRemoved int
	UntrackedAdded     int
	RecoveryQueued     int
}

// ReindexReport reports the results of a synchronous full Reindex.
type ReindexReport struct {
	TempDeleted        int
	MissingRowsRemoved int
	Closed             int
	Unfinalised        int
	Damaged            int
	Deleted            int
	Mismatches         int
}

type discFile struct {
	path string
	info segment.PathInfo
	size int64
}

// Reconcile runs start-up / storage-return reconciliation against storageDir
// (spec sections 6.3 and 6.8). It verifies the storage marker first, deletes
// leftover matching .tmp files, removes DB rows whose files are missing on
// disc, inserts untracked disc files as open rows (creating disabled
// placeholder cameras if needed), marks all open/unfinalised/untracked paths on
// the recovery list, and hands them to q for background recovery.
func Reconcile(
	ctx context.Context,
	st *store.Store,
	storageDir, marker string,
	q *finalise.Queue,
	leases *finalise.LeaseManager,
	log *slog.Logger,
) (ReconcileSummary, error) {
	var summary ReconcileSummary
	if log == nil {
		log = slog.Default()
	}

	if err := storage.CheckMarker(storageDir, marker); err != nil {
		return summary, err
	}

	disc, tempDeleted, err := walkStorage(ctx, storageDir, log)
	if err != nil {
		return summary, err
	}
	summary.TempDeleted = tempDeleted

	rows, err := st.ListAllSegments()
	if err != nil {
		return summary, fmt.Errorf("recovery: list segments: %w", err)
	}

	existing := make(map[string]store.Segment, len(rows))
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		key := filepath.Clean(row.Path)
		if _, ok := disc[key]; !ok {
			if err := st.DeleteSegmentByPath(row.Path); err != nil {
				return summary, fmt.Errorf("recovery: delete missing segment row %q: %w", row.Path, err)
			}
			summary.MissingRowsRemoved++
			log.Info("removed segment row with missing file", "path", row.Path)
			continue
		}
		existing[key] = row
	}

	knownCams, err := loadKnownCameras(st)
	if err != nil {
		return summary, err
	}

	var recoveryPaths []string

	// Existing open or unfinalised rows: refresh size from disc and queue.
	for key, row := range existing {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		if row.State != segment.Open && row.State != segment.Unfinalised {
			continue
		}
		df := disc[key]
		if err := st.UpdateSegmentBytes(row.Path, df.size); err != nil {
			return summary, fmt.Errorf("recovery: update segment bytes %q: %w", row.Path, err)
		}
		recoveryPaths = append(recoveryPaths, row.Path)
	}

	// Untracked files on disc: insert as open rows so retention sees them immediately.
	for _, df := range sortedDiscFiles(disc) {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		if _, ok := existing[df.path]; ok {
			continue
		}
		if err := ensureCamera(st, knownCams, df.info.Camera, df.path, log); err != nil {
			return summary, err
		}
		if _, err := st.InsertSegment(store.Segment{
			CameraID:      df.info.Camera,
			Path:          df.path,
			Start:         df.info.Start,
			DurationKnown: false,
			Bytes:         df.size,
			State:         segment.Open,
			Fallback:      df.info.Fallback,
		}); err != nil {
			return summary, fmt.Errorf("recovery: insert untracked segment %q: %w", df.path, err)
		}
		summary.UntrackedAdded++
		recoveryPaths = append(recoveryPaths, df.path)
	}

	slices.Sort(recoveryPaths)

	if leases != nil {
		for _, p := range recoveryPaths {
			leases.MarkRecovery(p)
		}
	}
	if q != nil && len(recoveryPaths) > 0 {
		q.EnqueueRecovery(recoveryPaths)
	}

	summary.RecoveryQueued = len(recoveryPaths)
	return summary, nil
}

// Reindex synchronously rebuilds the segments table from disc for
// `wardreel reindex`, re-classifying every matching .mp4 file on disc
// (including files previously marked damaged or closed).
func Reindex(
	ctx context.Context,
	st *store.Store,
	storageDir, marker string,
	free segment.FreeSpace,
	log *slog.Logger,
) (ReindexReport, error) {
	var report ReindexReport
	if log == nil {
		log = slog.Default()
	}
	if free == nil {
		free = segment.DiskFree
	}

	if err := storage.CheckMarker(storageDir, marker); err != nil {
		return report, err
	}

	disc, tempDeleted, err := walkStorage(ctx, storageDir, log)
	if err != nil {
		return report, err
	}
	report.TempDeleted = tempDeleted

	rows, err := st.ListAllSegments()
	if err != nil {
		return report, fmt.Errorf("recovery: list segments: %w", err)
	}

	existing := make(map[string]store.Segment, len(rows))
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		key := filepath.Clean(row.Path)
		if _, ok := disc[key]; !ok {
			if err := st.DeleteSegmentByPath(row.Path); err != nil {
				return report, fmt.Errorf("recovery: delete missing segment row %q: %w", row.Path, err)
			}
			report.MissingRowsRemoved++
			log.Info("removed segment row with missing file", "path", row.Path)
			continue
		}
		existing[key] = row
	}

	knownCams, err := loadKnownCameras(st)
	if err != nil {
		return report, err
	}

	files := sortedDiscFiles(disc)
	for _, df := range files {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if err := ensureCamera(st, knownCams, df.info.Camera, df.path, log); err != nil {
			return report, err
		}
	}

	for _, df := range files {
		if err := ctx.Err(); err != nil {
			return report, err
		}

		dbPath := df.path
		if row, ok := existing[df.path]; ok {
			dbPath = row.Path
		} else {
			if _, err := st.InsertSegment(store.Segment{
				CameraID:      df.info.Camera,
				Path:          df.path,
				Start:         df.info.Start,
				DurationKnown: false,
				Bytes:         df.size,
				State:         segment.Open,
				Fallback:      df.info.Fallback,
			}); err != nil {
				return report, fmt.Errorf("recovery: insert segment %q: %w", df.path, err)
			}
		}

		c, err := segment.Classify(df.path)
		if err != nil {
			if serr := st.RecordFinaliseFailure(dbPath, df.size, true, time.Now().UTC(), finalise.DefaultRetryBase); serr != nil {
				return report, fmt.Errorf("recovery: record classify failure %q: %w", dbPath, serr)
			}
			report.Unfinalised++
			log.Warn("segment could not be read during reindex; left unfinalised", "path", df.path, "err", err)
			continue
		}

		if len(c.Mismatches) > 0 {
			report.Mismatches += len(c.Mismatches)
			log.Warn("picture keyframe flag mismatch", "path", df.path, "pictures", c.Mismatches)
		}

		outcome, rerr := segment.Repair(ctx, df.path, c, free)
		if rerr != nil {
			if errors.Is(rerr, context.Canceled) && ctx.Err() != nil {
				return report, ctx.Err()
			}
			if outcome == segment.Cut {
				log.Info("segment cut back to last complete fragment", "path", df.path, "rule", c.Rule, "bytes_removed", df.size-c.CutTo)
			}
			if serr := st.RecordFinaliseFailure(dbPath, statSizeOr(df.path, df.size), false, time.Now().UTC(), finalise.DefaultRetryBase); serr != nil {
				return report, fmt.Errorf("recovery: record repair failure %q: %w", dbPath, serr)
			}
			report.Unfinalised++
			log.Warn("segment could not be repaired during reindex", "path", df.path, "rule", c.Rule, "class", c.Class.String(), "err", rerr)
			continue
		}

		switch outcome {
		case segment.Deleted:
			if derr := st.DeleteSegmentByPath(dbPath); derr != nil {
				return report, fmt.Errorf("recovery: delete segment row %q: %w", dbPath, derr)
			}
			report.Deleted++
			log.Info("segment deleted during reindex", "path", df.path, "rule", c.Rule, "class", c.Class.String())
		case segment.Untouched:
			switch c.Class {
			case segment.ClassClosed:
				if serr := st.UpdateSegment(dbPath, segment.Closed, c.Duration, c.DurationKnown, df.size, false); serr != nil {
					return report, fmt.Errorf("recovery: update closed segment %q: %w", dbPath, serr)
				}
				report.Closed++
			case segment.ClassDamaged:
				if serr := st.UpdateSegment(dbPath, segment.Damaged, 0, false, df.size, false); serr != nil {
					return report, fmt.Errorf("recovery: update damaged segment %q: %w", dbPath, serr)
				}
				report.Damaged++
				log.Warn("segment marked damaged during reindex", "path", df.path, "rule", c.Rule, "reason", c.Reason)
			}
		case segment.Finalised:
			newSize := statSizeOr(df.path, df.size)
			if c.CutTo > 0 {
				log.Info("segment cut back to last complete fragment", "path", df.path, "rule", c.Rule, "bytes_removed", df.size-c.CutTo)
			}
			if serr := st.UpdateSegment(dbPath, segment.Closed, c.Duration, c.DurationKnown, newSize, false); serr != nil {
				return report, fmt.Errorf("recovery: update repaired segment %q: %w", dbPath, serr)
			}
			report.Closed++
		}
	}

	return report, nil
}

func walkStorage(ctx context.Context, storageDir string, log *slog.Logger) (map[string]discFile, int, error) {
	disc := make(map[string]discFile)
	tempDeleted := 0

	err := filepath.WalkDir(storageDir, func(path string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			return err
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}

		info, ok := segment.ParsePath(storageDir, path)
		if !ok {
			return nil
		}

		if info.IsTemp {
			if rerr := os.Remove(path); rerr != nil {
				if !errors.Is(rerr, os.ErrNotExist) {
					log.Warn("failed to remove leftover temp file", "path", path, "err", rerr)
				}
			} else {
				tempDeleted++
				log.Info("removed leftover temp file", "path", path)
			}
			return nil
		}

		fi, ierr := d.Info()
		if ierr != nil {
			return fmt.Errorf("recovery: stat %q: %w", path, ierr)
		}
		cleanPath := filepath.Clean(path)
		disc[cleanPath] = discFile{
			path: cleanPath,
			info: info,
			size: fi.Size(),
		}
		return nil
	})
	if err != nil {
		return nil, tempDeleted, fmt.Errorf("recovery: walk storage %q: %w", storageDir, err)
	}
	return disc, tempDeleted, nil
}

func loadKnownCameras(st *store.Store) (map[string]struct{}, error) {
	cams, _, err := st.ListCameras(true)
	if err != nil {
		return nil, fmt.Errorf("recovery: list cameras: %w", err)
	}
	known := make(map[string]struct{}, len(cams))
	for _, cam := range cams {
		known[cam.ID] = struct{}{}
	}
	return known, nil
}

func ensureCamera(st *store.Store, known map[string]struct{}, cameraID, path string, log *slog.Logger) error {
	if _, ok := known[cameraID]; ok {
		return nil
	}
	log.Warn("creating disabled placeholder camera for untracked segment", "camera", cameraID, "path", path)
	if err := st.CreatePlaceholderCamera(cameraID); err != nil {
		return fmt.Errorf("recovery: create placeholder camera %q: %w", cameraID, err)
	}
	known[cameraID] = struct{}{}
	return nil
}

func sortedDiscFiles(disc map[string]discFile) []discFile {
	files := make([]discFile, 0, len(disc))
	for _, df := range disc {
		files = append(files, df)
	}
	slices.SortFunc(files, func(a, b discFile) int {
		if a.path < b.path {
			return -1
		}
		if a.path > b.path {
			return 1
		}
		return 0
	})
	return files
}

func statSizeOr(path string, fallback int64) int64 {
	if st, err := os.Stat(path); err == nil {
		return st.Size()
	}
	return fallback
}
