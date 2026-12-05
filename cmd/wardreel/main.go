// Command wardreel is an open network video recorder.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ckir/wardreel/internal/api"
	"github.com/ckir/wardreel/internal/auth"
	"github.com/ckir/wardreel/internal/live"
	"github.com/ckir/wardreel/internal/lock"
	"github.com/ckir/wardreel/internal/logging"
	"github.com/ckir/wardreel/internal/manager"
	"github.com/ckir/wardreel/internal/recovery"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/storage"
	"github.com/ckir/wardreel/internal/store"
	"github.com/ckir/wardreel/internal/webui"
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

const usage = `usage: wardreel [serve] --data <folder> [--listen <addr>] [--ffmpeg <path>]
                       [--log-format text|json] [--log-level debug|info|warn|error]
       wardreel reindex --data <folder> [--new-database --storage <folder>]
       wardreel reset-admin --data <folder>
       wardreel version

Commands:
  serve        Starts the wardreel server, recorder, and web UI (default).
    --data <folder>     data folder for wardreel.db and lock file (required)
    --listen <addr>     HTTP listen address (default "0.0.0.0:8710")
    --ffmpeg <path>     path to ffmpeg executable (optional)
    --log-format <f>    stderr log format: text or json (default "text");
                        <data>/logs/wardreel.log is always JSON
    --log-level <l>     debug, info, warn or error; overrides the level saved
                        from the web UI (default: the saved level, else info)

  reindex      Rebuilds the segment index from recordings on disc.
    --data <folder>     data folder containing wardreel.db (required)
    --new-database      move existing database aside and build a fresh one
    --storage <folder>  recordings folder to adopt (requires --new-database)

  reset-admin  Clears the administrator password and all active sessions.
    --data <folder>     data folder containing wardreel.db (required)

  version      Prints build version information.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(runWithOutput(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

// run is main without the process-wide parts, so it can be tested.
func run(ctx context.Context, args []string, stderr io.Writer) int {
	return runWithOutput(ctx, args, stderr, stderr)
}

func runWithOutput(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "version", "-version", "--version":
		if len(args) != 1 {
			fmt.Fprint(stderr, usage)
			return 2
		}
		fmt.Fprintf(stdout, "wardreel %s (%s, %s)\n", version, commit, date)
		return 0
	}
	if strings.HasPrefix(args[0], "-") {
		return runServe(ctx, args, stderr)
	}
	switch args[0] {
	case "serve":
		return runServe(ctx, args[1:], stderr)
	case "reindex":
		return runReindex(ctx, args[1:], stderr)
	case "reset-admin":
		return runResetAdmin(args[1:], stderr)
	default:
		fmt.Fprint(stderr, usage)
		return 2
	}
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func runServe(ctx context.Context, args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	data := fs.String("data", "", "")
	listen := fs.String("listen", "0.0.0.0:8710", "")
	ffmpeg := fs.String("ffmpeg", "", "")
	logFormatFlag := fs.String("log-format", "text", "")
	logLevelFlag := fs.String("log-level", "info", "")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *data == "" || *listen == "" || fs.NArg() != 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	logFormat, err := logging.ParseFormat(*logFormatFlag)
	if err != nil {
		fmt.Fprintln(stderr, "wardreel:", err)
		fmt.Fprint(stderr, usage)
		return 2
	}
	flagLevel, err := logging.ParseLevel(*logLevelFlag)
	if err != nil {
		fmt.Fprintln(stderr, "wardreel:", err)
		fmt.Fprint(stderr, usage)
		return 2
	}
	levelFlagSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "log-level" {
			levelFlagSet = true
		}
	})

	out := &syncWriter{w: stderr}

	lk, err := lock.Acquire(*data)
	if err != nil {
		fmt.Fprintln(out, "wardreel:", err)
		return 1
	}
	defer lk.Release()

	st, err := store.Open(filepath.Join(*data, "wardreel.db"))
	if err != nil {
		fmt.Fprintln(out, "wardreel:", err)
		return 1
	}
	defer st.Close()

	authSvc, err := auth.NewService(st, auth.Options{})
	if err != nil {
		fmt.Fprintln(out, "wardreel:", err)
		return 1
	}

	settings, err := st.GetSettings()
	if err != nil {
		fmt.Fprintln(out, "wardreel:", err)
		return 1
	}
	level, levelSource := resolveLogLevel(levelFlagSet, flagLevel, settings.LogLevel)
	// Startup lines are Info; run at no stricter than Info until listening.
	secrets := &store.SecretRegistry{}
	logs, err := logging.New(logging.Config{
		Format: logFormat,
		Level:  min(level, slog.LevelInfo),
		Dir:    filepath.Join(*data, "logs"),
		Stderr: out,
		Redact: func(h slog.Handler) slog.Handler {
			return store.NewRedactHandler(h, secrets)
		},
	})
	if err != nil {
		fmt.Fprintln(out, "wardreel:", err)
		return 1
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = logs.Close(ctx)
	}()
	log := logs.Logger.With(logging.KeyComponent, "main")
	log.Info("logging started",
		"log_level", logging.LevelName(level),
		"level_source", levelSource,
		"format", string(logFormat),
		"file", logs.FilePath(),
	)

	mgr, err := manager.New(manager.Options{
		Store:      st,
		Log:        logs.Logger,
		Secrets:    secrets,
		DataDir:    *data,
		FFmpegPath: *ffmpeg,
	})
	if err != nil {
		fmt.Fprintln(out, "wardreel:", err)
		return 1
	}

	liveSvc := live.NewService(live.Options{
		BufferLookup: mgr.MainBuffer,
		Log:          logs.Logger,
	})
	mgr.SetOnCameraStopped(liveSvc.DisconnectCamera)

	apiSrv, err := api.NewServer(api.Options{
		Store:   st,
		Auth:    authSvc,
		Manager: mgr,
		Live:    liveSvc,
		UI:      webui.Handler(),
		Log:     logs.Logger,
		Logging: logs,
		Version: version,
	})
	if err != nil {
		liveSvc.Close()
		fmt.Fprintln(out, "wardreel:", err)
		return 1
	}

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		apiSrv.Close()
		liveSvc.Close()
		fmt.Fprintln(out, "wardreel:", err)
		return 1
	}

	if err := mgr.Start(ctx); err != nil {
		_ = ln.Close()
		apiSrv.Close()
		liveSvc.Close()
		fmt.Fprintln(out, "wardreel:", err)
		return 1
	}

	httpServer := &http.Server{
		Handler:           apiSrv,
		ErrorLog:          slog.NewLogLogger(logs.Logger.With(logging.KeyComponent, "api").Handler(), slog.LevelError),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      0,
	}

	if code := authSvc.SetupCode(); code != "" {
		// Console only: the code is a credential, so it stays out of the log
		// file and the web UI's log view, and shows whatever the level.
		logs.Console.With(logging.KeyComponent, "main").Info("First-run setup required. One-time setup code: " + code)
	}
	log.Info("wardreel listening", "addr", ln.Addr().String())
	logs.Level.Set(level)

	serveErrCh := make(chan error, 1)
	go func() {
		err := httpServer.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErrCh <- err
	}()

	var serveErr error
	var serveDone bool
	select {
	case <-ctx.Done():
	case serveErr = <-serveErrCh:
		serveDone = true
	}

	apiSrv.Close()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	err = httpServer.Shutdown(shutdownCtx)
	cancel()
	if err != nil {
		log.Error("http shutdown failed", "err", err)
		_ = httpServer.Close()
	}
	if !serveDone {
		serveErr = <-serveErrCh
	}

	liveSvc.Close()
	mgr.Stop()

	if serveErr != nil {
		log.Error("http server failed", "err", serveErr)
		return 1
	}
	return 0
}

// resolveLogLevel picks the startup level: an explicit --log-level, else the
// level saved from the web UI, else the flag default (info).
func resolveLogLevel(flagSet bool, flagLevel slog.Level, saved string) (slog.Level, string) {
	if flagSet {
		return flagLevel, "flag"
	}
	if saved != "" {
		if lvl, err := logging.ParseLevel(saved); err == nil {
			return lvl, "settings"
		}
	}
	return flagLevel, "default"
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
