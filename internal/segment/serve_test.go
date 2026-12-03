package segment

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestValidateOpenHeadAndModifiedHead(t *testing.T) {
	// Valid open file created by Writer passes ValidateOpenHead.
	openPath, openBytes, rec, _ := written(t)
	if err := ValidateOpenHead(openPath); err != nil {
		t.Fatalf("ValidateOpenHead(open): %v", err)
	}

	// After Finalise, ValidateOpenHead must fail.
	finPath := filepath.Join(t.TempDir(), "finalised.mp4")
	if err := os.WriteFile(finPath, openBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Finalise(finPath, rec); err != nil {
		t.Fatal(err)
	}
	if err := ValidateOpenHead(finPath); err == nil {
		t.Fatal("ValidateOpenHead(finalised) = nil, want error")
	}

	// After Rewrite, ValidateOpenHead must fail.
	rewPath := filepath.Join(t.TempDir(), "rewritten.mp4")
	if err := os.WriteFile(rewPath, openBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Rewrite(context.Background(), rewPath, rec, nil); err != nil {
		t.Fatal(err)
	}
	if err := ValidateOpenHead(rewPath); err == nil {
		t.Fatal("ValidateOpenHead(rewritten) = nil, want error")
	}

	// Corrupted/modified heads and short/truncated files must fail.
	F, S := rec.FtypSize, rec.SlotSize
	mutations := []struct {
		name string
		make func() []byte
	}{
		{
			name: "missing ftyp",
			make: func() []byte { return []byte("not-mp4") },
		},
		{
			name: "empty file",
			make: func() []byte { return nil },
		},
		{
			name: "truncated before 16-byte free",
			make: func() []byte { return append([]byte(nil), openBytes[:F+S+8]...) },
		},
		{
			name: "truncated moov",
			make: func() []byte { return append([]byte(nil), openBytes[:F+S+16+12]...) },
		},
		{
			name: "modified ftyp major brand",
			make: func() []byte {
				b := append([]byte(nil), openBytes...)
				copy(b[8:12], "isom")
				return b
			},
		},
		{
			name: "unexpected ftyp compatible brand",
			make: func() []byte {
				b := append([]byte(nil), openBytes...)
				copy(b[16:20], "badb")
				return b
			},
		},
		{
			name: "ftyp size zero",
			make: func() []byte {
				b := append([]byte(nil), openBytes...)
				binary.BigEndian.PutUint32(b[0:4], 0)
				return b
			},
		},
		{
			name: "slot box not free",
			make: func() []byte {
				b := append([]byte(nil), openBytes...)
				copy(b[F+4:F+8], "moov")
				return b
			},
		},
		{
			name: "16-byte free box size changed",
			make: func() []byte {
				b := append([]byte(nil), openBytes...)
				binary.BigEndian.PutUint32(b[F+S:F+S+4], 24)
				return b
			},
		},
		{
			name: "16-byte free box type changed to mdat",
			make: func() []byte {
				b := append([]byte(nil), openBytes...)
				copy(b[F+S+4:F+S+8], "mdat")
				return b
			},
		},
		{
			name: "box after 16-byte free is not moov",
			make: func() []byte {
				b := append([]byte(nil), openBytes...)
				copy(b[F+S+16+4:F+S+16+8], "mdat")
				return b
			},
		},
	}

	dir := t.TempDir()
	for i, tc := range mutations {
		p := filepath.Join(dir, time.Now().Format("150405")+"-"+string(rune('a'+i))+".mp4")
		if err := os.WriteFile(p, tc.make(), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := ValidateOpenHead(p); err == nil {
			t.Errorf("%s: ValidateOpenHead = nil, want error", tc.name)
		}
	}

	if err := ValidateOpenHead(filepath.Join(dir, "does-not-exist.mp4")); err == nil {
		t.Fatal("ValidateOpenHead(missing) = nil, want error")
	}
}

func TestOpenForReadAllowsDeleteWhileOpen(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "segment.mp4")
	payload := bytes.Repeat([]byte("wardreel-delete-share-test-"), 256)
	if err := os.WriteFile(p, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	f, err := OpenForRead(p)
	if err != nil {
		t.Fatalf("OpenForRead: %v", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
	}()

	// Read initial chunk before unlinking.
	first := make([]byte, 64)
	if _, err := io.ReadFull(f, first); err != nil {
		t.Fatalf("read initial chunk: %v", err)
	}
	if !bytes.Equal(first, payload[:64]) {
		t.Fatal("initial chunk mismatch")
	}

	// Delete the file while the read handle is still open (critical on Windows).
	if err := os.Remove(p); err != nil {
		t.Fatalf("os.Remove while open: %v", err)
	}

	// Remaining bytes must still be readable from the open handle.
	rest, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read remaining after remove: %v", err)
	}
	if !bytes.Equal(rest, payload[64:]) {
		t.Fatalf("remaining bytes mismatch: got %d, want %d", len(rest), len(payload)-64)
	}

	if err := f.Close(); err != nil {
		t.Fatalf("close after remove: %v", err)
	}
	closed = true
}

func TestValidateOpenHeadFilePreservesOffset(t *testing.T) {
	openPath, openBytes, rec, _ := written(t)
	f, err := OpenForRead(openPath)
	if err != nil {
		t.Fatalf("OpenForRead: %v", err)
	}
	defer f.Close()

	const wantOffset = int64(17)
	if _, err := f.Seek(wantOffset, io.SeekStart); err != nil {
		t.Fatalf("Seek(%d): %v", wantOffset, err)
	}
	if err := ValidateOpenHeadFile(f); err != nil {
		t.Fatalf("ValidateOpenHeadFile(open): %v", err)
	}
	gotOffset, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		t.Fatalf("Seek(SeekCurrent): %v", err)
	}
	if gotOffset != wantOffset {
		t.Fatalf("file offset after ValidateOpenHeadFile = %d, want %d", gotOffset, wantOffset)
	}
	rest, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("ReadAll from offset: %v", err)
	}
	if !bytes.Equal(rest, openBytes[wantOffset:]) {
		t.Fatalf("remaining bytes mismatch after ValidateOpenHeadFile")
	}

	// Finalised file opened as *os.File must fail ValidateOpenHeadFile.
	finPath := filepath.Join(t.TempDir(), "finalised.mp4")
	if err := os.WriteFile(finPath, openBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Finalise(finPath, rec); err != nil {
		t.Fatal(err)
	}
	ff, err := OpenForRead(finPath)
	if err != nil {
		t.Fatalf("OpenForRead(finalised): %v", err)
	}
	defer ff.Close()
	if err := ValidateOpenHeadFile(ff); err == nil {
		t.Fatal("ValidateOpenHeadFile(finalised) = nil, want error")
	}
}
