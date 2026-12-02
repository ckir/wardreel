// Command wardreel is an open network video recorder.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/ckir/wardreel/internal/lock"
	"github.com/ckir/wardreel/internal/record"
	"github.com/ckir/wardreel/internal/recovery"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/storage"
	"github.com/ckir/wardreel/internal/store"
)

const usage = `usage: wardreel record --url <rtsp address> --out <folder> [options]
       wardreel reindex --data <folder> [--new-database --storage <folder>]
       wardreel reset-admin --data <folder>

Commands:
  record       Records one camera to fragmented MP4 files until interrupted.
    --camera <name>     camera name, used as a folder name (default "camera")
    --segment <length>  length of each file (default 1m0s)
    --udp               use UDP instead of TCP for the stream

  reindex      Rebuilds the segment index from recordings on disc.
    --data <folder>     data folder containing wardreel.db (required)
    --new-database      move existing database aside and build a fresh one
    --storage <folder>  recordings folder to adopt (requires --new-database)

  reset-admin  Clears the administrator password and all active sessions.
    --data <folder>     data folder containing wardreel.db (required)
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stderr))
}

// options reads the command line. ok is false when it is not a usable record
// command; the usage text has then been printed.
func options(args []string, stderr io.Writer) (o record.Options, ok bool) {
	if len(args) == 0 || args[0] != "record" {
		fmt.Fprint(stderr, usage)
		return o, false
	}
	fs := flag.NewFlagSet("record", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	url := fs.String("url", "", "")
	out := fs.String("out", "", "")
	camera := fs.String("camera", "camera", "")
	seg := fs.Duration("segment", time.Minute, "")
	udp := fs.Bool("udp", false, "")
	if err := fs.Parse(args[1:]); err != nil {
		return o, false
	}
	if *url == "" || *out == "" || fs.NArg() != 0 {
		fmt.Fprint(stderr, usage)
		return o, false
	}
	return record.Options{URL: *url, UDP: *udp, Dir: *out, Camera: *camera, SegmentLen: *seg}, true
}

// report logs a segment file once its state is settled: closed (an ordinary
// MP4), unfinalised, left open at shutdown, or damaged.
func report(log *slog.Logger, camera string, i segment.Info) {
	if i.Damaged {
		log.Error("segment closed with errors; it may be incomplete", "camera", camera, "path", i.Path,
			"state", i.State, "duration", i.Duration, "bytes", i.Bytes, "err", i.Err)
		return
	}
	log.Info("segment closed", "camera", camera, "path", i.Path, "state", i.State, "duration", i.Duration, "bytes", i.Bytes)
}

// run is main without the process-wide parts, so it can be tested.
func run(ctx context.Context, args []string, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "record":
		return runRecord(ctx, args, stderr)
	case "reindex":
		return runReindex(ctx, args[1:], stderr)
	case "reset-admin":
		return runResetAdmin(args[1:], stderr)
	default:
		fmt.Fprint(stderr, usage)
		return 2
	}
}

func runRecord(ctx context.Context, args []string, stderr io.Writer) int {
	o, ok := options(args, stderr)
	if !ok {
		return 2
	}
	log := slog.New(slog.NewTextHandler(stderr, nil))
	o.Log = log
	o.OnSegment = func(i segment.Info) { report(log, o.Camera, i) }
	if err := record.Run(ctx, o); err != nil {
		fmt.Fprintln(stderr, "wardreel:", err)
		return 1
	}
	return 0
}

func runReindex(ctx context.Context, args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("reindex", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	data := fs.String("data", "", "")
	newDB := fs.Bool("new-database", false, "")
	storageDir := fs.String("storage", "", "")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *data == "" || fs.NArg() != 0 || (*newDB && *storageDir == "") || (!*newDB && *storageDir != "") {
		fmt.Fprint(stderr, usage)
		return 2
	}

	dbPath := filepath.Join(*data, "wardreel.db")
	if !*newDB {
		if _, err := os.Stat(dbPath); err != nil {
			fmt.Fprintln(stderr, "wardreel:", err)
			return 1
		}
	}

	lk, err := lock.Acquire(*data)
	if err != nil {
		fmt.Fprintln(stderr, "wardreel:", err)
		return 1
	}
	defer lk.Release()

	log := slog.New(slog.NewTextHandler(stderr, nil))

	var (
		st            *store.Store
		targetStorage string
		marker        string
	)
	if *newDB {
		absStorage, err := filepath.Abs(*storageDir)
		if err != nil {
			fmt.Fprintln(stderr, "wardreel:", err)
			return 1
		}
		marker, err = storage.ReadMarker(absStorage)
		if err != nil {
			fmt.Fprintln(stderr, "wardreel:", err)
			return 1
		}
		if err := backupDatabaseFiles(dbPath); err != nil {
			fmt.Fprintln(stderr, "wardreel:", err)
			return 1
		}
		st, err = store.Open(dbPath)
		if err != nil {
			fmt.Fprintln(stderr, "wardreel:", err)
			return 1
		}
		defer st.Close()
		if err := st.SetStorage(absStorage, marker); err != nil {
			fmt.Fprintln(stderr, "wardreel:", err)
			return 1
		}
		targetStorage = absStorage
	} else {
		st, err = store.Open(dbPath)
		if err != nil {
			fmt.Fprintln(stderr, "wardreel:", err)
			return 1
		}
		defer st.Close()
		settings, err := st.GetSettings()
		if err != nil {
			fmt.Fprintln(stderr, "wardreel:", err)
			return 1
		}
		if settings.StorageDir == "" || settings.StorageMarker == "" {
			fmt.Fprintln(stderr, "wardreel: storage folder is not configured in database")
			return 1
		}
		targetStorage = settings.StorageDir
		marker = settings.StorageMarker
	}

	rep, err := recovery.Reindex(ctx, st, targetStorage, marker, segment.DiskFree, log)
	if err != nil {
		fmt.Fprintln(stderr, "wardreel:", err)
		return 1
	}

	log.Info("reindex complete",
		"closed", rep.Closed,
		"unfinalised", rep.Unfinalised,
		"damaged", rep.Damaged,
		"deleted", rep.Deleted,
		"temp_deleted", rep.TempDeleted,
		"missing_rows_removed", rep.MissingRowsRemoved,
		"mismatches", rep.Mismatches,
	)
	return 0
}

func backupDatabaseFiles(dbPath string) error {
	suffixes := []string{"", "-wal", "-shm"}
	base := dbPath + ".bak-" + time.Now().UTC().Format("20060102T150405Z")
	backupBase := base
	for n := 1; backupPrefixExists(backupBase, suffixes); n++ {
		backupBase = fmt.Sprintf("%s-%d", base, n)
	}

	type movedFile struct {
		src string
		dst string
	}
	var moved []movedFile
	for _, suffix := range suffixes {
		src := dbPath + suffix
		dst := backupBase + suffix
		if err := os.Rename(src, dst); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			for i := len(moved) - 1; i >= 0; i-- {
				_ = os.Rename(moved[i].dst, moved[i].src)
			}
			return fmt.Errorf("move %s aside: %w", src, err)
		}
		moved = append(moved, movedFile{src: src, dst: dst})
	}
	return nil
}

func backupPrefixExists(prefix string, suffixes []string) bool {
	for _, suffix := range suffixes {
		if _, err := os.Stat(prefix + suffix); err == nil || !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return false
}

func runResetAdmin(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("reset-admin", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	data := fs.String("data", "", "")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *data == "" || fs.NArg() != 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}

	dbPath := filepath.Join(*data, "wardreel.db")
	if _, err := os.Stat(dbPath); err != nil {
		fmt.Fprintln(stderr, "wardreel:", err)
		return 1
	}

	lk, err := lock.Acquire(*data)
	if err != nil {
		fmt.Fprintln(stderr, "wardreel:", err)
		return 1
	}
	defer lk.Release()

	st, err := store.Open(dbPath)
	if err != nil {
		fmt.Fprintln(stderr, "wardreel:", err)
		return 1
	}
	defer st.Close()

	if err := st.ResetAdmin(); err != nil {
		fmt.Fprintln(stderr, "wardreel:", err)
		return 1
	}

	log := slog.New(slog.NewTextHandler(stderr, nil))
	log.Info("administrator password and sessions cleared")
	return 0
}
