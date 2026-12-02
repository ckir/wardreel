package framesource

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/ckir/wardreel/internal/media"
)

type writeTracker struct {
	w     io.Writer
	wrote bool
}

func (t *writeTracker) Write(p []byte) (int, error) {
	if len(p) > 0 {
		t.wrote = true
	}
	return t.w.Write(p)
}

type asyncCloser struct {
	once sync.Once
	c    io.Closer
	done chan struct{}
}

func newAsyncCloser(c io.Closer) *asyncCloser {
	return &asyncCloser{c: c, done: make(chan struct{})}
}

func (a *asyncCloser) Close() error {
	a.once.Do(func() {
		go func() {
			if a.c != nil {
				_ = a.c.Close()
			}
			close(a.done)
		}()
	})
	return nil
}

func (a *asyncCloser) Wait() {
	_ = a.Close()
	<-a.done
}

type childPipes struct {
	stdin  *os.File
	stdout *os.File
	stderr *os.File
}

func (p *childPipes) closeParentReadEnds() {
	if p.stdout != nil {
		_ = p.stdout.Close()
		p.stdout = nil
	}
	if p.stderr != nil {
		_ = p.stderr.Close()
		p.stderr = nil
	}
}

// startGuardedCommand attaches explicit os.Pipe handles to cmd so the parent
// controls pipe lifetimes independently of cmd.Wait().
func startGuardedCommand(cmd *exec.Cmd, guard *ChildGuard) (childPipes, error) {
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return childPipes{}, fmt.Errorf("stdin pipe: %w", err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		return childPipes{}, fmt.Errorf("stdout pipe: %w", err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return childPipes{}, fmt.Errorf("stderr pipe: %w", err)
	}

	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW

	if guard != nil {
		guard.Prepare(cmd)
	}
	if err := cmd.Start(); err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = stderrR.Close()
		_ = stderrW.Close()
		return childPipes{}, fmt.Errorf("start: %w", err)
	}
	_ = stdinR.Close()
	_ = stdoutW.Close()
	_ = stderrW.Close()

	if guard != nil {
		if err := guard.Track(cmd); err != nil {
			_ = cmd.Process.Kill()
			_ = stdinW.Close()
			_ = stdoutR.Close()
			_ = stderrR.Close()
			_ = cmd.Wait()
			return childPipes{}, fmt.Errorf("track: %w", err)
		}
	}

	return childPipes{stdin: stdinW, stdout: stdoutR, stderr: stderrR}, nil
}

func checkCodecAvailability(ffmpegPath string, info *FFmpegInfo, hasBuilder bool, codec media.Codec) (bool, string) {
	if !hasBuilder && ffmpegPath == "" {
		return false, "ffmpeg binary not available"
	}
	switch codec {
	case media.H264:
		if info != nil && !info.HasH264 {
			return false, "ffmpeg lacks h264 decoder"
		}
	case media.H265:
		if info != nil && !info.HasH265 {
			return false, "ffmpeg lacks h265 decoder"
		}
	default:
		return false, fmt.Sprintf("unsupported codec %v", codec)
	}
	return true, ""
}

func ffmpegInputFormat(codec media.Codec) string {
	switch codec {
	case media.H265:
		return "hevc"
	case media.H264:
		return "h264"
	default:
		return codec.String()
	}
}

func drainStderr(r io.Reader, log *slog.Logger) {
	drainStderrWithClock(r, log, time.Now)
}

func drainStderrWithClock(r io.Reader, log *slog.Logger, nowFn func() time.Time) {
	br := bufio.NewReaderSize(r, 8*1024)
	const maxTokens = 5
	tokens := maxTokens
	lastRefill := nowFn()

	for {
		line, truncated, err := readBoundedStderrLine(br, 4096)
		if line != "" {
			now := nowFn()
			if elapsed := now.Sub(lastRefill); elapsed >= time.Second {
				add := int(elapsed / time.Second)
				tokens += add
				if tokens > maxTokens {
					tokens = maxTokens
				}
				lastRefill = lastRefill.Add(time.Duration(add) * time.Second)
			}
			if tokens > 0 {
				tokens--
				if truncated {
					log.Warn("ffmpeg stderr", "line", line+"...")
				} else {
					log.Warn("ffmpeg stderr", "line", line)
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func readBoundedStderrLine(br *bufio.Reader, maxLen int) (string, bool, error) {
	var buf []byte
	truncated := false
	for {
		chunk, err := br.ReadSlice('\n')
		if !truncated {
			remain := maxLen - len(buf)
			if len(chunk) > remain {
				buf = append(buf, chunk[:remain]...)
				truncated = true
			} else {
				buf = append(buf, chunk...)
			}
		}
		if err == nil {
			s := strings.TrimRight(string(buf), "\r\n")
			return s, truncated, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		s := strings.TrimRight(string(buf), "\r\n")
		return s, truncated, err
	}
}
