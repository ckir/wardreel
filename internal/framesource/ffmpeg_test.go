package framesource

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/ringbuf"
	"github.com/ckir/wardreel/internal/testclip"
)

func ffmpegHelperEnv(mode string, extra ...string) []string {
	base := os.Environ()
	env := make([]string, 0, len(base)+len(extra)+1)
	for _, kv := range base {
		if strings.HasPrefix(kv, "WARDREEL_FFMPEG_HELPER=") ||
			strings.HasPrefix(kv, "WARDREEL_HELPER_") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "WARDREEL_FFMPEG_HELPER="+mode)
	env = append(env, extra...)
	return env
}

// TestFFmpegHelperProcess is invoked as a stand-in child process by the tests
// in this file; it returns immediately when WARDREEL_FFMPEG_HELPER is unset.
func TestFFmpegHelperProcess(t *testing.T) {
	mode := os.Getenv("WARDREEL_FFMPEG_HELPER")
	if mode == "" {
		return
	}

	w, _ := strconv.Atoi(os.Getenv("WARDREEL_HELPER_W"))
	if w <= 0 {
		w = DefaultWidth
	}
	h, _ := strconv.Atoi(os.Getenv("WARDREEL_HELPER_H"))
	if h <= 0 {
		h = DefaultHeight
	}

	switch mode {
	case "sleep":
		// Never reads stdin and never writes stdout; simulates a hung reader/writer.
		time.Sleep(60 * time.Second)
	case "drain_hang":
		// Drains stdin continuously so writes never block, but never emits Y4M frames.
		_, _ = io.Copy(io.Discard, os.Stdin)
		time.Sleep(60 * time.Second)
	case "crash_now":
		os.Exit(2)
	case "y4m_echo":
		runY4MEchoHelper(w, h)
	case "y4m_gated_trace":
		runY4MGatedTraceHelper(w, h)
	case "y4m_burst_then_crash":
		runY4MBurstThenCrashHelper(w, h)
	case "y4m_stream":
		runY4MStreamHelper(w, h)
	case "y4m_bad_header":
		_, _ = os.Stdout.WriteString("NOT_A_Y4M_HEADER\n")
		time.Sleep(60 * time.Second)
	case "snapshot_ok":
		runSnapshotOKHelper()
	default:
		os.Exit(3)
	}
	os.Exit(0)
}

func writeY4MHeader(w, h int) error {
	_, err := fmt.Fprintf(os.Stdout, "YUV4MPEG2 W%d H%d F25:1 Ip C420\n", w, h)
	return err
}

func writeY4MFrame(w, h int, luma byte) error {
	if _, err := os.Stdout.WriteString("FRAME\n"); err != nil {
		return err
	}
	ySize := w * h
	cSize := 2 * ((w + 1) / 2) * ((h + 1) / 2)
	buf := make([]byte, ySize+cSize)
	for i := 0; i < ySize; i++ {
		buf[i] = luma
	}
	_, err := os.Stdout.Write(buf)
	return err
}

func runY4MEchoHelper(w, h int) {
	if err := writeY4MHeader(w, h); err != nil {
		os.Exit(4)
	}
	buf := make([]byte, 32*1024)
	var count byte
	for {
		n, err := os.Stdin.Read(buf)
		if n > 0 {
			count++
			if werr := writeY4MFrame(w, h, count); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func runY4MGatedTraceHelper(w, h int) {
	unblockPath := os.Getenv("WARDREEL_HELPER_UNBLOCK")
	tracePath := os.Getenv("WARDREEL_HELPER_TRACE")
	markerPath := os.Getenv("WARDREEL_HELPER_MARKER_PATH")
	markerSeqVal, markerSeqErr := strconv.ParseUint(os.Getenv("WARDREEL_HELPER_MARKER_SEQ"), 10, 32)
	wantMarker := markerPath != "" && markerSeqErr == nil

	for unblockPath != "" {
		if _, err := os.Stat(unblockPath); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	var raw []byte
	buf := make([]byte, 32*1024)
	markerWritten := false
	for {
		n, err := os.Stdin.Read(buf)
		if n > 0 {
			raw = append(raw, buf[:n]...)
			if wantMarker && !markerWritten {
				for _, nalu := range splitAnnexBNALUs(raw) {
					if len(nalu) >= 5 && (nalu[0] == 0x65 || nalu[0] == 0x41) &&
						binary.BigEndian.Uint32(nalu[1:5]) == uint32(markerSeqVal) {
						if werr := os.WriteFile(markerPath, []byte("ok"), 0o600); werr != nil {
							os.Exit(8)
						}
						markerWritten = true
						break
					}
				}
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			os.Exit(5)
		}
	}
	if tracePath != "" {
		if werr := os.WriteFile(tracePath, raw, 0o600); werr != nil {
			os.Exit(6)
		}
	}
	if err := writeY4MHeader(w, h); err != nil {
		os.Exit(7)
	}
	_ = writeY4MFrame(w, h, 42)
}

func runY4MBurstThenCrashHelper(w, h int) {
	go func() { _, _ = io.Copy(io.Discard, os.Stdin) }()
	if err := writeY4MHeader(w, h); err != nil {
		os.Exit(4)
	}
	durMs, _ := strconv.Atoi(os.Getenv("WARDREEL_HELPER_DUR_MS"))
	deadline := time.Now().Add(time.Duration(durMs) * time.Millisecond)
	var i byte
	for time.Now().Before(deadline) {
		i++
		if err := writeY4MFrame(w, h, i); err != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	os.Exit(1)
}

func runY4MStreamHelper(w, h int) {
	eofCh := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		close(eofCh)
	}()
	if err := writeY4MHeader(w, h); err != nil {
		os.Exit(4)
	}
	var i byte
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		i++
		if err := writeY4MFrame(w, h, i); err != nil {
			return
		}
		select {
		case <-eofCh:
			return
		case <-ticker.C:
		}
	}
}

func runSnapshotOKHelper() {
	delayMs, _ := strconv.Atoi(os.Getenv("WARDREEL_HELPER_DELAY_MS"))
	tag := os.Getenv("WARDREEL_HELPER_TAG")
	_, _ = io.Copy(io.Discard, os.Stdin)
	if delayMs > 0 {
		time.Sleep(time.Duration(delayMs) * time.Millisecond)
	}
	// Minimal JPEG-like header/trailer plus tag so callers verify content & isolation.
	out := append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, []byte(tag)...)
	out = append(out, 0xFF, 0xD9)
	_, _ = os.Stdout.Write(out)
}

func helperCmd(mode string, extra ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestFFmpegHelperProcess$")
	cmd.Env = ffmpegHelperEnv(mode, extra...)
	return cmd
}

func testH264Params(tag byte) media.Params {
	return media.Params{
		Codec: media.H264,
		SPS:   []byte{0x67, 0x42, 0x00, tag},
		PPS:   []byte{0x68, 0xCE, 0x3C, tag},
	}
}

func testH265Params(tag byte) media.Params {
	return media.Params{
		Codec: media.H265,
		VPS:   []byte{0x40, 0x01, 0x0C, tag},
		SPS:   []byte{0x42, 0x01, 0x01, tag},
		PPS:   []byte{0x44, 0x01, 0xC1, tag},
	}
}

func makeTaggedUnit(arrival time.Duration, keyframe bool, seq uint32, size int) media.Unit {
	if size < 8 {
		size = 8
	}
	nalu := make([]byte, size)
	if keyframe {
		nalu[0] = 0x65 // H.264 IDR
	} else {
		nalu[0] = 0x41 // H.264 non-IDR
	}
	binary.BigEndian.PutUint32(nalu[1:5], seq)
	return media.Unit{
		Arrival:  arrival,
		PTS:      int64(seq) * 9000,
		DTS:      int64(seq) * 9000,
		NALUs:    [][]byte{nalu},
		Keyframe: keyframe,
	}
}

func splitAnnexBNALUs(raw []byte) [][]byte {
	var out [][]byte
	start := -1
	for i := 0; i+2 < len(raw); i++ {
		if raw[i] != 0 || raw[i+1] != 0 || raw[i+2] != 1 {
			continue
		}
		if start >= 0 {
			end := i
			for end > start && raw[end-1] == 0 {
				end--
			}
			out = append(out, raw[start:end])
		}
		start = i + 3
		i += 2
	}
	if start >= 0 && start < len(raw) {
		out = append(out, raw[start:])
	}
	return out
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for: %s", timeout, desc)
}

func TestFFmpegSourceBoundedQueueAndIsolation(t *testing.T) {
	dir := t.TempDir()
	unblockPath := filepath.Join(dir, "unblock")
	tracePath := filepath.Join(dir, "stdin.bin")
	markerPath := filepath.Join(dir, "seq14.seen")

	buf := ringbuf.New(10*time.Second, 32<<20)
	params := testH264Params(0x11)
	buf.SetParams(params)

	var childCount atomic.Int32
	src, err := NewFFmpegSource(FFmpegOptions{
		Buffer:         buf,
		DataDir:        dir,
		QueueSpan:      time.Second,
		WatchdogPeriod: 15 * time.Second,
		CommandBuilder: func(_ media.Codec, w, h int) *exec.Cmd {
			if childCount.Add(1) == 1 {
				return helperCmd("y4m_gated_trace",
					"WARDREEL_HELPER_UNBLOCK="+unblockPath,
					"WARDREEL_HELPER_TRACE="+tracePath,
					"WARDREEL_HELPER_MARKER_PATH="+markerPath,
					"WARDREEL_HELPER_MARKER_SEQ=14",
					fmt.Sprintf("WARDREEL_HELPER_W=%d", w),
					fmt.Sprintf("WARDREEL_HELPER_H=%d", h),
				)
			}
			return helperCmd("y4m_echo",
				fmt.Sprintf("WARDREEL_HELPER_W=%d", w),
				fmt.Sprintf("WARDREEL_HELPER_H=%d", h),
			)
		},
	})
	if err != nil {
		t.Fatalf("NewFFmpegSource: %v", err)
	}
	defer func() { _ = src.Close() }()

	// Push a small initial keyframe so child 1 starts and receives seq 0 without blocking stdinWriter.
	buf.Push(makeTaggedUnit(0, true, 0, 1024))
	// Liveness bound for the first helper process to start; generous because
	// the full -race suite runs packages in parallel (measured 2026-12-05:
	// 5 s failed 1 in 5 under that load, 1.7-2.8 s when idle).
	waitForCondition(t, 15*time.Second, "initial keyframe fed", func() bool {
		return src.Status().FramesFed >= 1
	})

	// Push large units quickly while child 1 is blocked before reading stdin.
	// 256 KiB per unit quickly saturates the OS pipe buffer so stdinWriter blocks,
	// forcing the 1s bounded queue to overflow without blocking ringbuf.Push.
	const payloadSize = 256 * 1024
	startPush := time.Now()
	for seq := uint32(1); seq <= 11; seq++ {
		buf.Push(makeTaggedUnit(time.Duration(seq)*100*time.Millisecond, false, seq, payloadSize))
	}
	// At 1200ms (span > 1s relative to queued units), overflow triggers and enters waitingForKeyframe.
	buf.Push(makeTaggedUnit(1200*time.Millisecond, false, 12, payloadSize))
	// Unit 13 is still non-keyframe and must also be dropped while waitingForKeyframe.
	buf.Push(makeTaggedUnit(1300*time.Millisecond, false, 13, payloadSize))
	// Unit 14 is the resumed keyframe: must clear waitingForKeyframe and trigger AnnexBWriter.Reset().
	buf.Push(makeTaggedUnit(1400*time.Millisecond, true, 14, 1024))

	if pushElapsed := time.Since(startPush); pushElapsed > time.Second {
		t.Fatalf("ringbuf.Push took %v, expected non-blocking", pushElapsed)
	}
	if dropped := buf.Stats().UnitDropped; dropped != 0 {
		t.Fatalf("ringbuf UnitDropped = %d, want 0 (slow child must never drop ringbuf units)", dropped)
	}

	waitForCondition(t, 2*time.Second, "FramesDropped > 0 from queue overflow", func() bool {
		return src.Status().FramesDropped > 0
	})

	// Unblock child 1 so it drains stdin and receives queued keyframe 14.
	if err := os.WriteFile(unblockPath, []byte("go"), 0o600); err != nil {
		t.Fatalf("write unblock file: %v", err)
	}
	waitForCondition(t, 5*time.Second, "resumed keyframe fed and seen by child 1", func() bool {
		_, err := os.Stat(markerPath)
		return err == nil && src.Status().FramesFed >= 2
	})
	// Close src so child 1 receives EOF on stdin and writes tracePath.
	if err := src.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := childCount.Load(); got != 1 {
		t.Fatalf("childCount = %d, want 1", got)
	}

	raw, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatalf("read tracePath: %v", err)
	}
	nalus := splitAnnexBNALUs(raw)

	var seqs []uint32
	var idr14Idx = -1
	for i, n := range nalus {
		if len(n) >= 5 && (n[0] == 0x65 || n[0] == 0x41) {
			seq := binary.BigEndian.Uint32(n[1:5])
			seqs = append(seqs, seq)
			if seq == 14 {
				idr14Idx = i
			}
		}
	}
	if idr14Idx < 2 {
		t.Fatalf("expected keyframe seq 14 preceded by SPS/PPS in trace, got seqs=%v idr14Idx=%d", seqs, idr14Idx)
	}
	// Verify AnnexBWriter.Reset() emitted SPS and PPS immediately before keyframe seq 14.
	if !bytes.Equal(nalus[idr14Idx-2], params.SPS) || !bytes.Equal(nalus[idr14Idx-1], params.PPS) {
		t.Fatalf("resumed keyframe seq 14 not immediately preceded by SPS/PPS: got [%x, %x]",
			nalus[idr14Idx-2], nalus[idr14Idx-1])
	}
	for _, s := range seqs {
		if s == 12 || s == 13 {
			t.Fatalf("dropped non-keyframe seq %d should not have reached child; seqs=%v", s, seqs)
		}
	}
}

func waitForFramesWithKeyframes(t *testing.T, src *FFmpegSource, buf *ringbuf.Buffer, timeout, baseArrival time.Duration, baseSeq uint32) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastPush time.Time
	var k uint32
	for time.Now().Before(deadline) {
		if src.Status().FramesReturned > 0 {
			return
		}
		now := time.Now()
		if lastPush.IsZero() || now.Sub(lastPush) >= 150*time.Millisecond {
			buf.Push(makeTaggedUnit(baseArrival+time.Duration(k)*150*time.Millisecond, true, baseSeq+k, 1024))
			k++
			lastPush = now
		}
		time.Sleep(25 * time.Millisecond)
	}
	if src.Status().FramesReturned > 0 {
		return
	}
	t.Fatalf("timed out after %v waiting for: recovered child 2 returns frames", timeout)
}

func TestFFmpegSourceWatchdogHungReaderAndWriter(t *testing.T) {
	t.Run("hung_reader", func(t *testing.T) {
		buf := ringbuf.New(10*time.Second, 16<<20)
		buf.SetParams(testH264Params(0x21))

		var childNum atomic.Int32
		var sawWatchdogReason atomic.Bool
		src, err := NewFFmpegSource(FFmpegOptions{
			Buffer:         buf,
			DataDir:        t.TempDir(),
			WatchdogPeriod: 600 * time.Millisecond,
			RestartMin:     15 * time.Millisecond,
			RestartMax:     40 * time.Millisecond,
			ReturnHold:     100 * time.Millisecond,
			OnStatus: func(st Status) {
				if !st.Available && strings.Contains(st.Reason, "watchdog") {
					sawWatchdogReason.Store(true)
				}
			},
			CommandBuilder: func(_ media.Codec, w, h int) *exec.Cmd {
				if childNum.Add(1) == 1 {
					return helperCmd("sleep")
				}
				return helperCmd("y4m_echo",
					fmt.Sprintf("WARDREEL_HELPER_W=%d", w),
					fmt.Sprintf("WARDREEL_HELPER_H=%d", h),
				)
			},
		})
		if err != nil {
			t.Fatalf("NewFFmpegSource: %v", err)
		}
		defer func() { _ = src.Close() }()

		// Push large units to block stdinWriter in pipe write on child 1.
		for i := uint32(0); i < 6; i++ {
			buf.Push(makeTaggedUnit(time.Duration(i)*20*time.Millisecond, i == 0, i, 128*1024))
		}

		waitForCondition(t, 5*time.Second, "watchdog kills hung reader and restarts", func() bool {
			st := src.Status()
			return st.Restarts >= 1 && childNum.Load() >= 2 && sawWatchdogReason.Load()
		})

		// Push keyframes periodically so healthy child 2 decodes and returns frames
		// even if it experiences a transient startup retry.
		waitForFramesWithKeyframes(t, src, buf, 5*time.Second, 500*time.Millisecond, 10)
	})

	t.Run("hung_writer", func(t *testing.T) {
		buf := ringbuf.New(10*time.Second, 16<<20)
		buf.SetParams(testH264Params(0x22))

		var childNum atomic.Int32
		src, err := NewFFmpegSource(FFmpegOptions{
			Buffer:         buf,
			DataDir:        t.TempDir(),
			WatchdogPeriod: 600 * time.Millisecond,
			RestartMin:     15 * time.Millisecond,
			RestartMax:     40 * time.Millisecond,
			CommandBuilder: func(_ media.Codec, w, h int) *exec.Cmd {
				if childNum.Add(1) == 1 {
					return helperCmd("drain_hang")
				}
				return helperCmd("y4m_echo",
					fmt.Sprintf("WARDREEL_HELPER_W=%d", w),
					fmt.Sprintf("WARDREEL_HELPER_H=%d", h),
				)
			},
		})
		if err != nil {
			t.Fatalf("NewFFmpegSource: %v", err)
		}
		defer func() { _ = src.Close() }()

		buf.Push(makeTaggedUnit(0, true, 0, 1024))

		waitForCondition(t, 5*time.Second, "watchdog restarts hung stdout writer", func() bool {
			st := src.Status()
			return st.Restarts >= 1 && !st.Available && childNum.Load() >= 2
		})

		waitForFramesWithKeyframes(t, src, buf, 5*time.Second, 600*time.Millisecond, 1)
	})

	t.Run("disconnected_suppresses_watchdog", func(t *testing.T) {
		buf := ringbuf.New(10*time.Second, 16<<20)
		buf.SetParams(testH264Params(0x23))

		var connected atomic.Bool
		src, err := NewFFmpegSource(FFmpegOptions{
			Buffer:         buf,
			DataDir:        t.TempDir(),
			WatchdogPeriod: 80 * time.Millisecond,
			RestartMin:     15 * time.Millisecond,
			RestartMax:     40 * time.Millisecond,
			IsConnected:    func() bool { return connected.Load() },
			CommandBuilder: func(_ media.Codec, _, _ int) *exec.Cmd {
				return helperCmd("drain_hang")
			},
		})
		if err != nil {
			t.Fatalf("NewFFmpegSource: %v", err)
		}
		defer func() { _ = src.Close() }()

		buf.Push(makeTaggedUnit(0, true, 0, 512))
		time.Sleep(250 * time.Millisecond)

		st := src.Status()
		if st.Restarts != 0 || !st.Available {
			t.Fatalf("watchdog tripped while disconnected: %+v", st)
		}

		connected.Store(true)
		waitForCondition(t, 2*time.Second, "watchdog trips after reconnect", func() bool {
			st := src.Status()
			return st.Restarts >= 1 && !st.Available
		})
	})
}

func TestFFmpegSourceThirtySecondReturnRule(t *testing.T) {
	t.Run("return_hold_and_reset_on_crash", func(t *testing.T) {
		buf := ringbuf.New(10*time.Second, 16<<20)
		buf.SetParams(testH264Params(0x31))

		var childNum atomic.Int32
		var mu sync.Mutex
		var transitions []bool

		src, err := NewFFmpegSource(FFmpegOptions{
			Buffer:         buf,
			DataDir:        t.TempDir(),
			ReturnHold:     150 * time.Millisecond,
			WatchdogPeriod: 2 * time.Second,
			RestartMin:     10 * time.Millisecond,
			RestartMax:     20 * time.Millisecond,
			OnStatus: func(st Status) {
				mu.Lock()
				transitions = append(transitions, st.Available)
				mu.Unlock()
			},
			CommandBuilder: func(_ media.Codec, w, h int) *exec.Cmd {
				n := childNum.Add(1)
				switch n {
				case 1:
					return helperCmd("crash_now")
				case 2:
					// Delivers frames for 70ms (< 150ms ReturnHold), then crashes.
					return helperCmd("y4m_burst_then_crash",
						"WARDREEL_HELPER_DUR_MS=70",
						fmt.Sprintf("WARDREEL_HELPER_W=%d", w),
						fmt.Sprintf("WARDREEL_HELPER_H=%d", h),
					)
				default:
					return helperCmd("y4m_stream",
						fmt.Sprintf("WARDREEL_HELPER_W=%d", w),
						fmt.Sprintf("WARDREEL_HELPER_H=%d", h),
					)
				}
			},
		})
		if err != nil {
			t.Fatalf("NewFFmpegSource: %v", err)
		}
		defer func() { _ = src.Close() }()

		buf.Push(makeTaggedUnit(0, true, 0, 512))

		// Wait until child 3 starts and delivers at least one frame, check Available is still false before 150ms.
		waitForCondition(t, 2*time.Second, "child 3 starts after child 2 dies", func() bool {
			return childNum.Load() >= 3 && src.Status().Restarts >= 2
		})
		if st := src.Status(); st.Available {
			t.Fatalf("Available flipped true too early (before ReturnHold on child 3): %+v", st)
		}

		// After continuous delivery >= 150ms, Available must flip back to true.
		waitForCondition(t, 2*time.Second, "Available flips back to true after ReturnHold", func() bool {
			st := src.Status()
			return st.Available && st.Reason == ""
		})

		mu.Lock()
		gotTransitions := append([]bool(nil), transitions...)
		mu.Unlock()
		// Must have transitioned false (on child 1 crash) and then true (after child 3 >= ReturnHold),
		// never flipping true during child 2.
		if len(gotTransitions) < 2 || gotTransitions[0] != false || gotTransitions[len(gotTransitions)-1] != true {
			t.Fatalf("unexpected availability transitions: %v", gotTransitions)
		}
		for i := 0; i < len(gotTransitions)-1; i++ {
			if gotTransitions[i] {
				t.Fatalf("unexpected intermediate Available=true transition in %v", gotTransitions)
			}
		}
	})

	t.Run("param_and_codec_change_clean_restart", func(t *testing.T) {
		buf := ringbuf.New(10*time.Second, 16<<20)
		p1 := testH264Params(0x41)
		p2 := testH264Params(0x42)
		p3 := testH265Params(0x43)
		buf.SetParams(p1)

		var mu sync.Mutex
		var codecs []media.Codec
		var wentUnavailable atomic.Bool

		src, err := NewFFmpegSource(FFmpegOptions{
			Buffer:         buf,
			DataDir:        t.TempDir(),
			WatchdogPeriod: 2 * time.Second,
			OnStatus: func(st Status) {
				if !st.Available {
					wentUnavailable.Store(true)
				}
			},
			CommandBuilder: func(codec media.Codec, w, h int) *exec.Cmd {
				mu.Lock()
				codecs = append(codecs, codec)
				mu.Unlock()
				return helperCmd("y4m_stream",
					fmt.Sprintf("WARDREEL_HELPER_W=%d", w),
					fmt.Sprintf("WARDREEL_HELPER_H=%d", h),
				)
			},
		})
		if err != nil {
			t.Fatalf("NewFFmpegSource: %v", err)
		}
		defer func() { _ = src.Close() }()

		buf.Push(makeTaggedUnit(0, true, 0, 512))
		waitForCondition(t, 2*time.Second, "first H264 child running", func() bool {
			return src.Status().FramesReturned > 0
		})

		// Change H.264 SPS/PPS (e.g. resolution change).
		buf.SetParams(p2)
		buf.Push(makeTaggedUnit(100*time.Millisecond, true, 1, 512))
		waitForCondition(t, 2*time.Second, "restarted for H264 param change", func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(codecs) >= 2
		})

		// Change codec to H.265.
		buf.SetParams(p3)
		buf.Push(makeTaggedUnit(200*time.Millisecond, true, 2, 512))
		waitForCondition(t, 2*time.Second, "restarted for H265 codec change", func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(codecs) >= 3
		})

		mu.Lock()
		gotCodecs := append([]media.Codec(nil), codecs...)
		mu.Unlock()

		want := []media.Codec{media.H264, media.H264, media.H265}
		if len(gotCodecs) < len(want) || gotCodecs[0] != want[0] || gotCodecs[1] != want[1] || gotCodecs[2] != want[2] {
			t.Fatalf("codecs = %v, want %v", gotCodecs, want)
		}
		if wentUnavailable.Load() || !src.Status().Available {
			t.Fatalf("param/codec change must not mark source unavailable; status=%+v", src.Status())
		}
	})
}

func extractTestclipH264(t *testing.T) (media.Params, [][][]byte) {
	t.Helper()
	clipPath := testclip.Make(t, media.H264)
	raw, err := os.ReadFile(clipPath)
	if err != nil {
		t.Fatalf("read testclip: %v", err)
	}

	// Split testclip into access units by H.264 AUD (NALU type 9), extracting SPS/PPS.
	nalus := splitAnnexBNALUs(raw)
	var aus [][][]byte
	var cur [][]byte
	for _, n := range nalus {
		if len(n) == 0 {
			continue
		}
		if media.NALUType(media.H264, n) == 9 {
			if len(cur) > 0 {
				aus = append(aus, cur)
				cur = nil
			}
			continue
		}
		cur = append(cur, n)
	}
	if len(cur) > 0 {
		aus = append(aus, cur)
	}

	var sps, pps []byte
	for _, au := range aus {
		for _, n := range au {
			switch media.NALUType(media.H264, n) {
			case 7:
				if len(sps) == 0 {
					sps = n
				}
			case 8:
				if len(pps) == 0 {
					pps = n
				}
			}
		}
	}
	params := media.Params{Codec: media.H264, SPS: sps, PPS: pps}
	if !params.Complete() {
		t.Fatalf("incomplete params extracted from testclip")
	}
	return params, aus
}

func TestFFmpegSourceKeyframeOnlyAndRingbufDrop(t *testing.T) {
	t.Run("keyframe_only_filters_and_scales_watchdog", func(t *testing.T) {
		buf := ringbuf.New(10*time.Second, 16<<20)
		params := testH264Params(0x61)
		buf.SetParams(params)
		// Establish KeyframeInterval = 120ms so 3*kf = 360ms > WatchdogPeriod (100ms).
		buf.Push(makeTaggedUnit(0, true, 0, 64))
		buf.Push(makeTaggedUnit(120*time.Millisecond, true, 1, 64))

		dir := t.TempDir()
		unblockPath := filepath.Join(dir, "unblock")
		tracePath := filepath.Join(dir, "kf_stdin.bin")

		src, err := NewFFmpegSource(FFmpegOptions{
			Buffer:         buf,
			DataDir:        dir,
			KeyframeOnly:   true,
			WatchdogPeriod: 100 * time.Millisecond,
			RestartMin:     15 * time.Millisecond,
			RestartMax:     30 * time.Millisecond,
			CommandBuilder: func(_ media.Codec, w, h int) *exec.Cmd {
				return helperCmd("y4m_gated_trace",
					"WARDREEL_HELPER_UNBLOCK="+unblockPath,
					"WARDREEL_HELPER_TRACE="+tracePath,
					fmt.Sprintf("WARDREEL_HELPER_W=%d", w),
					fmt.Sprintf("WARDREEL_HELPER_H=%d", h),
				)
			},
		})
		if err != nil {
			t.Fatalf("NewFFmpegSource: %v", err)
		}
		defer func() { _ = src.Close() }()

		buf.Push(makeTaggedUnit(240*time.Millisecond, true, 2, 64))
		buf.Push(makeTaggedUnit(280*time.Millisecond, false, 3, 64))
		buf.Push(makeTaggedUnit(320*time.Millisecond, false, 4, 64))
		buf.Push(makeTaggedUnit(360*time.Millisecond, true, 5, 64))

		// At 200ms (> 100ms WatchdogPeriod, < 360ms 3*kf), watchdog must NOT have fired.
		time.Sleep(200 * time.Millisecond)
		if st := src.Status(); st.Restarts != 0 || !st.Available {
			t.Fatalf("watchdog tripped before 3*KeyframeInterval: %+v", st)
		}

		if err := os.WriteFile(unblockPath, []byte("go"), 0o600); err != nil {
			t.Fatalf("write unblock: %v", err)
		}
		waitForCondition(t, 2*time.Second, "keyframes fed in keyframe-only mode", func() bool {
			return src.Status().FramesFed >= 2
		})
		if err := src.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		// Idempotent Close().
		if err := src.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
		for range src.Frames() {
		}

		raw, err := os.ReadFile(tracePath)
		if err != nil {
			t.Fatalf("read trace: %v", err)
		}
		var seqs []uint32
		for _, n := range splitAnnexBNALUs(raw) {
			if len(n) >= 5 && (n[0] == 0x65 || n[0] == 0x41) {
				seqs = append(seqs, binary.BigEndian.Uint32(n[1:5]))
			}
		}
		for _, seq := range seqs {
			if seq == 3 || seq == 4 {
				t.Fatalf("non-keyframe seq %d reached child in KeyframeOnly mode: seqs=%v", seq, seqs)
			}
		}
		if len(seqs) != 2 || seqs[0] != 2 || seqs[1] != 5 {
			t.Fatalf("unexpected keyframes fed in KeyframeOnly mode: got %v, want [2 5]", seqs)
		}
	})

	t.Run("ringbuf_drop_resets_annexb", func(t *testing.T) {
		buf := ringbuf.New(10*time.Second, 16<<20)
		params := testH264Params(0x62)
		buf.SetParams(params)

		dir := t.TempDir()
		unblockPath := filepath.Join(dir, "unblock")
		tracePath := filepath.Join(dir, "drop_stdin.bin")
		markerPath := filepath.Join(dir, "seq77.seen")

		src, err := NewFFmpegSource(FFmpegOptions{
			Buffer:         buf,
			DataDir:        dir,
			QueueSpan:      10 * time.Second,
			WatchdogPeriod: 5 * time.Second,
			CommandBuilder: func(_ media.Codec, w, h int) *exec.Cmd {
				return helperCmd("y4m_gated_trace",
					"WARDREEL_HELPER_UNBLOCK="+unblockPath,
					"WARDREEL_HELPER_TRACE="+tracePath,
					"WARDREEL_HELPER_MARKER_PATH="+markerPath,
					"WARDREEL_HELPER_MARKER_SEQ=77",
					fmt.Sprintf("WARDREEL_HELPER_W=%d", w),
					fmt.Sprintf("WARDREEL_HELPER_H=%d", h),
				)
			},
		})
		if err != nil {
			t.Fatalf("NewFFmpegSource: %v", err)
		}
		defer func() { _ = src.Close() }()

		// Push a small initial keyframe so child starts and receives seq 0 without blocking stdinWriter.
		buf.Push(makeTaggedUnit(0, true, 0, 1024))
		waitForCondition(t, 2*time.Second, "initial keyframe fed", func() bool {
			return src.Status().FramesFed >= 1
		})

		// Hold queue mutex briefly so the subscriber goroutine stalls on enqueue,
		// filling subCh (depth 64, including pre-drop keyframe seq 10) and triggering ringbuf.UnitDropped.
		src.queue.mu.Lock()
		for seq := uint32(1); seq <= 75; seq++ {
			kf := seq == 10
			buf.Push(makeTaggedUnit(time.Duration(seq)*10*time.Millisecond, kf, seq, 1024))
		}
		droppedInRingbuf := buf.Stats().UnitDropped
		src.queue.mu.Unlock()
		if droppedInRingbuf == 0 {
			t.Fatalf("expected ringbuf UnitDropped > 0")
		}

		waitForCondition(t, 2*time.Second, "FFmpegSource observes ringbuf drop", func() bool {
			return src.Status().FramesDropped >= 70
		})

		// Post-drop non-keyframe seq 76 must be discarded; post-drop keyframe seq 77 must resume with SPS/PPS.
		buf.Push(makeTaggedUnit(800*time.Millisecond, false, 76, 1024))
		buf.Push(makeTaggedUnit(850*time.Millisecond, true, 77, 1024))

		if err := os.WriteFile(unblockPath, []byte("go"), 0o600); err != nil {
			t.Fatalf("write unblock: %v", err)
		}
		waitForCondition(t, 3*time.Second, "child receives resumed keyframe 77 after ringbuf drop", func() bool {
			_, err := os.Stat(markerPath)
			return err == nil
		})
		if err := src.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		raw, err := os.ReadFile(tracePath)
		if err != nil {
			t.Fatalf("read trace: %v", err)
		}
		nalus := splitAnnexBNALUs(raw)
		var seqs []uint32
		idr77Idx := -1
		for i, n := range nalus {
			if len(n) >= 5 && (n[0] == 0x65 || n[0] == 0x41) {
				seq := binary.BigEndian.Uint32(n[1:5])
				seqs = append(seqs, seq)
				if seq == 77 {
					idr77Idx = i
				}
			}
		}
		for _, seq := range seqs {
			if seq == 10 {
				t.Fatalf("pre-drop keyframe seq 10 leaked past ringbuf drop drain; seqs=%v", seqs)
			}
			if seq == 76 {
				t.Fatalf("post-drop non-keyframe seq 76 should not reach child; seqs=%v", seqs)
			}
		}
		if idr77Idx < 2 || !bytes.Equal(nalus[idr77Idx-2], params.SPS) || !bytes.Equal(nalus[idr77Idx-1], params.PPS) {
			t.Fatalf("resumed keyframe 77 not preceded by SPS/PPS after ringbuf drop (idx=%d, seqs=%v)", idr77Idx, seqs)
		}
	})

	t.Run("missing_ffmpeg_marks_unavailable", func(t *testing.T) {
		buf := ringbuf.New(10*time.Second, 16<<20)
		src, err := NewFFmpegSource(FFmpegOptions{
			Buffer:  buf,
			DataDir: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewFFmpegSource: %v", err)
		}
		st := src.Status()
		if st.Available || st.Reason == "" {
			t.Fatalf("expected unavailable status when FFmpegPath empty, got %+v", st)
		}
		if err := src.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

func TestFFmpegSourceRealFFmpegDecode(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found; skipping")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	info, err := ProbeFFmpeg(ctx, "")
	if err != nil {
		t.Fatalf("ProbeFFmpeg: %v", err)
	}
	if !info.HasH264 {
		t.Fatalf("probed ffmpeg lacks H.264 decoder: %+v", info)
	}

	params, aus := extractTestclipH264(t)

	buf := ringbuf.New(10*time.Second, 16<<20)
	buf.SetParams(params)

	src, err := NewFFmpegSource(FFmpegOptions{
		FFmpegPath:  info.Path,
		FFmpegInfo:  &info,
		Buffer:      buf,
		DataDir:     t.TempDir(),
		Width:       DefaultWidth,
		Height:      DefaultHeight,
		AnalysisFPS: 5.0,
	})
	if err != nil {
		t.Fatalf("NewFFmpegSource: %v", err)
	}

	// Feed 40 frames at 10fps (100ms apart) in background so 5fps Go-clock decimation emits frames.
	doneFeed := make(chan struct{})
	go func() {
		defer close(doneFeed)
		for i, au := range aus {
			u := media.Unit{
				Arrival:  time.Duration(i) * 100 * time.Millisecond,
				PTS:      int64(i) * 9000,
				DTS:      int64(i) * 9000,
				NALUs:    au,
				Keyframe: media.IsKeyframe(media.H264, au),
			}
			buf.Push(u)
			time.Sleep(30 * time.Millisecond)
		}
	}()

	var got []Frame
	deadline := time.After(10 * time.Second)
	for len(got) < 3 {
		select {
		case f, ok := <-src.Frames():
			if !ok {
				t.Fatalf("Frames() closed unexpectedly after %d frames", len(got))
			}
			if f.Width != DefaultWidth || f.Height != DefaultHeight {
				t.Fatalf("frame dims = %dx%d, want %dx%d", f.Width, f.Height, DefaultWidth, DefaultHeight)
			}
			if len(f.Gray) != DefaultWidth*DefaultHeight {
				t.Fatalf("len(Gray) = %d, want %d", len(f.Gray), DefaultWidth*DefaultHeight)
			}
			got = append(got, f)
		case <-deadline:
			t.Fatalf("timed out waiting for decoded frames (got %d, status=%+v)", len(got), src.Status())
		}
	}

	<-doneFeed
	if st := src.Status(); !st.Available || st.FramesReturned == 0 {
		t.Fatalf("unexpected status after real decode: %+v", st)
	}

	if err := src.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Frames() must be closed after Close().
	for range src.Frames() {
	}
}

func TestFFmpegSourceAnalysisRateDecimation(t *testing.T) {
	buf := ringbuf.New(10*time.Second, 16<<20)
	buf.SetParams(testH264Params(0x70))

	src, err := NewFFmpegSource(FFmpegOptions{
		Buffer:         buf,
		DataDir:        t.TempDir(),
		AnalysisFPS:    5.0, // 200ms interval
		WatchdogPeriod: 5 * time.Second,
		CommandBuilder: func(_ media.Codec, w, h int) *exec.Cmd {
			// Emits a frame every 20ms (~50fps).
			return helperCmd("y4m_stream",
				fmt.Sprintf("WARDREEL_HELPER_W=%d", w),
				fmt.Sprintf("WARDREEL_HELPER_H=%d", h),
			)
		},
	})
	if err != nil {
		t.Fatalf("NewFFmpegSource: %v", err)
	}
	defer func() { _ = src.Close() }()

	buf.Push(makeTaggedUnit(0, true, 0, 512))

	// Wait for first frame so subprocess startup time is excluded from the 450ms measurement window.
	select {
	case <-src.Frames():
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for first frame; status=%+v", src.Status())
	}

	emitted := 1
	windowEnd := time.After(450 * time.Millisecond)
drainWindow:
	for {
		select {
		case <-src.Frames():
			emitted++
		case <-windowEnd:
			break drainWindow
		}
	}

	st := src.Status()
	// At 5 fps over 450ms, expect ~2-3 additional frames (total 2..4), while raw FramesReturned is >= 12.
	if emitted < 2 || emitted > 5 {
		t.Fatalf("decimated frames in 450ms = %d, want [2, 5] (FramesReturned=%d)", emitted, st.FramesReturned)
	}
	if st.FramesReturned < 10 {
		t.Fatalf("raw FramesReturned = %d, expected >= 10 from 20ms stream", st.FramesReturned)
	}
}

func TestFFmpegSourceMissingH265AndRecovery(t *testing.T) {
	buf := ringbuf.New(10*time.Second, 16<<20)
	buf.SetParams(testH265Params(0x71))

	var sawMissingH265 atomic.Bool
	src, err := NewFFmpegSource(FFmpegOptions{
		Buffer:         buf,
		DataDir:        t.TempDir(),
		FFmpegInfo:     &FFmpegInfo{Path: "fake-ffmpeg", HasH264: true, HasH265: false},
		ReturnHold:     100 * time.Millisecond,
		WatchdogPeriod: 2 * time.Second,
		OnStatus: func(st Status) {
			if !st.Available && st.Reason == "ffmpeg lacks h265 decoder" {
				sawMissingH265.Store(true)
			}
		},
		CommandBuilder: func(codec media.Codec, w, h int) *exec.Cmd {
			if codec == media.H265 {
				t.Fatalf("CommandBuilder must not spawn for unsupported H.265")
			}
			return helperCmd("y4m_stream",
				fmt.Sprintf("WARDREEL_HELPER_W=%d", w),
				fmt.Sprintf("WARDREEL_HELPER_H=%d", h),
			)
		},
	})
	if err != nil {
		t.Fatalf("NewFFmpegSource: %v", err)
	}
	defer func() { _ = src.Close() }()

	buf.Push(makeTaggedUnit(0, true, 0, 512))
	waitForCondition(t, 2*time.Second, "H.265 marked unavailable", func() bool {
		st := src.Status()
		return !st.Available && st.Reason == "ffmpeg lacks h265 decoder" && sawMissingH265.Load()
	})

	// Switch to supported H.264 stream and verify recovery after ReturnHold.
	buf.SetParams(testH264Params(0x72))
	buf.Push(makeTaggedUnit(100*time.Millisecond, true, 1, 512))

	waitForCondition(t, 3*time.Second, "recovers to Available=true on H.264", func() bool {
		st := src.Status()
		return st.Available && st.Reason == "" && st.FramesReturned > 0
	})
}

func TestFFmpegSourceCloseUnblocksHungStdin(t *testing.T) {
	buf := ringbuf.New(10*time.Second, 16<<20)
	buf.SetParams(testH264Params(0x73))

	var started atomic.Bool
	src, err := NewFFmpegSource(FFmpegOptions{
		Buffer:         buf,
		DataDir:        t.TempDir(),
		WatchdogPeriod: 30 * time.Second,
		StopTimeout:    200 * time.Millisecond,
		CommandBuilder: func(_ media.Codec, _, _ int) *exec.Cmd {
			started.Store(true)
			return helperCmd("sleep")
		},
	})
	if err != nil {
		t.Fatalf("NewFFmpegSource: %v", err)
	}

	// Saturate OS pipe buffer so stdinWriter blocks in Write().
	for i := uint32(0); i < 6; i++ {
		buf.Push(makeTaggedUnit(time.Duration(i)*20*time.Millisecond, i == 0, i, 128*1024))
	}
	waitForCondition(t, 2*time.Second, "sleep child started", started.Load)
	time.Sleep(100 * time.Millisecond)

	startClose := time.Now()
	if err := src.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if elapsed := time.Since(startClose); elapsed >= 2*time.Second {
		t.Fatalf("Close on hung stdin took %v, expected < 2s", elapsed)
	}
	for range src.Frames() {
	}
}

func TestFFmpegSourceY4MReadErrorPropagation(t *testing.T) {
	buf := ringbuf.New(10*time.Second, 16<<20)
	buf.SetParams(testH264Params(0x74))

	var childNum atomic.Int32
	var sawY4MReason atomic.Bool
	src, err := NewFFmpegSource(FFmpegOptions{
		Buffer:         buf,
		DataDir:        t.TempDir(),
		WatchdogPeriod: 30 * time.Second,
		RestartMin:     15 * time.Millisecond,
		RestartMax:     30 * time.Millisecond,
		OnStatus: func(st Status) {
			if !st.Available && strings.Contains(st.Reason, "ffmpeg y4m read") {
				if st.Restarts < 1 {
					t.Errorf("OnStatus saw Restarts=%d, want >= 1", st.Restarts)
				}
				sawY4MReason.Store(true)
			}
		},
		CommandBuilder: func(_ media.Codec, w, h int) *exec.Cmd {
			if childNum.Add(1) == 1 {
				return helperCmd("y4m_bad_header")
			}
			return helperCmd("y4m_stream",
				fmt.Sprintf("WARDREEL_HELPER_W=%d", w),
				fmt.Sprintf("WARDREEL_HELPER_H=%d", h),
			)
		},
	})
	if err != nil {
		t.Fatalf("NewFFmpegSource: %v", err)
	}
	defer func() { _ = src.Close() }()

	buf.Push(makeTaggedUnit(0, true, 0, 512))
	// Must fail immediately (far below the 30s WatchdogPeriod) and recover on child 2.
	waitForCondition(t, 2*time.Second, "ParseY4M error restarts child immediately", func() bool {
		return sawY4MReason.Load() && childNum.Load() >= 2 && src.Status().FramesReturned > 0
	})
}

type captureLogHandler struct {
	mu      sync.Mutex
	records []string
}

func (h *captureLogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureLogHandler) Handle(_ context.Context, r slog.Record) error {
	var line string
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "line" {
			line = a.Value.String()
		}
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, line)
	h.mu.Unlock()
	return nil
}
func (h *captureLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureLogHandler) WithGroup(string) slog.Handler      { return h }

func TestDrainStderrBoundedAndRateLimited(t *testing.T) {
	// 1. Line longer than 4096 bytes must be truncated.
	longLine := strings.Repeat("x", 5000) + "\n"
	got, truncated, err := readBoundedStderrLine(bufio.NewReader(strings.NewReader(longLine)), 4096)
	if err != nil {
		t.Fatalf("readBoundedStderrLine err: %v", err)
	}
	if !truncated || len(got) != 4096 {
		t.Fatalf("truncated=%v len=%d, want true and 4096", truncated, len(got))
	}

	// 2. Rate limit: 5 tokens initially, 1 token refilled per second.
	var mu sync.Mutex
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	pr, pw := io.Pipe()
	handler := &captureLogHandler{}
	logger := slog.New(handler)
	done := make(chan struct{})
	go func() {
		drainStderrWithClock(pr, logger, nowFn)
		close(done)
	}()

	// Write 8 lines in a single burst at t=0: only 5 should be logged.
	for i := 0; i < 8; i++ {
		_, _ = fmt.Fprintf(pw, "burst1-%d\n", i)
	}
	_, _ = fmt.Fprintln(pw, strings.Repeat("y", 4105)) // truncated check while empty of tokens -> dropped
	waitForCondition(t, 2*time.Second, "5 initial lines logged", func() bool {
		handler.mu.Lock()
		defer handler.mu.Unlock()
		return len(handler.records) == 5
	})

	// Advance fake clock by 1s: refills 1 token. Write 3 more lines -> only 1 more logged (total 6).
	mu.Lock()
	now = now.Add(time.Second)
	mu.Unlock()
	_, _ = fmt.Fprintln(pw, strings.Repeat("z", 4105))
	_, _ = fmt.Fprintln(pw, "burst2-dropped-1")
	_, _ = fmt.Fprintln(pw, "burst2-dropped-2")

	waitForCondition(t, 2*time.Second, "1 refilled token logged with truncation suffix", func() bool {
		handler.mu.Lock()
		defer handler.mu.Unlock()
		return len(handler.records) == 6
	})

	_ = pw.Close()
	<-done

	handler.mu.Lock()
	defer handler.mu.Unlock()
	if len(handler.records) != 6 {
		t.Fatalf("logged records = %d, want 6", len(handler.records))
	}
	if !strings.HasSuffix(handler.records[5], "...") || len(handler.records[5]) != 4096+3 {
		t.Fatalf("expected truncated record with '...' suffix and len %d, got len %d", 4096+3, len(handler.records[5]))
	}
}
