package transfer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/pspenano/reel/internal/display"
	"github.com/pspenano/reel/internal/fault"
	"github.com/pspenano/reel/internal/safefs"
	"golang.org/x/sys/unix"
)

// Hide os.File.WriteTo so each read is bounded even when a disk is very slow.
type interruptible struct {
	ctx context.Context
	r   io.Reader
}

func (r interruptible) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func comparePrefix(ctx context.Context, full, partial *os.File, n int64) error {
	a, b := make([]byte, bufSize), make([]byte, bufSize)
	for off := int64(0); off < n; {
		if err := ctx.Err(); err != nil {
			return err
		}
		size := min(n-off, int64(bufSize))
		if _, err := full.ReadAt(a[:size], off); err != nil {
			return err
		}
		if _, err := partial.ReadAt(b[:size], off); err != nil {
			return err
		}
		if !bytes.Equal(a[:size], b[:size]) {
			return fmt.Errorf("partial differs from verified content: %s", partial.Name())
		}
		off += size
	}
	return nil
}

// Select only a locally attested stage for this exact transfer. Missing or
// legacy records never grant write access. Reject ambiguous resumptions.
func (o Options) candidate(dir *os.File, src, dest string) (intent, int64, error) {
	var match intent
	var size int64
	if !o.Resume {
		return match, 0, nil
	}
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return match, 0, err
	}
	for _, e := range entries {
		id, ok := strings.CutPrefix(e.Name(), stagePrefix)
		if !ok {
			continue
		}
		j, err := o.readIntent(dir, id)
		if err != nil || j.Destination != dest || j.Source != src {
			continue
		}
		if j.SourceUUID != o.SourceUUID {
			return match, 0, fmt.Errorf("resume source volume changed: %s", src)
		}
		if match.ID != "" {
			return match, 0, fmt.Errorf("multiple partial transfers for %s; inspect with reel cleanup", dest)
		}
		f, err := j.openStage(dir, unix.O_RDONLY)
		if err != nil {
			return match, 0, err
		}
		info, err := f.Stat()
		f.Close()
		if err != nil {
			return match, 0, err
		}
		if info.Size() > j.Size {
			return match, 0, fmt.Errorf("oversized stage for %s", dest)
		}
		match, size = j, info.Size()
	}
	return match, size, nil
}

// Remaining is for batch space accounting only. Recheck under the per-copy
// lock and validate every prefix byte before appending.
func (o Options) Remaining(src, dest string, size int64) (int64, error) {
	if !o.Resume {
		return size, nil
	}
	dir, err := safefs.OpenDir(filepath.Dir(dest), false)
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	j, n, err := o.candidate(dir, src, dest)
	if err != nil {
		return 0, err
	}
	if j.ID != "" && j.Size != size {
		return 0, fmt.Errorf("resume size conflict: %s", src)
	}
	return size - n, nil
}

func (o Options) prepare(ctx context.Context, dir, in *os.File, r *Result) (*os.File, intent, int64, error) {
	j, offset, err := o.candidate(dir, in.Name(), r.DestPath)
	if err != nil {
		return nil, j, 0, err
	}
	if j.ID != "" && (j.SHA256 != r.SHA256 || j.Size != r.Bytes) {
		return nil, j, 0, fmt.Errorf("resume source conflict: %s", in.Name())
	}
	if err = PreflightSpace(dir.Name(), r.Bytes-offset); err != nil {
		return nil, j, 0, err
	}
	if err = ctx.Err(); err != nil {
		return nil, j, 0, err
	}
	if err = fault.Check("stage-create"); err != nil {
		return nil, j, 0, err
	}
	if err = safefs.CheckExclusive(dir); err != nil {
		return nil, j, 0, err
	}
	if j.ID == "" {
		out, err := safefs.Fresh(dir, stagePrefix)
		if err != nil {
			return nil, j, 0, err
		}
		j, err = o.begin(dir, out, in.Name(), r)
		if err != nil {
			out.Close()
			return nil, j, 0, err
		}
		return out, j, 0, nil
	}
	out, err := j.openStage(dir, unix.O_RDWR|unix.O_APPEND)
	if err != nil {
		return nil, j, 0, err
	}
	info, err := out.Stat()
	if err == nil && info.Size() != offset {
		err = fmt.Errorf("stage size changed")
	}
	if err == nil {
		display.Info("Checking %s of saved data for %s", display.Bytes(offset), filepath.Base(r.DestPath))
		err = comparePrefix(ctx, in, out, offset)
	}
	if err == nil {
		err = o.check()
	}
	if err == nil {
		current, e := o.readIntent(dir, j.ID)
		if e != nil {
			err = e
		} else if current != j {
			err = fmt.Errorf("resume journal changed")
		}
	}
	if err == nil {
		err = safefs.CheckNamed(out, info)
	}
	if err != nil {
		out.Close()
		return nil, j, 0, err
	}
	display.Info("Resuming at byte %d of %d", offset, r.Bytes)
	return out, j, offset, nil
}

// Only a freshly created, still-incomplete file can be discarded on Ctrl+C.
// Resumable sessions deliberately retain their stage, including on a first run.
func (o Options) cancelCopy(dir, in, out *os.File, before os.FileInfo, j intent, copied int64) error {
	if o.Resume || copied >= j.Size || o.ReceiptDir == "" {
		return fmt.Errorf("%w; stage retained at %s", context.Canceled, out.Name())
	}
	err := o.discardIncomplete(dir, in, out, before, j, copied)
	if err != nil {
		return errors.Join(context.Canceled, fmt.Errorf("could not clean up %s: %w", out.Name(), err))
	}
	return fmt.Errorf("%w; removed incomplete transfer (%s)", context.Canceled, display.Bytes(copied))
}

func (o Options) discardIncomplete(dir, in, out *os.File, before os.FileInfo, j intent, copied int64) error {
	if err := o.check(); err != nil {
		return err
	}
	current, err := o.readIntent(dir, j.ID)
	if err != nil {
		return err
	}
	if current != j {
		return fmt.Errorf("transfer records changed")
	}
	if err = safefs.CheckNamed(in, before); err != nil {
		return err
	}
	info, err := out.Stat()
	if err != nil {
		return err
	}
	if info.Size() != copied {
		return fmt.Errorf("unexpected partial size")
	}
	if err = safefs.RemoveOwned(dir, out, info); err != nil {
		return err
	}
	return o.retire(dir, j)
}
