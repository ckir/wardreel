// Command testcam plays an Annex-B clip as an RTSP camera, for trying
// wardreel by hand without real hardware. It is not part of the product.
//
//	go run ./internal/tools/testcam <clip> <h264|h265>
package main

import (
	"fmt"
	"os"
	"os/signal"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/rtsptest"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: testcam <clip> <h264|h265>")
		os.Exit(2)
	}
	codec := media.H264
	switch os.Args[2] {
	case "h264":
	case "h265":
		codec = media.H265
	default:
		fmt.Fprintln(os.Stderr, "usage: testcam <clip> <h264|h265>")
		os.Exit(2)
	}
	srv, err := rtsptest.StartOn("127.0.0.1:8554", os.Args[1], codec, 10)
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
