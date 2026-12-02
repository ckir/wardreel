package framesource

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const (
	y4mStreamPrefix = "YUV4MPEG2 "
	y4mMaxLineBytes = 4096
	y4mMaxDim       = 16384
)

// ParseY4M reads a YUV4MPEG2 stream from r, extracts the Y (luma) plane of each
// frame into a fresh byte slice, skips any chroma planes, and passes each frame
// to emit. If wantW > 0 or wantH > 0, the stream header dimensions must match.
func ParseY4M(r io.Reader, wantW, wantH int, emit func(gray []byte) error) error {
	br := bufio.NewReaderSize(r, 64*1024)

	header, err := readBoundedLine(br, y4mMaxLineBytes)
	if err != nil {
		return fmt.Errorf("y4m: read stream header: %w", err)
	}
	if !strings.HasPrefix(header, y4mStreamPrefix) {
		return fmt.Errorf("y4m: invalid stream header %q", header)
	}

	var (
		w          int
		h          int
		colorspace = "420"
	)
	for _, tok := range strings.Fields(header[len(y4mStreamPrefix):]) {
		if len(tok) < 2 {
			continue
		}
		switch tok[0] {
		case 'W':
			v, err := strconv.Atoi(tok[1:])
			if err != nil {
				return fmt.Errorf("y4m: invalid width token %q: %w", tok, err)
			}
			w = v
		case 'H':
			v, err := strconv.Atoi(tok[1:])
			if err != nil {
				return fmt.Errorf("y4m: invalid height token %q: %w", tok, err)
			}
			h = v
		case 'C':
			colorspace = tok[1:]
		}
	}

	if w <= 0 || h <= 0 || w > y4mMaxDim || h > y4mMaxDim {
		return fmt.Errorf("y4m: invalid dimensions %dx%d", w, h)
	}
	if (wantW > 0 && w != wantW) || (wantH > 0 && h != wantH) {
		return fmt.Errorf("y4m: dimension mismatch: got %dx%d, want %dx%d", w, h, wantW, wantH)
	}

	chromaSize, err := y4mChromaSize(colorspace, w, h)
	if err != nil {
		return err
	}
	ySize := w * h

	for {
		line, err := readBoundedLine(br, y4mMaxLineBytes)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("y4m: read frame header: %w", err)
		}
		if line != "FRAME" && !strings.HasPrefix(line, "FRAME ") {
			return fmt.Errorf("y4m: invalid frame header %q", line)
		}

		gray := make([]byte, ySize)
		if _, err := io.ReadFull(br, gray); err != nil {
			return fmt.Errorf("y4m: read luma plane: %w", err)
		}
		if chromaSize > 0 {
			if _, err := io.CopyN(io.Discard, br, int64(chromaSize)); err != nil {
				return fmt.Errorf("y4m: skip chroma plane: %w", err)
			}
		}
		if err := emit(gray); err != nil {
			return err
		}
	}
}

func y4mChromaSize(colorspace string, w, h int) (int, error) {
	switch colorspace {
	case "mono":
		return 0, nil
	case "420", "420jpeg", "420mpeg2", "420paldv":
		return 2 * ((w + 1) / 2) * ((h + 1) / 2), nil
	case "422":
		return 2 * ((w + 1) / 2) * h, nil
	case "444":
		return 2 * w * h, nil
	default:
		return 0, fmt.Errorf("y4m: unsupported colorspace %q", colorspace)
	}
}

func readBoundedLine(br *bufio.Reader, maxLen int) (string, error) {
	var buf []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if len(buf)+len(chunk) > maxLen {
			return "", fmt.Errorf("line exceeds %d bytes", maxLen)
		}
		buf = append(buf, chunk...)
		if err == nil {
			// Strip trailing '\n' and optional '\r'.
			buf = buf[:len(buf)-1]
			if len(buf) > 0 && buf[len(buf)-1] == '\r' {
				buf = buf[:len(buf)-1]
			}
			return string(buf), nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(buf) == 0 {
				return "", io.EOF
			}
			return "", io.ErrUnexpectedEOF
		}
		return "", err
	}
}
