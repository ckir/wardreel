package segment

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
)

// bigRecording writes 20 groups of 900 pictures with the smallest slot, so
// that the index cannot fit it. With allKeys every picture is a keyframe.
func bigRecording(t *testing.T, allKeys bool) Info {
	t.Helper()
	w, infos := newWriter(t, time.Hour)
	w.Slot = MinSlot
	p := testParams(t)
	dts := int64(0)
	for range 20 {
		units := gop(dts, 900)
		if allKeys {
			for i := range units {
				units[i].NALUs = [][]byte{{0x65, 0x88, 0x80}}
				units[i].Keyframe = true
			}
		}
		put(t, w, p, units)
		dts += 900 * (media.ClockRate / 10)
	}
	closeWriter(t, w)
	return (*infos)[0]
}

func noTmp(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path + TmpSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary file left behind: %v", err)
	}
}

func plenty(string) (uint64, error) { return 1 << 40, nil }

// An index that does not fit the slot is handled by rewriting the file into
// the finished layout with no unused box (spec section 6.8).
func TestRewriteWhenTheIndexDoesNotFit(t *testing.T) {
	for _, allKeys := range []bool{false, true} {
		info := bigRecording(t, allKeys)
		r := info.Record
		before, _ := os.ReadFile(info.Path)
		if err := FinaliseOrRewrite(context.Background(), info.Path, r, plenty); err != nil {
			t.Fatal(err)
		}
		noTmp(t, info.Path)
		b, _ := os.ReadFile(info.Path)
		top := topLevel(t, b)
		if got := types(top); !equalStrings(got, []string{"ftyp", "moov", "mdat"}) {
			t.Fatalf("all keyframes %v: boxes %v, want ftyp, moov, mdat", allKeys, got)
		}
		if top[1].size <= r.SlotSize {
			t.Fatalf("index of %d bytes would have fitted the %d-byte slot", top[1].size, r.SlotSize)
		}
		mdat := top[2]
		if mdat.hdr != 16 || !bytes.Equal(b[mdat.payloadStart():], before[r.MoovAt():]) {
			t.Fatal("the mdat does not hold the first moov and the fragments as written")
		}
	}
}

func TestRewriteNeedsFreeSpace(t *testing.T) {
	info := bigRecording(t, false)
	before, _ := os.ReadFile(info.Path)
	little := func(string) (uint64, error) { return uint64(len(before)) / 2, nil }
	err := FinaliseOrRewrite(context.Background(), info.Path, info.Record, little)
	if !errors.Is(err, ErrNoSpace) {
		t.Fatalf("err = %v, want ErrNoSpace", err)
	}
	after, _ := os.ReadFile(info.Path)
	if !bytes.Equal(before, after) {
		t.Fatal("the file was changed")
	}
	noTmp(t, info.Path)
	// It succeeds on a later try, once there is space.
	if err = FinaliseOrRewrite(context.Background(), info.Path, info.Record, plenty); err != nil {
		t.Fatal(err)
	}
}

// A rewrite can be abandoned (retention does this at the free-space floor):
// the temporary file goes and the segment is left as it was.
func TestCancelledRewriteLeavesTheFileAsItWas(t *testing.T) {
	info := bigRecording(t, false)
	before, _ := os.ReadFile(info.Path)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Rewrite(ctx, info.Path, info.Record, plenty); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	after, _ := os.ReadFile(info.Path)
	if !bytes.Equal(before, after) {
		t.Fatal("the file was changed")
	}
	noTmp(t, info.Path)
}

// DiskFree reports the free space of a real folder, and fails for one that
// does not exist.
func TestDiskFree(t *testing.T) {
	n, err := DiskFree(t.TempDir())
	if err != nil || n == 0 {
		t.Fatalf("DiskFree of a temporary folder = %d, %v", n, err)
	}
	if _, err := DiskFree(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("no error for a folder that does not exist")
	}
}

// A source that ends before the bytes the copy needs is an error, so that a
// rewrite never puts a shorter file in place of the original.
func TestCopyRefusesAShortSource(t *testing.T) {
	err := copyCtx(context.Background(), io.Discard, bytes.NewReader(make([]byte, 10)), 20)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("copy of 10 bytes where 20 were wanted: %v", err)
	}
	if err := copyCtx(context.Background(), io.Discard, bytes.NewReader(make([]byte, 20)), 20); err != nil {
		t.Fatalf("copy of the 20 bytes wanted: %v", err)
	}
}
