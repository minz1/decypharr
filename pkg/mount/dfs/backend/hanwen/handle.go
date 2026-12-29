//go:build linux || (darwin && amd64)

package hanwen

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"syscall"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/sirrobot01/decypharr/internal/logger"
	"github.com/sirrobot01/decypharr/pkg/library"
	"github.com/sirrobot01/decypharr/pkg/mount/dfs/vfs"
)

var (
	_ = (fs.FileReader)((*Handle)(nil))
	_ = (fs.FileReleaser)((*Handle)(nil))
	_ = (fs.FileFlusher)((*Handle)(nil))
	_ = (fs.FileFsyncer)((*Handle)(nil))
)

// Handle implements file operations using the new DFS implementation.
type Handle struct {
	file       *File
	info       *library.FileInfo
	content    []byte
	streamFile vfs.File
	closed     atomic.Bool
	logger     *logger.RateLimitedEvent
}

// Read implements DFS streaming.
func (fh *Handle) Read(ctx context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	if fh.closed.Load() {
		return nil, syscall.EBADF
	}

	// Static content (e.g. version.txt): serve from the in-memory buffer.
	// Check this first — streamFile is nil for static files, so dereferencing
	// it below would panic.
	if len(fh.content) > 0 {
		data := fh.readFromStaticContent(off, int64(len(dest)))
		return fuse.ReadResultData(data), 0
	}

	if fh.streamFile == nil {
		return nil, syscall.EIO
	}

	if off >= fh.streamFile.Size() {
		return fuse.ReadResultData([]byte{}), 0
	}

	// Apply per-read timeout so a stalled download can't block this goroutine
	// (and therefore go-fuse's goroutine pool) indefinitely.
	readCtx, cancel := context.WithTimeout(ctx, ReadTimeout)
	defer cancel()

	n, err := fh.streamFile.ReadAtContext(readCtx, dest, off)
	// The kernel takes a short read as EOF and zero-fills the pages, so a short read inside the file must be an errno.
	if n == len(dest) || off+int64(n) >= fh.streamFile.Size() {
		return fuse.ReadResultData(dest[:n]), 0
	}
	if errors.Is(err, context.Canceled) {
		return nil, syscall.EINTR
	}
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	fh.logger.Warn().
		Err(err).
		Str("file", fh.info.Parent()+"/"+fh.info.Name()).
		Int64("offset", off).
		Int("read", n).
		Int("want", len(dest)).
		Msg("FUSE read failed")
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, syscall.ETIMEDOUT
	}
	return nil, readErrno(err)
}

func readErrno(err error) syscall.Errno {
	if errors.Is(err, syscall.ESTALE) {
		return syscall.ESTALE
	}
	return syscall.EIO
}

// readFromStaticContent handles static content.
func (fh *Handle) readFromStaticContent(offset, size int64) []byte {
	content := fh.content
	end := min(offset+size, int64(len(content)))
	if offset >= int64(len(content)) {
		return []byte{}
	}
	return content[offset:end]
}

// Release closes the file handle.
func (fh *Handle) Release(_ context.Context) syscall.Errno {
	if !fh.closed.CompareAndSwap(false, true) {
		return 0
	}

	if fh.streamFile != nil {
		_ = fh.streamFile.Close() // releases the cache item's open reference; never fails
	}

	return 0
}

func (fh *Handle) Flush(_ context.Context) syscall.Errno {
	return 0
}

func (fh *Handle) Fsync(_ context.Context, _ uint32) syscall.Errno {
	return 0
}
