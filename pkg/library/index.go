package library

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sirrobot01/decypharr/pkg/library/virtualfolders"
)

type listing struct {
	current  *FileInfo
	children []FileInfo
}

func (l listing) copied() (*FileInfo, []FileInfo) {
	current := *l.current
	return &current, slices.Clone(l.children)
}

type index struct {
	byID     map[string]*Entry
	byFolder map[string]*Entry
	ordered  []*Entry
	folders  *virtualfolders.Folders
	builtAt  time.Time
	groups   sync.Map
}

func newIndex(byID map[string]*Entry, folders *virtualfolders.Folders, now time.Time) *index {
	built := &index{
		byID: byID, byFolder: make(map[string]*Entry, len(byID)), ordered: slices.Collect(maps.Values(byID)),
		folders: folders, builtAt: now,
	}
	slices.SortFunc(built.ordered, func(a, b *Entry) int {
		if order := strings.Compare(a.Folder, b.Folder); order != 0 {
			return order
		}
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), strings.Compare(a.ID, b.ID))
	})
	built.ordered = slices.CompactFunc(built.ordered, func(a, b *Entry) bool { return a.Folder == b.Folder })
	for _, entry := range built.ordered {
		built.byFolder[entry.Folder] = entry
	}
	return built
}

func (i *index) with(changed []*Entry, removed []string, now time.Time) *index {
	byID := maps.Clone(i.byID)
	for _, id := range removed {
		delete(byID, id)
	}
	for _, entry := range changed {
		byID[entry.ID] = entry
	}
	return newIndex(byID, i.folders, now)
}

func (i *index) group(name string, keep func(*Entry) bool, kind string) (*FileInfo, []FileInfo) {
	if i.folders.IsTimeSensitive(name) {
		return i.list(name, keep, kind)
	}
	if held, ok := i.groups.Load(name); ok {
		if known, isListing := held.(listing); isListing {
			return known.copied()
		}
	}
	current, children := i.list(name, keep, kind)
	held := listing{current: current, children: children}
	i.groups.Store(name, held)
	return held.copied()
}

func (i *index) list(name string, keep func(*Entry) bool, kind string) (*FileInfo, []FileInfo) {
	current := folderInfo(name, kind, i.builtAt)
	children := make([]FileInfo, 0, len(i.ordered))
	for _, entry := range i.ordered {
		if keep(entry) {
			children = append(children, entry.info())
		}
	}
	return &current, slices.Clip(children)
}
