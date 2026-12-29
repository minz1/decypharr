package library

import (
	"path/filepath"
	"slices"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/fsutil"
	"github.com/sirrobot01/decypharr/pkg/library/virtualfolders"
)

type Entry struct {
	store.LibraryItemSnapshot

	Folder string
	Size   int64
}

func NewEntry(item store.LibraryItemSnapshot) *Entry {
	item.Files, item.Placements = slices.Clone(item.Files), slices.Clone(item.Placements)
	entry := &Entry{LibraryItemSnapshot: item, Folder: filepath.Base(item.MountPath)}
	if _, err := fsutil.JoinName("/", entry.Folder); err != nil {
		entry.Folder = item.ID
	}
	for _, file := range item.Files {
		if !file.Deleted {
			entry.Size += file.SizeBytes
		}
	}
	return entry
}

func (e *Entry) clone() *Entry {
	out := *e
	out.Files, out.Placements = slices.Clone(e.Files), slices.Clone(e.Placements)
	return &out
}

func clones(entries []*Entry) []*Entry {
	out := make([]*Entry, len(entries))
	for i, entry := range entries {
		out[i] = entry.clone()
	}
	return out
}

func (e *Entry) IsNZB() bool { return e.Protocol == grab.ProtocolNZB }

func (e *Entry) AddedOn() time.Time { return e.CreatedAt }

func (e *Entry) LiveFiles() []store.LibraryFileSnapshot {
	return slices.DeleteFunc(slices.Clone(e.Files), func(file store.LibraryFileSnapshot) bool { return file.Deleted })
}

func (e *Entry) File(name string) (store.LibraryFileSnapshot, bool) {
	return e.find(func(file store.LibraryFileSnapshot) bool { return file.Name == name })
}

func (e *Entry) FileByID(id string) (store.LibraryFileSnapshot, bool) {
	return e.find(func(file store.LibraryFileSnapshot) bool { return file.ID == id })
}

func (e *Entry) find(match func(store.LibraryFileSnapshot) bool) (store.LibraryFileSnapshot, bool) {
	for _, file := range e.Files {
		if !file.Deleted && match(file) {
			return file, true
		}
	}
	return store.LibraryFileSnapshot{}, false
}

func (e *Entry) info() FileInfo {
	return FileInfo{
		itemID: e.ID, name: e.Folder, size: e.Size, modTime: e.CreatedAt, isDir: true, provider: e.Active.Provider,
		canDelete: true, kind: EntryKindEntry,
	}
}

func (e *Entry) fileInfo(file store.LibraryFileSnapshot) FileInfo {
	return FileInfo{
		itemID: e.ID, fileID: file.ID, name: file.Name, size: file.SizeBytes, modTime: e.CreatedAt, parent: e.Folder,
		canDelete: true, kind: EntryKindFile,
	}
}

func (e *Entry) subject() *virtualfolders.Subject {
	return &virtualfolders.Subject{
		Name: e.Folder, Size: e.Size, AddedOn: e.CreatedAt, Provider: e.Active.Provider, Protocol: string(e.Protocol),
		Category: e.Category, Bad: e.Bad,
	}
}

func (e *Entry) fileNames() []string {
	names := make([]string, 0, len(e.Files))
	for _, file := range e.Files {
		if !file.Deleted {
			names = append(names, file.Name)
		}
	}
	return names
}
