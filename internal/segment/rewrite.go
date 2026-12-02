package segment

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// ErrNoSpace is returned by Rewrite when the folder has less free space than
// the new file needs. Like any failed try, it leaves the segment
// unfinalised.
var ErrNoSpace = errors.New("segment: not enough free space to rewrite")

// FreeSpace reports how many bytes can still be written in a folder.
type FreeSpace func(dir string) (uint64, error)

// TmpSuffix is added to a segment's name for the file a rewrite builds.
const TmpSuffix = ".tmp"

// rewriteIndex builds the index for a rewritten file. The data moves by the
// difference between the index and the slot, and that difference depends on
// whether 64-bit offsets are needed, so it is settled by repeating.
func rewriteIndex(r *Record) ([]byte, error) {
	moov, err := BuildIndex(r, 0)
	if err != nil {
		return nil, err
	}
	for range 3 {
		next, err := BuildIndex(r, int64(len(moov))-r.SlotSize)
		if err != nil {
			return nil, err
		}
		if len(next) == len(moov) {
			return next, nil
		}
		moov = next
	}
	return nil, fmt.Errorf("segment: rewritten index size does not settle")
}

// Rewrite turns a segment whose index does not fit its slot into an ordinary
// MP4 of the finished layout without an unused box: ftyp, the index, then
// one 64-bit mdat holding everything from the first moov to the end of the
// old file, copied byte for byte (spec section 6.8). The new file is built
// beside the old one under the name with TmpSuffix added, synced, and
// renamed over it after the old file is closed; on any error, or when ctx is
// cancelled, the temporary file is deleted and the segment is left as it
// was.
func Rewrite(ctx context.Context, path string, r *Record, free FreeSpace) error {
	moov, err := rewriteIndex(r)
	if err != nil {
		return err
	}
	body := r.End - r.MoovAt()
	size := r.FtypSize + int64(len(moov)) + 16 + body
	if free != nil {
		n, err := free(filepath.Dir(path))
		if err != nil {
			return fmt.Errorf("segment: %w", err)
		}
		if n < uint64(size) {
			return fmt.Errorf("%w: %d bytes free, %d needed", ErrNoSpace, n, size)
		}
	}
	tmp := path + TmpSuffix
	if err = build(ctx, path, tmp, r, moov, body); err != nil {
		if rerr := os.Remove(tmp); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			err = errors.Join(err, rerr)
		}
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		err = fmt.Errorf("segment: %w", err)
		if rerr := os.Remove(tmp); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			err = errors.Join(err, rerr)
		}
		return err
	}
	syncDir(filepath.Dir(path))
	return nil
}

// build writes the rewritten file to tmp and syncs it. The source is closed
// before it returns.
func build(ctx context.Context, path, tmp string, r *Record, moov []byte, body int64) error {
	src, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("segment: %w", err)
	}
	defer src.Close()
	st, err := src.Stat()
	if err != nil {
		return fmt.Errorf("segment: %w", err)
	}
	if st.Size() != r.End {
		return fmt.Errorf("segment: file is %d bytes, the record says %d", st.Size(), r.End)
	}
	dst, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("segment: %w", err)
	}
	head := append(append(finishedFtyp(r.FtypSize), moov...), mdat64Header(16+body)...)
	if _, err = dst.Write(head); err == nil {
		err = copyCtx(ctx, dst, io.NewSectionReader(src, r.MoovAt(), body), body)
	}
	if err == nil {
		err = dst.Sync()
	}
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("segment: %w", err)
	}
	return nil
}

// copyCtx copies want bytes in pieces, stopping when ctx is cancelled. A
// source that ends sooner is an error: the copy would be a shorter file.
func copyCtx(ctx context.Context, dst io.Writer, src io.Reader, want int64) error {
	buf := make([]byte, 1<<20)
	var copied int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return werr
			}
			copied += int64(n)
		}
		if err == io.EOF {
			if copied != want {
				return fmt.Errorf("%w: %d of %d bytes", io.ErrUnexpectedEOF, copied, want)
			}
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// syncDir makes a rename durable where the system allows a folder to be
// synced. Windows does not, and the error is ignored there and elsewhere:
// the rename has happened either way.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
}

// FinaliseOrRewrite finalises a segment in place, or rewrites it when its
// index does not fit the slot.
func FinaliseOrRewrite(ctx context.Context, path string, r *Record, free FreeSpace) error {
	err := Finalise(path, r)
	if errors.Is(err, ErrNoFit) {
		err = Rewrite(ctx, path, r, free)
	}
	return err
}
