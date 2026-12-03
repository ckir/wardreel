package framesource

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/jpeg"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/ringbuf"
)

func TestSnapshotSingleFlightAndCache(t *testing.T) {
	t.Run("singleflight_and_cache_ttl", func(t *testing.T) {
		buf := ringbuf.New(10*time.Second, 16<<20)
		buf.SetParams(testH264Params(0x55))
		buf.Push(makeTaggedUnit(0, true, 0, 512))

		var nowMu sync.Mutex
		now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

		var invocations atomic.Int32
		snap := NewSnapshotter(SnapshotOptions{
			CacheTTL: 5 * time.Second,
			Timeout:  5 * time.Second,
			Now: func() time.Time {
				nowMu.Lock()
				defer nowMu.Unlock()
				return now
			},
			CommandBuilder: func(_ media.Codec) *exec.Cmd {
				n := invocations.Add(1)
				return helperCmd("snapshot_ok",
					"WARDREEL_HELPER_DELAY_MS=120",
					fmt.Sprintf("WARDREEL_HELPER_TAG=shot%d", n),
				)
			},
		})
		defer func() { _ = snap.Close() }()

		const callers = 5
		var wg sync.WaitGroup
		results := make([][]byte, callers)
		errs := make([]error, callers)

		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				results[idx], errs[idx] = snap.Snapshot(context.Background(), "cam1", buf)
			}(i)
		}
		wg.Wait()

		for i, err := range errs {
			if err != nil {
				t.Fatalf("caller %d Snapshot error: %v", i, err)
			}
			if !bytes.Contains(results[i], []byte("shot1")) {
				t.Fatalf("caller %d got unexpected payload %x", i, results[i])
			}
		}
		if got := invocations.Load(); got != 1 {
			t.Fatalf("concurrent invocations = %d, want 1", got)
		}

		// Mutate caller 0's slice to verify defensive cloning.
		results[0][0] = 0x00

		// Advance clock by 2s (< 5s CacheTTL): must reuse cached JPEG without spawning FFmpeg.
		nowMu.Lock()
		now = now.Add(2 * time.Second)
		nowMu.Unlock()

		cached, err := snap.Snapshot(context.Background(), "cam1", buf)
		if err != nil {
			t.Fatalf("cached Snapshot error: %v", err)
		}
		if cached[0] != 0xFF || !bytes.Contains(cached, []byte("shot1")) {
			t.Fatalf("cache was corrupted or unexpected: %x", cached)
		}
		if got := invocations.Load(); got != 1 {
			t.Fatalf("invocations after cache hit = %d, want 1", got)
		}

		// Advance clock past CacheTTL: must invoke FFmpeg again.
		nowMu.Lock()
		now = now.Add(4 * time.Second)
		nowMu.Unlock()

		fresh, err := snap.Snapshot(context.Background(), "cam1", buf)
		if err != nil {
			t.Fatalf("fresh Snapshot error: %v", err)
		}
		if !bytes.Contains(fresh, []byte("shot2")) {
			t.Fatalf("expected shot2 after TTL expiry, got %x", fresh)
		}
		if got := invocations.Load(); got != 2 {
			t.Fatalf("invocations after TTL expiry = %d, want 2", got)
		}
	})

	t.Run("timeout_and_close_wait", func(t *testing.T) {
		buf := ringbuf.New(10*time.Second, 16<<20)
		buf.SetParams(testH264Params(0x56))
		buf.Push(makeTaggedUnit(0, true, 0, 512))

		guard, err := NewChildGuard(t.TempDir())
		if err != nil {
			t.Fatalf("NewChildGuard: %v", err)
		}
		defer func() { _ = guard.Close() }()

		snap := NewSnapshotter(SnapshotOptions{
			Guard:   guard,
			Timeout: 100 * time.Millisecond,
			// Leave StopTimeout unset (default 2s) to prove timeout kills immediately
			// rather than waiting an extra 2s in StopProcess.
			CommandBuilder: func(_ media.Codec) *exec.Cmd {
				return helperCmd("sleep")
			},
		})
		defer func() { _ = snap.Close() }()

		start := time.Now()
		_, err = snap.Snapshot(context.Background(), "cam_hung", buf)
		elapsed := time.Since(start)
		if err == nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Snapshot error = %v, want DeadlineExceeded", err)
		}
		if elapsed >= 500*time.Millisecond {
			t.Fatalf("hung snapshot took %v, expected < 500ms", elapsed)
		}

		// Start another hung snapshot with a long timeout, then call Close() and verify it cancels and waits cleanly.
		snap2 := NewSnapshotter(SnapshotOptions{
			Guard:       guard,
			Timeout:     30 * time.Second,
			StopTimeout: 150 * time.Millisecond,
			CommandBuilder: func(_ media.Codec) *exec.Cmd {
				return helperCmd("sleep")
			},
		})

		done := make(chan error, 1)
		go func() {
			_, err := snap2.Snapshot(context.Background(), "cam_close", buf)
			done <- err
		}()
		time.Sleep(60 * time.Millisecond)

		closeStart := time.Now()
		if err := snap2.Close(); err != nil {
			t.Fatalf("snap2.Close: %v", err)
		}
		if closeElapsed := time.Since(closeStart); closeElapsed >= 2*time.Second {
			t.Fatalf("snap2.Close took %v, expected < 2s", closeElapsed)
		}
		if err := <-done; err == nil {
			t.Fatalf("expected error from cancelled in-flight snapshot on Close()")
		}
		if _, err := snap2.Snapshot(context.Background(), "cam_after_close", buf); err == nil {
			t.Fatalf("expected error calling Snapshot after Close()")
		}
	})

	t.Run("empty_buffer_and_caller_cancel_isolation", func(t *testing.T) {
		emptyBuf := ringbuf.New(10*time.Second, 16<<20)
		snapEmpty := NewSnapshotter(SnapshotOptions{
			CommandBuilder: func(_ media.Codec) *exec.Cmd {
				t.Fatalf("CommandBuilder must not run when buffer has no keyframe")
				return nil
			},
		})
		defer func() { _ = snapEmpty.Close() }()
		if _, err := snapEmpty.Snapshot(context.Background(), "cam_empty", emptyBuf); err == nil {
			t.Fatalf("expected error for empty buffer")
		}

		buf := ringbuf.New(10*time.Second, 16<<20)
		buf.SetParams(testH264Params(0x57))
		buf.Push(makeTaggedUnit(0, true, 0, 512))

		var invocations atomic.Int32
		snap := NewSnapshotter(SnapshotOptions{
			Timeout: 5 * time.Second,
			CommandBuilder: func(_ media.Codec) *exec.Cmd {
				invocations.Add(1)
				return helperCmd("snapshot_ok",
					"WARDREEL_HELPER_DELAY_MS=180",
					"WARDREEL_HELPER_TAG=shared",
				)
			},
		})
		defer func() { _ = snap.Close() }()

		ctx1, cancel1 := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel1()

		var wg sync.WaitGroup
		var err1, err2 error
		var res2 []byte
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err1 = snap.Snapshot(ctx1, "cam_shared", buf)
		}()
		go func() {
			defer wg.Done()
			res2, err2 = snap.Snapshot(context.Background(), "cam_shared", buf)
		}()
		wg.Wait()

		if !errors.Is(err1, context.DeadlineExceeded) {
			t.Fatalf("caller 1 err = %v, want context.DeadlineExceeded", err1)
		}
		if err2 != nil {
			t.Fatalf("caller 2 unexpected error: %v", err2)
		}
		if !bytes.Contains(res2, []byte("shared")) {
			t.Fatalf("caller 2 got unexpected payload %x", res2)
		}
		if got := invocations.Load(); got != 1 {
			t.Fatalf("invocations = %d, want 1", got)
		}
	})

	t.Run("real_ffmpeg_jpeg", func(t *testing.T) {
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
		if len(aus) == 0 {
			t.Fatalf("empty testclip")
		}
		buf := ringbuf.New(10*time.Second, 16<<20)
		buf.SetParams(params)
		buf.Push(media.Unit{
			Arrival:  0,
			PTS:      0,
			DTS:      0,
			NALUs:    aus[0],
			Keyframe: media.IsKeyframe(media.H264, aus[0]),
		})

		guard, err := NewChildGuard(t.TempDir())
		if err != nil {
			t.Fatalf("NewChildGuard: %v", err)
		}
		defer func() { _ = guard.Close() }()

		snap := NewSnapshotter(SnapshotOptions{
			FFmpegInfo: &info,
			Guard:      guard,
		})
		defer func() { _ = snap.Close() }()

		data, err := snap.Snapshot(ctx, "cam_real", buf)
		if err != nil {
			t.Fatalf("Snapshot real ffmpeg: %v", err)
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("jpeg.DecodeConfig: %v (len=%d)", err, len(data))
		}
		if cfg.Width != DefaultWidth || cfg.Height != DefaultHeight {
			t.Fatalf("snapshot JPEG dims = %dx%d, want %dx%d", cfg.Width, cfg.Height, DefaultWidth, DefaultHeight)
		}
	})
}
