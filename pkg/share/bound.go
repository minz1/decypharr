package share

import (
	"context"
	"io"
	"io/fs"
	"strings"

	"github.com/sirrobot01/facetfs"

	"github.com/sirrobot01/decypharr/pkg/library"
)

// boundFS wraps a share filesystem (including facetcache) so every open file
// handle stays bound to the item, file ID, and size resolved at OpenFile. If
// the path is deleted or replaced by another release before or during a read,
// the handle fails with [fs.ErrNotExist] instead of letting a path-based cache
// reopen and serve the replacement item's bytes.
type boundFS struct {
	facetfs.FileSystem

	catalog *library.Library
}

func newBoundFS(fsys facetfs.FileSystem, catalog *library.Library) facetfs.FileSystem {
	if catalog == nil {
		return fsys
	}
	return &boundFS{FileSystem: fsys, catalog: catalog}
}

func (b *boundFS) OpenFile(ctx context.Context, name string, flag int, perm fs.FileMode) (facetfs.File, error) {
	want, bound := b.lookupIdentity(name)
	f, err := b.FileSystem.OpenFile(ctx, name, flag, perm)
	if err != nil {
		return nil, err
	}
	if !bound {
		return f, nil
	}
	if !want.matches(b.catalog) {
		_ = f.Close()
		return nil, &fs.PathError{Op: opOpen, Path: name, Err: fs.ErrNotExist}
	}
	bf := &boundFile{File: f, catalog: b.catalog, path: name, want: want}
	if ra, ok := f.(io.ReaderAt); ok {
		return &boundReaderAtFile{boundFile: bf, readerAt: ra}, nil
	}
	return bf, nil
}

func (b *boundFS) lookupIdentity(name string) (fileIdentity, bool) {
	segments, err := absolute(name)
	if err != nil || len(segments) <= torrentDepth {
		return fileIdentity{}, false
	}
	folder := segments[1]
	fileName := strings.Join(segments[2:], "/")
	info, lookupErr := b.catalog.GetTorrentFile(folder, fileName)
	if lookupErr != nil || info == nil || info.IsDir() {
		return fileIdentity{}, false
	}
	return fileIdentity{
		folder: folder,
		name:   fileName,
		itemID: info.ItemID(),
		fileID: info.FileID(),
		size:   info.Size(),
	}, true
}

type fileIdentity struct {
	folder string
	name   string
	itemID string
	fileID string
	size   int64
}

func (id fileIdentity) matches(catalog *library.Library) bool {
	now, err := catalog.GetTorrentFile(id.folder, id.name)
	if err != nil || now == nil || now.IsDir() {
		return false
	}
	return now.ItemID() == id.itemID && now.FileID() == id.fileID && now.Size() == id.size
}

type boundFile struct {
	facetfs.File

	catalog *library.Library
	path    string
	want    fileIdentity
}

func (f *boundFile) Stat() (fs.FileInfo, error) {
	if !f.want.matches(f.catalog) {
		return nil, &fs.PathError{Op: "stat", Path: f.path, Err: fs.ErrNotExist}
	}
	return f.File.Stat()
}

func (f *boundFile) Read(p []byte) (int, error) {
	if !f.want.matches(f.catalog) {
		return 0, &fs.PathError{Op: opRead, Path: f.path, Err: fs.ErrNotExist}
	}
	n, err := f.File.Read(p)
	if !f.want.matches(f.catalog) {
		clear(p[:n])
		return 0, &fs.PathError{Op: opRead, Path: f.path, Err: fs.ErrNotExist}
	}
	return n, err
}

type boundReaderAtFile struct {
	*boundFile

	readerAt io.ReaderAt
}

func (f *boundReaderAtFile) ReadAt(p []byte, off int64) (int, error) {
	if !f.want.matches(f.catalog) {
		return 0, &fs.PathError{Op: opRead, Path: f.path, Err: fs.ErrNotExist}
	}
	n, err := f.readerAt.ReadAt(p, off)
	if !f.want.matches(f.catalog) {
		clear(p[:n])
		return 0, &fs.PathError{Op: opRead, Path: f.path, Err: fs.ErrNotExist}
	}
	return n, err
}

var (
	_ facetfs.FileSystem = (*boundFS)(nil)
	_ facetfs.File       = (*boundFile)(nil)
	_ facetfs.File       = (*boundReaderAtFile)(nil)
	_ io.ReaderAt        = (*boundReaderAtFile)(nil)
)
