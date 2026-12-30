package vfs

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"time"

	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/pkg/library"
	"github.com/sirrobot01/decypharr/pkg/library/link"
)

// streamSource is the narrow interface DirectStreamFile needs from library.Library.
// Keeping it minimal lets tests inject a fake without wiring the full library.
type streamSource interface {
	OpenStream(
		ctx context.Context,
		entry *library.Entry,
		filename string,
		offset int64,
		client string,
	) (library.StreamReader, error)
}

// DirectStreamFile serves reads straight from the debrid network without
// writing to disk. Used when the cache is at capacity so new file opens
// degrade gracefully instead of returning EIO once the partition fills.
type DirectStreamFile struct {
	src      streamSource
	entry    *library.Entry
	filename string
	size     int64
	retries  int
	closed   atomic.Bool
}

func newDirectStreamFile(
	src streamSource,
	entry *library.Entry,
	filename string,
	size int64,
	retries int,
) *DirectStreamFile {
	return &DirectStreamFile{
		src:      src,
		entry:    entry,
		filename: filename,
		size:     size,
		retries:  retries,
	}
}

func (f *DirectStreamFile) Size() int64 { return f.size }

func (f *DirectStreamFile) Close() error {
	f.closed.Swap(true)
	return nil
}

// ReadAtContext fetches [off, off+len(p)) directly from the debrid network,
// retrying up to f.retries times on transient failures. The context deadline
// (ReadTimeout on the FUSE side) acts as the hard cap.
func (f *DirectStreamFile) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if f.closed.Load() {
		return 0, io.ErrClosedPipe
	}
	if off >= f.size {
		return 0, io.EOF
	}
	if end := off + int64(len(p)); end > f.size {
		p = p[:f.size-off]
	}

	var lastErr error
	for attempt := 0; attempt <= f.retries; attempt++ {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt) * 150 * time.Millisecond):
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}

		reader, err := f.src.OpenStream(ctx, f.entry, f.filename, off, "DFS-direct")
		if err == nil {
			var n int
			n, err = io.ReadFull(reader, p)
			_ = reader.Close()
			if err == nil {
				return n, nil
			}
		}
		// A session that spent its recovery budget already retried and
		// rotated the link; reopening would run that whole cycle again.
		if isPermanentReadError(err) || library.RecoverySpent(err) {
			return 0, err
		}
		lastErr = err
	}
	return 0, lastErr
}

func isPermanentReadError(err error) bool {
	if customErr, ok := errors.AsType[*customerror.Error](err); ok && customErr.IsPermanent() {
		return true
	}
	lerr := link.GetLinkError(err)
	return lerr != nil && lerr.IsPermanent()
}
