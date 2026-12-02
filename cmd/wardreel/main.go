// Command wardreel is an open network video recorder.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ckir/wardreel/internal/record"
	"github.com/ckir/wardreel/internal/segment"
)

const usage = `usage: wardreel record --url <rtsp address> --out <folder> [options]

Records one camera to fragmented MP4 files until interrupted.

options:
  --camera <name>     camera name, used as a folder name (default "camera")
  --segment <length>  length of each file (default 1m0s)
  --udp               use UDP instead of TCP for the stream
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
	o, ok := options(args, stderr)
	if !ok {
		return 2
	}
	log := slog.New(slog.NewTextHandler(stderr, nil))
	o.Log = log
	o.OnSegment = func(i segment.Info) { report(log, o.Camera, i) }
	err := record.Run(ctx, o)
	if err != nil {
		fmt.Fprintln(stderr, "wardreel:", err)
		return 1
	}
	return 0
}
