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

// run is main without the process-wide parts, so it can be tested.
func run(ctx context.Context, args []string, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "record" {
		fmt.Fprint(stderr, usage)
		return 2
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
		return 2
	}
	if *url == "" || *out == "" || fs.NArg() != 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}

	log := slog.New(slog.NewTextHandler(stderr, nil))
	err := record.Run(ctx, record.Options{
		URL: *url, UDP: *udp, Dir: *out, Camera: *camera, SegmentLen: *seg, Log: log,
		OnSegment: func(i segment.Info) {
			if i.Damaged {
				log.Error("segment closed with errors; it may end in a broken fragment", "camera", *camera, "path", i.Path)
				return
			}
			log.Info("segment closed", "camera", *camera, "path", i.Path, "duration", i.Duration, "bytes", i.Bytes)
		},
	})
	if err != nil {
		fmt.Fprintln(stderr, "wardreel:", err)
		return 1
	}
	return 0
}
