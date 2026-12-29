package cgofuse

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/puzpuzpuz/xsync/v4"
	"github.com/rs/zerolog"
	"github.com/winfsp/cgofuse/fuse"

	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/logger"
	"github.com/sirrobot01/decypharr/pkg/library"
	"github.com/sirrobot01/decypharr/pkg/mount/dfs/config"
	"github.com/sirrobot01/decypharr/pkg/mount/dfs/vfs"
)

const (
	dirPerm  = 0o755
	filePerm = 0o644
	// statBlockSize is the unit of Stat_t.Blocks (and the advertised Blksize).
	statBlockSize = 512
	// statfsBlocks advertises a virtual 4 TiB volume of 4 KiB blocks, half free.
	statfsBlocks      = 1 << 30
	statfsFreeDivisor = 2
	// readTimeout bounds one read so a stalled download cannot wedge a
	// WinFsp/macFUSE worker thread.
	readTimeout = 120 * time.Second
	// fileDepth is the path depth (group/torrent or torrent/file) at which a
	// path can name a file.
	fileDepth = 2
)

// FS implements the cgofuse FileSystemInterface.
type FS struct {
	fuse.FileSystemBase // Embed base for default implementations

	vfs     *vfs.Manager
	config  *config.FuseConfig
	logger  zerolog.Logger
	readLog *logger.RateLimitedLogger

	// Handle management
	handles *HandleManager

	// ctx is the backend group's context, set before the host mounts; reads
	// derive their timeout from it so a stop cancels them.
	ctx context.Context
	// initialized is closed once by Init: the host's readiness signal.
	initialized chan struct{}
	initOnce    sync.Once
}

// NewFS creates a new cgofuse filesystem.
func NewFS(vfsManager *vfs.Manager, config *config.FuseConfig, log zerolog.Logger) *FS {
	return &FS{
		vfs:         vfsManager,
		config:      config,
		logger:      log,
		readLog:     logger.NewRateLimitedLogger(logger.WithLogger(log)),
		handles:     NewHandleManager(),
		initialized: make(chan struct{}),
	}
}

// Init is called when the filesystem is mounted.
func (f *FS) Init() {
	f.initOnce.Do(func() { close(f.initialized) })
}

// Destroy is called when the filesystem is unmounted.
func (f *FS) Destroy() {
	f.handles.CloseAll(func(handle *FileHandle) {
		f.releaseHandleResources(handle)
	})
}

// Statfs returns filesystem statistics.
func (f *FS) Statfs(_ string, stat *fuse.Statfs_t) int {
	stat.Bsize = 4096
	stat.Frsize = 4096
	stat.Blocks = statfsBlocks
	stat.Bfree = stat.Blocks / statfsFreeDivisor
	stat.Bavail = stat.Bfree
	stat.Files = 1000000
	stat.Ffree = 500000
	stat.Namemax = 255
	return 0
}

// Getattr returns file/directory attributes.
func (f *FS) Getattr(path string, stat *fuse.Stat_t, _ uint64) int {
	// Root directory
	if path == "/" {
		stat.Mode = fuse.S_IFDIR | dirPerm
		stat.Nlink = 2
		stat.Uid = f.config.UID
		stat.Gid = f.config.GID
		now := time.Now()
		t := fuse.NewTimespec(now)
		stat.Atim = t
		stat.Mtim = t
		stat.Ctim = t
		stat.Birthtim = t
		return 0
	}

	// Parse path to get torrent/file info
	info, err := f.getFileInfo(path)
	if err != nil {
		return -fuse.ENOENT
	}

	if info.IsDir() {
		stat.Mode = fuse.S_IFDIR | dirPerm
		stat.Nlink = 2
	} else {
		stat.Mode = fuse.S_IFREG | filePerm
		stat.Nlink = 1
		stat.Size = info.Size()
	}

	stat.Uid = f.config.UID
	stat.Gid = f.config.GID
	modTime := info.ModTime()
	t := fuse.NewTimespec(modTime)
	stat.Atim = t
	stat.Mtim = t
	stat.Ctim = t
	stat.Birthtim = t
	stat.Blksize = 512
	stat.Blocks = (stat.Size + statBlockSize - 1) / statBlockSize

	return 0
}

// Readdir reads directory contents.
func (f *FS) Readdir(
	path string,
	fill func(name string, stat *fuse.Stat_t, ofst int64) bool,
	_ int64,
	_ uint64,
) int {
	// Always add . and ..
	fill(".", nil, 0)
	fill("..", nil, 0)

	if path == "/" {
		// Root directory - list all torrents/entries
		entries := f.vfs.Library().GetEntries()
		for _, entry := range entries {
			fill(entry.Name(), f.entryStat(&entry), 0)
		}
		return 0
	}

	// Parse path to determine level
	parts := splitPath(path)
	if len(parts) == 0 {
		return -fuse.ENOENT
	}

	groupOrTorrent := parts[0]

	if len(parts) == 1 {
		// First level directory (e.g., /__all__, /__bad__, /torrents, /nzbs, or a direct torrent)
		_, children := f.vfs.Library().GetEntryChildren(groupOrTorrent)
		if children == nil {
			// Try as a direct torrent directory
			_, children = f.vfs.Library().GetTorrentChildren(groupOrTorrent)
		}
		for _, child := range children {
			fill(child.Name(), f.entryStat(&child), 0)
		}
		return 0
	}

	// Depth 2+: e.g., /__all__/torrentname or /__all__/torrentname/subfolder
	// The second part is the torrent name
	torrentName := parts[1]

	// get the torrent's children (files)
	_, children := f.vfs.Library().GetTorrentChildren(torrentName)
	for _, child := range children {
		fill(child.Name(), f.entryStat(&child), 0)
	}

	return 0
}

// entryStat creates a fuse.Stat_t for a FileInfo entry
// This is used by Readdir to provide file type information to clients like Samba.
func (f *FS) entryStat(info *library.FileInfo) *fuse.Stat_t {
	stat := &fuse.Stat_t{
		Uid:     f.config.UID,
		Gid:     f.config.GID,
		Blksize: statBlockSize,
	}

	modTime := info.ModTime()
	t := fuse.NewTimespec(modTime)
	stat.Atim = t
	stat.Mtim = t
	stat.Ctim = t
	stat.Birthtim = t

	if info.IsDir() {
		stat.Mode = fuse.S_IFDIR | dirPerm
		stat.Nlink = 2
	} else {
		stat.Mode = fuse.S_IFREG | filePerm
		stat.Nlink = 1
		stat.Size = info.Size()
		stat.Blocks = (stat.Size + statBlockSize - 1) / statBlockSize
	}

	return stat
}

// CreateEx is required by fuse.FileSystemOpenEx but this is a read-only filesystem.
func (f *FS) CreateEx(_ string, _ uint32, _ *fuse.FileInfo_t) int {
	return -fuse.EACCES
}

// openForWrite reports whether open flags ask for write access or to
// create, truncate or append. The flags are the host's FUSE values
// (fuse.O_*), which differ from package os's on Windows.
func openForWrite(flags int) bool {
	return flags&fuse.O_ACCMODE != fuse.O_RDONLY || flags&(fuse.O_APPEND|fuse.O_CREAT|fuse.O_TRUNC) != 0
}

// OpenEx opens a file with extended info (implements fuse.FileSystemOpenEx)
// This allows setting DirectIO which is critical for media playback on Windows.
func (f *FS) OpenEx(path string, fi *fuse.FileInfo_t) int {
	fi.Fh = ^uint64(0)

	if openForWrite(fi.Flags) {
		return -fuse.EACCES
	}

	info, err := f.getFileInfo(path)
	if err != nil {
		return -fuse.ENOENT
	}

	if info.IsDir() {
		return -fuse.EISDIR
	}

	var reader vfs.File

	// get reader/stream for remote files
	if info.IsRemote() {
		var getFileErr error
		reader, getFileErr = f.vfs.GetFile(info)
		if getFileErr != nil {
			f.logger.Error().Err(getFileErr).Str("path", path).Msg("Failed to get DFS stream file")
			return readErrno(getFileErr)
		}
	}

	// Enable DirectIO to bypass the Windows kernel cache manager.
	// Without this, WinFsp routes reads through cached I/O which expects
	// aligned reads and pre-fetches data in patterns that break streaming.
	fi.DirectIo = true

	// Create handle (reader/stream may be nil for non-remote files)
	fi.Fh = f.handles.Create(info, reader)
	return 0
}

// Open opens a file (fallback for non-OpenEx path).
func (f *FS) Open(path string, flags int) (int, uint64) {
	fi := fuse.FileInfo_t{Flags: flags}
	errc := f.OpenEx(path, &fi)
	return errc, fi.Fh
}

// Read reads from a file.
func (f *FS) Read(path string, buff []byte, off int64, fh uint64) int {
	handle := f.handles.Get(fh)
	if handle == nil {
		return -fuse.EBADF
	}

	// Check bounds
	if off >= handle.info.Size() {
		return 0 // EOF
	}

	// Adjust size if reading beyond EOF
	size := len(buff)
	if off+int64(size) > handle.info.Size() {
		size = int(handle.info.Size() - off)
	}

	// Static content (e.g. version.txt): serve from in-memory buffer. These
	// files have no reader because IsRemote() is false when content is set.
	if content := handle.info.Content(); len(content) > 0 {
		if off >= int64(len(content)) {
			return 0
		}
		end := min(off+int64(size), int64(len(content)))
		return copy(buff, content[off:end])
	}

	if handle.reader == nil {
		return -fuse.EIO
	}

	readCtx, cancel := context.WithTimeout(f.ctx, readTimeout)
	defer cancel()

	n, err := handle.reader.ReadAtContext(readCtx, buff[:size], off)
	// With DirectIo the reader gets a short read as is and takes it as EOF, so a short read inside the file must be an errno.
	if n == size {
		return n
	}
	switch {
	case errors.Is(err, syscall.EBADF):
		return -fuse.EBADF
	case errors.Is(err, context.Canceled):
		return -fuse.EINTR
	case err == nil:
		err = io.ErrUnexpectedEOF
	}
	f.readLog.Rate(path).Warn().
		Err(err).
		Str("file", path).
		Int64("offset", off).
		Int("read", n).
		Int("want", size).
		Msg("FUSE read failed")
	if errors.Is(err, context.DeadlineExceeded) {
		return -fuse.ETIMEDOUT
	}
	return readErrno(err)
}

func readErrno(err error) int {
	if errors.Is(err, syscall.ESTALE) {
		return -fuse.ENOENT
	}
	return -fuse.EIO
}

// Release closes a file handle.
func (f *FS) Release(_ string, fh uint64) int {
	// Take makes the release exactly-once even when the kernel's Release
	// races Destroy's CloseAll.
	if handle, ok := f.handles.Take(fh); ok {
		f.releaseHandleResources(handle)
	}
	return 0
}

// Opendir opens a directory.
func (f *FS) Opendir(path string) (int, uint64) {
	if path == "/" {
		return 0, 0
	}

	info, err := f.getFileInfo(path)
	if err != nil {
		return -fuse.ENOENT, ^uint64(0)
	}

	if !info.IsDir() {
		return -fuse.ENOTDIR, ^uint64(0)
	}

	return 0, 0
}

// Releasedir closes a directory.
func (f *FS) Releasedir(_ string, _ uint64) int {
	return 0
}

// Flush is called when a file descriptor is closed.
func (f *FS) Flush(_ string, _ uint64) int {
	return 0
}

// Fsync synchronizes file contents.
func (f *FS) Fsync(_ string, _ bool, _ uint64) int {
	return 0
}

// Unlink removes a file.
func (f *FS) Unlink(path string) int {
	parts := splitPath(path)
	if len(parts) < fileDepth {
		return -fuse.EPERM
	}

	info, err := f.getFileInfo(path)
	if err != nil {
		return -fuse.ENOENT
	}

	if info.IsDir() {
		return -fuse.EISDIR
	}

	if removeEntryErr := f.vfs.Remove(f.ctx, info); removeEntryErr != nil {
		f.logger.Error().Err(removeEntryErr).Str("file", info.Name()).Msg("Failed to remove file")
		return removeErrno(removeEntryErr)
	}

	return 0
}

// Rmdir removes a directory.
func (f *FS) Rmdir(path string) int {
	parts := splitPath(path)
	if len(parts) < 1 {
		return -fuse.EPERM
	}

	info, err := f.getFileInfo(path)
	if err != nil {
		return -fuse.ENOENT
	}

	if !info.IsDir() {
		return -fuse.ENOTDIR
	}

	if removeEntryErr := f.vfs.Remove(f.ctx, info); removeEntryErr != nil {
		f.logger.Error().Err(removeEntryErr).Str("dir", info.Name()).Msg("Failed to remove directory")
		return removeErrno(removeEntryErr)
	}

	return 0
}

func removeErrno(err error) int {
	if errors.Is(err, runtime.ErrItemInUse) {
		return -fuse.EBUSY
	}
	return -fuse.EIO
}

// Access checks file access permissions
// This is a no-op - returning EACCES for write checks causes Windows media
// players to refuse to open files even for reading.
func (f *FS) Access(_ string, _ uint32) int {
	return 0
}

// getFileInfo resolves a path to FileInfo.
func (f *FS) getFileInfo(path string) (*library.FileInfo, error) {
	parts := splitPath(path)
	if len(parts) == 0 {
		return nil, os.ErrNotExist
	}

	name := parts[0]

	// Check if it's a top-level entry (from GetEntries)
	if len(parts) == 1 {
		// First check if it's one of the special directories or version.txt
		entries := f.vfs.Library().GetEntries()
		for _, entry := range entries {
			if entry.Name() == name {
				// Return a copy to avoid modifying the original
				info := entry
				return &info, nil
			}
		}
		// Not found in root entries, try as a torrent in one of the groups
		return f.vfs.Library().GetTorrentEntry(name)
	}

	// Depth 2: could be a torrent inside __all__, or a file inside a torrent
	if len(parts) == fileDepth {
		groupOrTorrent := parts[0]
		entryName := parts[1]

		// Check if first part is a special group (__all__, __bad__, torrents, nzbs)
		_, children := f.vfs.Library().GetEntryChildren(groupOrTorrent)
		for _, child := range children {
			if child.Name() == entryName {
				info := child
				return &info, nil
			}
		}

		// Otherwise treat first part as torrent name and second as filename
		return f.vfs.Library().GetTorrentFile(groupOrTorrent, entryName)
	}

	// Depth 3+: file within a torrent inside a group
	// Path: /group/torrent/file
	torrentName := parts[1]
	filename := strings.Join(parts[2:], "/")
	return f.vfs.Library().GetTorrentFile(torrentName, filename)
}

// splitPath splits a path into components.
func splitPath(path string) []string {
	path = strings.Trim(path, "/")
	if path == "" {
		return nil
	}
	return strings.Split(path, "/")
}

func (f *FS) releaseHandleResources(handle *FileHandle) {
	if handle == nil {
		return
	}

	// The reader stays set: a Read racing this release sees a closed file
	// and fails cleanly instead of racing a nil write.
	if handle.reader != nil {
		if err := handle.reader.Close(); err != nil && !customerror.IsSilentError(err) {
			f.logger.Debug().Err(err).Msg("Failed to close VFS reader")
		}
	}
}

// HandleManager manages file handles.
type HandleManager struct {
	handles *xsync.Map[uint64, *FileHandle]
	nextFH  atomic.Uint64
}

// FileHandle represents an open file.
type FileHandle struct {
	info   *library.FileInfo
	reader vfs.File
}

// NewHandleManager creates a new handle manager.
func NewHandleManager() *HandleManager {
	hm := &HandleManager{
		handles: xsync.NewMap[uint64, *FileHandle](),
	}
	hm.nextFH.Store(1)
	return hm
}

// Create creates a new handle.
func (h *HandleManager) Create(info *library.FileInfo, reader vfs.File) uint64 {
	// One atomic step: a Load-then-Add pair hands concurrent opens the same
	// ID, and the second Store silently orphans the first handle's reader.
	fh := h.nextFH.Add(1) - 1
	h.handles.Store(fh, &FileHandle{
		info:   info,
		reader: reader,
	})
	return fh
}

// Get returns a handle by ID.
func (h *HandleManager) Get(fh uint64) *FileHandle {
	fhi, ok := h.handles.Load(fh)
	if !ok {
		return nil
	}
	return fhi
}

// Take removes a handle and returns it. Only one caller ever gets a given
// handle back, so its resources are released exactly once.
func (h *HandleManager) Take(fh uint64) (*FileHandle, bool) {
	return h.handles.LoadAndDelete(fh)
}

// CloseAll closes all handles.
func (h *HandleManager) CloseAll(cleanup func(*FileHandle)) {
	h.handles.Range(func(key uint64, _ *FileHandle) bool {
		if handle, ok := h.Take(key); ok && cleanup != nil {
			cleanup(handle)
		}
		return true
	})
}

// Interface assertions.
var (
	_ fuse.FileSystemInterface = (*FS)(nil)
	_ fuse.FileSystemOpenEx    = (*FS)(nil)
)
