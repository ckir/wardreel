package framesource

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
)

func TestParseY4MMonoAnd420(t *testing.T) {
	t.Run("Cmono 2 frames", func(t *testing.T) {
		var buf bytes.Buffer
		buf.WriteString("YUV4MPEG2 W4 H2 F2:1 Ip A1:1 Cmono\n")
		frame1 := []byte{1, 2, 3, 4, 5, 6, 7, 8}
		frame2 := []byte{9, 10, 11, 12, 13, 14, 15, 16}
		buf.WriteString("FRAME\n")
		buf.Write(frame1)
		buf.WriteString("FRAME\n")
		buf.Write(frame2)

		var got [][]byte
		err := ParseY4M(&buf, 4, 2, func(gray []byte) error {
			got = append(got, gray)
			return nil
		})
		if err != nil {
			t.Fatalf("ParseY4M returned error: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("got %d frames, want 2", len(got))
		}
		if !bytes.Equal(got[0], frame1) {
			t.Fatalf("frame 0 = %v, want %v", got[0], frame1)
		}
		if !bytes.Equal(got[1], frame2) {
			t.Fatalf("frame 1 = %v, want %v", got[1], frame2)
		}
		// Ensure frames do not alias each other.
		got[0][0] = 0xFF
		if got[1][0] != 9 {
			t.Fatalf("frame slices alias each other")
		}
	})

	t.Run("C420jpeg skips chroma", func(t *testing.T) {
		var buf bytes.Buffer
		buf.WriteString("YUV4MPEG2 W4 H2 F2:1 Ip C420jpeg\n")
		y1 := []byte{10, 20, 30, 40, 50, 60, 70, 80}
		uv1 := []byte{0xAA, 0xBB, 0xCC, 0xDD}
		y2 := []byte{11, 21, 31, 41, 51, 61, 71, 81}
		uv2 := []byte{0x11, 0x22, 0x33, 0x44}
		buf.WriteString("FRAME\n")
		buf.Write(y1)
		buf.Write(uv1)
		buf.WriteString("FRAME Xtag=1\n")
		buf.Write(y2)
		buf.Write(uv2)

		var got [][]byte
		err := ParseY4M(&buf, 4, 2, func(gray []byte) error {
			got = append(got, gray)
			return nil
		})
		if err != nil {
			t.Fatalf("ParseY4M returned error: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("got %d frames, want 2", len(got))
		}
		if !bytes.Equal(got[0], y1) {
			t.Fatalf("frame 0 = %v, want %v", got[0], y1)
		}
		if !bytes.Equal(got[1], y2) {
			t.Fatalf("frame 1 = %v, want %v", got[1], y2)
		}
	})

	t.Run("default colorspace 420 with odd dimensions", func(t *testing.T) {
		var buf bytes.Buffer
		// 3x3: Y = 9 bytes, chroma = 2 * ((3+1)/2) * ((3+1)/2) = 2 * 2 * 2 = 8 bytes.
		buf.WriteString("YUV4MPEG2 W3 H3\n")
		y := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9}
		uv := []byte{10, 11, 12, 13, 14, 15, 16, 17}
		buf.WriteString("FRAME\n")
		buf.Write(y)
		buf.Write(uv)

		var got [][]byte
		err := ParseY4M(&buf, 0, 0, func(gray []byte) error {
			got = append(got, gray)
			return nil
		})
		if err != nil {
			t.Fatalf("ParseY4M returned error: %v", err)
		}
		if len(got) != 1 || !bytes.Equal(got[0], y) {
			t.Fatalf("got %v, want [%v]", got, y)
		}
	})

	t.Run("dimension mismatch", func(t *testing.T) {
		buf := bytes.NewBufferString("YUV4MPEG2 W8 H4 Cmono\n")
		err := ParseY4M(buf, 4, 2, func([]byte) error { return nil })
		if err == nil {
			t.Fatal("expected error for dimension mismatch, got nil")
		}
	})

	t.Run("dimension exceeds maximum bound", func(t *testing.T) {
		buf := bytes.NewBufferString("YUV4MPEG2 W99999 H99999 Cmono\n")
		err := ParseY4M(buf, 0, 0, func([]byte) error { return nil })
		if err == nil {
			t.Fatal("expected error for oversized dimensions, got nil")
		}
	})

	t.Run("bad stream header", func(t *testing.T) {
		buf := bytes.NewBufferString("NOTY4M W4 H2 Cmono\n")
		err := ParseY4M(buf, 4, 2, func([]byte) error { return nil })
		if err == nil {
			t.Fatal("expected error for bad header, got nil")
		}
	})

	t.Run("unsupported colorspace", func(t *testing.T) {
		buf := bytes.NewBufferString("YUV4MPEG2 W4 H2 C420p10\n")
		err := ParseY4M(buf, 4, 2, func([]byte) error { return nil })
		if err == nil {
			t.Fatal("expected error for unsupported colorspace, got nil")
		}
	})

	t.Run("truncated frame", func(t *testing.T) {
		var buf bytes.Buffer
		buf.WriteString("YUV4MPEG2 W4 H2 C420jpeg\n")
		buf.WriteString("FRAME\n")
		buf.Write([]byte{1, 2, 3, 4}) // truncated Y plane
		err := ParseY4M(&buf, 4, 2, func([]byte) error { return nil })
		if err == nil {
			t.Fatal("expected error for truncated frame, got nil")
		}
	})

	t.Run("truncated chroma", func(t *testing.T) {
		var buf bytes.Buffer
		buf.WriteString("YUV4MPEG2 W4 H2 C420jpeg\n")
		buf.WriteString("FRAME\n")
		buf.Write([]byte{1, 2, 3, 4, 5, 6, 7, 8})
		buf.Write([]byte{0xAA, 0xBB}) // only 2 of 4 chroma bytes
		err := ParseY4M(&buf, 4, 2, func([]byte) error { return nil })
		if err == nil {
			t.Fatal("expected error for truncated chroma, got nil")
		}
	})

	t.Run("emit error propagates", func(t *testing.T) {
		var buf bytes.Buffer
		buf.WriteString("YUV4MPEG2 W2 H2 Cmono\n")
		buf.WriteString("FRAME\n")
		buf.Write([]byte{1, 2, 3, 4})
		wantErr := errors.New("stop")
		err := ParseY4M(&buf, 2, 2, func([]byte) error { return wantErr })
		if !errors.Is(err, wantErr) {
			t.Fatalf("got error %v, want %v", err, wantErr)
		}
	})
}

func TestAnnexBWriterEmitsParamsOnStartAndAfterDrop(t *testing.T) {
	sc := []byte{0x00, 0x00, 0x00, 0x01}

	t.Run("H264 lifecycle", func(t *testing.T) {
		var buf bytes.Buffer
		w := NewAnnexBWriter(&buf)

		p := media.Params{
			Codec: media.H264,
			SPS:   []byte{0x67, 0x42, 0x00},
			PPS:   []byte{0x68, 0xCE, 0x3C},
		}

		// Pre-keyframe unit must be skipped.
		if err := w.WriteUnit(p, media.Unit{
			NALUs:    [][]byte{{0x41, 0x01}},
			Keyframe: false,
		}); err != nil {
			t.Fatalf("WriteUnit pre-keyframe: %v", err)
		}
		if buf.Len() != 0 {
			t.Fatalf("expected 0 bytes before first keyframe, got %d", buf.Len())
		}

		// First keyframe emits SPS, PPS, then NALUs.
		idr := []byte{0x65, 0x88, 0x84}
		if err := w.WriteUnit(p, media.Unit{
			NALUs:    [][]byte{idr},
			Keyframe: true,
		}); err != nil {
			t.Fatalf("WriteUnit first keyframe: %v", err)
		}
		want := bytes.Join([][]byte{sc, p.SPS, sc, p.PPS, sc, idr}, nil)
		if !bytes.Equal(buf.Bytes(), want) {
			t.Fatalf("first keyframe bytes = %x, want %x", buf.Bytes(), want)
		}

		// Subsequent non-keyframe with same params does not repeat SPS/PPS.
		buf.Reset()
		pFrame := []byte{0x41, 0x9A}
		if err := w.WriteUnit(p, media.Unit{
			NALUs:    [][]byte{pFrame},
			Keyframe: false,
		}); err != nil {
			t.Fatalf("WriteUnit p-frame: %v", err)
		}
		wantP := append(append([]byte(nil), sc...), pFrame...)
		if !bytes.Equal(buf.Bytes(), wantP) {
			t.Fatalf("p-frame bytes = %x, want %x", buf.Bytes(), wantP)
		}

		// After Reset(), non-keyframe is skipped until next keyframe.
		buf.Reset()
		w.Reset()
		if err := w.WriteUnit(p, media.Unit{
			NALUs:    [][]byte{pFrame},
			Keyframe: false,
		}); err != nil {
			t.Fatalf("WriteUnit post-reset non-keyframe: %v", err)
		}
		if buf.Len() != 0 {
			t.Fatalf("expected 0 bytes after Reset before keyframe, got %d", buf.Len())
		}

		// Next keyframe after Reset emits SPS+PPS again.
		if err := w.WriteUnit(p, media.Unit{
			NALUs:    [][]byte{idr},
			Keyframe: true,
		}); err != nil {
			t.Fatalf("WriteUnit post-reset keyframe: %v", err)
		}
		if !bytes.Equal(buf.Bytes(), want) {
			t.Fatalf("post-reset keyframe bytes = %x, want %x", buf.Bytes(), want)
		}
	})

	t.Run("H265 emits VPS SPS PPS", func(t *testing.T) {
		var buf bytes.Buffer
		w := NewAnnexBWriter(&buf)

		p := media.Params{
			Codec: media.H265,
			VPS:   []byte{0x40, 0x01},
			SPS:   []byte{0x42, 0x01},
			PPS:   []byte{0x44, 0x01},
		}
		idr := []byte{0x26, 0x01, 0xAF}

		if err := w.WriteUnit(p, media.Unit{
			NALUs:    [][]byte{idr},
			Keyframe: true,
		}); err != nil {
			t.Fatalf("WriteUnit H265 keyframe: %v", err)
		}
		want := bytes.Join([][]byte{sc, p.VPS, sc, p.SPS, sc, p.PPS, sc, idr}, nil)
		if !bytes.Equal(buf.Bytes(), want) {
			t.Fatalf("H265 bytes = %x, want %x", buf.Bytes(), want)
		}
	})

	t.Run("incomplete params skipped without latching", func(t *testing.T) {
		var buf bytes.Buffer
		w := NewAnnexBWriter(&buf)

		incomplete := media.Params{
			Codec: media.H264,
			SPS:   []byte{0x67, 0x42},
			// PPS missing
		}
		if err := w.WriteUnit(incomplete, media.Unit{
			NALUs:    [][]byte{{0x65, 0x01}},
			Keyframe: true,
		}); err != nil {
			t.Fatalf("WriteUnit incomplete keyframe: %v", err)
		}
		if buf.Len() != 0 {
			t.Fatalf("expected 0 bytes for incomplete params, got %d", buf.Len())
		}

		// Subsequent non-keyframe with complete params must still wait for a keyframe.
		complete := media.Params{
			Codec: media.H264,
			SPS:   []byte{0x67, 0x42},
			PPS:   []byte{0x68, 0xCE},
		}
		if err := w.WriteUnit(complete, media.Unit{
			NALUs:    [][]byte{{0x41, 0x02}},
			Keyframe: false,
		}); err != nil {
			t.Fatalf("WriteUnit non-keyframe after incomplete: %v", err)
		}
		if buf.Len() != 0 {
			t.Fatalf("expected 0 bytes before first complete keyframe, got %d", buf.Len())
		}
	})

	t.Run("mid-stream param change waits for keyframe", func(t *testing.T) {
		var buf bytes.Buffer
		w := NewAnnexBWriter(&buf)

		p1 := media.Params{Codec: media.H264, SPS: []byte{0x67, 0x01}, PPS: []byte{0x68, 0x01}}
		p2 := media.Params{Codec: media.H264, SPS: []byte{0x67, 0x02}, PPS: []byte{0x68, 0x02}}
		idr := []byte{0x65, 0xAA}

		if err := w.WriteUnit(p1, media.Unit{NALUs: [][]byte{idr}, Keyframe: true}); err != nil {
			t.Fatalf("WriteUnit p1 keyframe: %v", err)
		}
		buf.Reset()

		// Non-keyframe with new params must be dropped.
		if err := w.WriteUnit(p2, media.Unit{NALUs: [][]byte{{0x41, 0x01}}, Keyframe: false}); err != nil {
			t.Fatalf("WriteUnit p2 non-keyframe: %v", err)
		}
		if buf.Len() != 0 {
			t.Fatalf("expected 0 bytes for non-keyframe on param change, got %d", buf.Len())
		}

		// Next keyframe emits p2 params + IDR.
		if err := w.WriteUnit(p2, media.Unit{NALUs: [][]byte{idr}, Keyframe: true}); err != nil {
			t.Fatalf("WriteUnit p2 keyframe: %v", err)
		}
		want := bytes.Join([][]byte{sc, p2.SPS, sc, p2.PPS, sc, idr}, nil)
		if !bytes.Equal(buf.Bytes(), want) {
			t.Fatalf("p2 keyframe bytes = %x, want %x", buf.Bytes(), want)
		}
	})

	t.Run("caller slice mutation does not corrupt lastParams", func(t *testing.T) {
		var buf bytes.Buffer
		w := NewAnnexBWriter(&buf)

		sps := []byte{0x67, 0x42, 0x00}
		pps := []byte{0x68, 0xCE, 0x3C}
		p := media.Params{Codec: media.H264, SPS: sps, PPS: pps}

		if err := w.WriteUnit(p, media.Unit{NALUs: [][]byte{{0x65, 0x01}}, Keyframe: true}); err != nil {
			t.Fatalf("WriteUnit initial keyframe: %v", err)
		}
		buf.Reset()

		// Mutate caller's SPS slice in place; writer should detect params changed and drop non-keyframe.
		sps[2] = 0xFF
		if err := w.WriteUnit(p, media.Unit{NALUs: [][]byte{{0x41, 0x01}}, Keyframe: false}); err != nil {
			t.Fatalf("WriteUnit mutated non-keyframe: %v", err)
		}
		if buf.Len() != 0 {
			t.Fatalf("expected writer to detect param change after caller mutation, got %d bytes", buf.Len())
		}
	})

	t.Run("empty NALUs skipped", func(t *testing.T) {
		var buf bytes.Buffer
		w := NewAnnexBWriter(&buf)

		p := media.Params{Codec: media.H264, SPS: []byte{0x67, 0x01}, PPS: []byte{0x68, 0x01}}
		idr := []byte{0x65, 0x99}

		if err := w.WriteUnit(p, media.Unit{
			NALUs:    [][]byte{nil, {}, idr, {}},
			Keyframe: true,
		}); err != nil {
			t.Fatalf("WriteUnit with empty NALUs: %v", err)
		}
		want := bytes.Join([][]byte{sc, p.SPS, sc, p.PPS, sc, idr}, nil)
		if !bytes.Equal(buf.Bytes(), want) {
			t.Fatalf("bytes = %x, want %x", buf.Bytes(), want)
		}
	})
}

func TestParseFFmpegDecoders(t *testing.T) {
	cases := []struct {
		name     string
		out      string
		wantH264 bool
		wantH265 bool
	}{
		{
			name: "both h264 and hevc present",
			out: "Decoders:\n" +
				" VFS..D h264                 H.264 / AVC / MPEG-4 AVC\n" +
				" VFS..D hevc                 HEVC (High Efficiency Video Coding)\n",
			wantH264: true,
			wantH265: true,
		},
		{
			name: "crlf line endings",
			out: "Decoders:\r\n" +
				" V....D h264\r\n" +
				" V....D hevc\r\n",
			wantH264: true,
			wantH265: true,
		},
		{
			name: "variants with suffix do not falsely match",
			out: "Decoders:\n" +
				" V....D h264_qsv             H264 video (Intel Quick Sync Video)\n" +
				" V....D h264-foo             Custom H264 variant\n" +
				" V....D hevc_cuvid           Nvidia CUVID HEVC decoder\n" +
				" V....D hevc-bar             Custom HEVC variant\n",
			wantH264: false,
			wantH265: false,
		},
		{
			name: "only h264 present",
			out: "Decoders:\n" +
				" VFS..D h264                 H.264 / AVC\n" +
				" A....D aac                  AAC\n",
			wantH264: true,
			wantH265: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotH264, gotH265 := parseFFmpegDecoders([]byte(tc.out))
			if gotH264 != tc.wantH264 || gotH265 != tc.wantH265 {
				t.Fatalf("parseFFmpegDecoders() = (%v, %v), want (%v, %v)",
					gotH264, gotH265, tc.wantH264, tc.wantH265)
			}
		})
	}
}

func TestProbeFFmpeg(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t.Run("system PATH ffmpeg", func(t *testing.T) {
		if _, err := exec.LookPath("ffmpeg"); err != nil {
			t.Skip("ffmpeg not on PATH")
		}
		info, err := ProbeFFmpeg(ctx, "")
		if err != nil {
			t.Fatalf("ProbeFFmpeg on PATH failed: %v", err)
		}
		if info.Path == "" {
			t.Fatal("expected non-empty Path")
		}
		if info.Version == "" {
			t.Fatal("expected non-empty Version")
		}
		if !info.HasH264 {
			t.Fatal("expected HasH264 == true")
		}
		if !info.HasH265 {
			t.Fatal("expected HasH265 == true")
		}
	})

	t.Run("invalid explicit path fails", func(t *testing.T) {
		_, err := ProbeFFmpeg(ctx, "/nonexistent/path/to/ffmpeg-does-not-exist")
		if err == nil {
			t.Fatal("expected error for invalid explicit path, got nil")
		}
	})
}
