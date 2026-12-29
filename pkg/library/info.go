package library

import (
	"os"
	"time"
)

const (
	EntryAllFolder     = "__all__"
	EntryBadFolder     = "__bad__"
	EntryTorrentFolder = "torrents"
	EntryNZBFolder     = "nzbs"

	versionFile = "version.txt"
)

const (
	EntryKindSystem   = "system"
	EntryKindProvider = "provider"
	EntryKindVirtual  = "virtual"
	EntryKindEntry    = "entry"
	EntryKindFile     = "file"
)

type FileInfo struct {
	name      string
	size      int64
	mode      os.FileMode
	modTime   time.Time
	isDir     bool
	content   []byte
	parent    string
	provider  string
	canDelete bool
	itemID    string
	fileID    string
	kind      string
	sys       any
}

func (f *FileInfo) Name() string       { return f.name }
func (f *FileInfo) Size() int64        { return f.size }
func (f *FileInfo) Mode() os.FileMode  { return f.mode }
func (f *FileInfo) ModTime() time.Time { return f.modTime }
func (f *FileInfo) IsDir() bool        { return f.isDir }
func (f *FileInfo) Sys() any           { return f.sys }
func (f *FileInfo) SetSys(v any)       { f.sys = v }
func (f *FileInfo) Content() []byte    { return f.content }
func (f *FileInfo) Parent() string     { return f.parent }
func (f *FileInfo) Provider() string   { return f.provider }
func (f *FileInfo) CanDelete() bool    { return f.canDelete }
func (f *FileInfo) IsRemote() bool     { return len(f.content) == 0 }
func (f *FileInfo) ItemID() string     { return f.itemID }
func (f *FileInfo) FileID() string     { return f.fileID }
func (f *FileInfo) Kind() string       { return f.kind }

func folderInfo(name, kind string, modTime time.Time) FileInfo {
	return FileInfo{name: name, isDir: true, modTime: modTime, kind: kind}
}
