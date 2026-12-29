//go:build linux || (darwin && amd64)

package hanwen

import (
	"context"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/sirrobot01/decypharr/internal/logger"
	"github.com/sirrobot01/decypharr/pkg/library"
	"github.com/sirrobot01/decypharr/pkg/mount/dfs/config"
	"github.com/sirrobot01/decypharr/pkg/mount/dfs/vfs"
)

// File implements a FUSE file with RFS streaming.
type File struct {
	fs.Inode

	config *config.FuseConfig
	rl     *logger.RateLimitedLogger
	info   atomic.Pointer[library.FileInfo]
	vfs    *vfs.Manager
}

var (
	_ = (fs.NodeOpener)((*File)(nil))
	_ = (fs.NodeGetattrer)((*File)(nil))
)

// NewFile creates a new file.
func NewFile(
	vfsManager *vfs.Manager,
	config *config.FuseConfig,
	info *library.FileInfo,
	rl *logger.RateLimitedLogger,
) *File {
	file := &File{
		config: config,
		rl:     rl,
		vfs:    vfsManager,
	}
	file.info.Store(info)
	return file
}

func (f *File) updateInfo(info *library.FileInfo) {
	f.info.Store(info)
}

func (f *File) modTime(info *library.FileInfo) time.Time {
	if modTime := info.ModTime(); !modTime.IsZero() {
		return modTime
	}
	return time.Unix(0, 0)
}

func (f *File) infoForHandle(fh fs.FileHandle) *library.FileInfo {
	if handle, ok := fh.(*Handle); ok && handle.info != nil {
		return handle.info
	}
	return f.info.Load()
}

// Getattr returns file attributes.
func (f *File) Getattr(_ context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	info := f.infoForHandle(fh)
	if info == nil {
		return syscall.EIO
	}

	modTime := unixSeconds(f.modTime(info))
	out.Mode = filePerm | fuse.S_IFREG
	out.Size = nonNegative(info.Size())
	out.Nlink = 1 // Files always have 1 link (themselves)
	out.Blksize = 4096
	out.Blocks = (nonNegative(info.Size()) + statBlockSize - 1) / statBlockSize
	out.Uid = f.config.UID
	out.Gid = f.config.GID
	out.Atime = modTime
	out.Mtime = modTime
	out.Ctime = modTime
	out.AttrValid = uint64(AttrTimeout.Seconds())
	return 0
}

// Open creates file handle with VFS or DFS based on configuration
// Reader is created eagerly here instead of lazily in Read() to surface errors early.
func (f *File) Open(_ context.Context, _ uint32) (fs.FileHandle, uint32, syscall.Errno) {
	info := f.info.Load()
	if info == nil {
		return nil, 0, syscall.EIO
	}
	content := info.Content()
	log := f.rl.Rate(info.Parent() + "/" + info.Name())

	var reader vfs.File
	if info.IsRemote() && len(content) == 0 {
		var err error
		reader, err = f.vfs.GetFile(info)
		if err != nil {
			log.Error().Err(err).Str("file", info.Name()).Msg("Failed to get reader at open")
			return nil, 0, readErrno(err)
		}
	}

	fh := &Handle{
		file:       f,
		info:       info,
		content:    content,
		streamFile: reader,
		logger:     log,
	}
	return fh, 0, 0
}
