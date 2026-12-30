package library

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/pkg/library/virtualfolders"
	"github.com/sirrobot01/decypharr/pkg/usenet"
	"github.com/sirrobot01/decypharr/pkg/version"
)

const (
	reloadRetry         = 5 * time.Second
	maxPreviewSamples   = 20
	defaultPreviewCount = 5
	// brokenReportRest is how long an item reported broken is not reported
	// again, however many of its reads fail meanwhile.
	brokenReportRest = 5 * time.Minute
)

var ErrNotFound = errors.New("the library has no such entry")

type Source interface {
	LibraryItems(ctx context.Context) ([]store.LibraryItemSnapshot, error)
	LibraryItem(ctx context.Context, itemID string) (store.LibraryItemSnapshot, bool, error)
	SubscribeLibraryChanges() (<-chan runtime.LibraryChange, func())
	RemoveLibraryItem(ctx context.Context, itemID, reason string) error
	RemoveLibraryFile(ctx context.Context, itemID, fileID, reason string) error
}

type Articles interface {
	OpenFile(ctx context.Context, source usenet.Source, retention usenet.Retention) (*usenet.FileHandle, error)
}

type Config struct {
	Source       Source
	Providers    []string
	Folders      []config.VirtualFolder
	Links        *Links
	Articles     Articles
	StreamClient *http.Client
	OnChange     func(changed, removed []*Entry)
	OnBroken     func(itemID string)
	Now          func() time.Time
	Logger       zerolog.Logger
}

type Library struct {
	config  Config
	log     zerolog.Logger
	now     func() time.Time
	news    <-chan runtime.LibraryChange
	cancel  func()
	streams streams
	reports brokenReports

	writing sync.Mutex
	current atomic.Pointer[index]
}

func Open(ctx context.Context, cfg Config) (*Library, error) {
	if cfg.Source == nil {
		return nil, errors.New("open the library: no source")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	l := &Library{config: cfg, log: cfg.Logger, now: cfg.Now, streams: newStreams()}
	folders, err := virtualfolders.Compile(cfg.Folders)
	if err != nil {
		l.log.Error().Err(err).Msg("Ignoring invalid virtual folders")
	}
	l.news, l.cancel = cfg.Source.SubscribeLibraryChanges()
	items, err := cfg.Source.LibraryItems(ctx)
	if err != nil {
		l.cancel()
		return nil, fmt.Errorf("open the library: %w", err)
	}
	byID := make(map[string]*Entry, len(items))
	for _, item := range items {
		byID[item.ID] = NewEntry(item)
	}
	l.current.Store(newIndex(byID, folders, l.now()))
	return l, nil
}

func (l *Library) Watch(ctx context.Context) error {
	defer l.cancel()
	pending := map[string]bool{}
	retry := time.NewTimer(reloadRetry)
	retry.Stop()
	defer retry.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case change, open := <-l.news:
			if !open {
				return nil
			}
			for _, id := range slices.Concat(change.Changed, change.Removed) {
				pending[id] = true
			}
		case <-retry.C:
		}
		if err := l.reload(ctx, pending); err != nil {
			l.log.Warn().Err(err).Int("items", len(pending)).Msg("Could not reload library items; trying again")
			retry.Reset(reloadRetry)
			continue
		}
		clear(pending)
	}
}

func (l *Library) reload(ctx context.Context, ids map[string]bool) error {
	l.writing.Lock()
	defer l.writing.Unlock()
	held := l.current.Load()
	var changed, removed []*Entry
	var gone []string
	for id := range ids {
		item, found, err := l.config.Source.LibraryItem(ctx, id)
		switch {
		case err != nil:
			return err
		case found:
			changed = append(changed, NewEntry(item))
		case held.byID[id] != nil:
			removed, gone = append(removed, held.byID[id]), append(gone, id)
		}
	}
	if len(changed)+len(removed) == 0 {
		return nil
	}
	l.current.Store(held.with(changed, gone, l.now()))
	if l.config.OnChange != nil {
		l.config.OnChange(clones(changed), clones(removed))
	}
	return nil
}

func (l *Library) Entries() []*Entry { return clones(l.current.Load().ordered) }

func (l *Library) All() []*Entry { return clones(slices.Collect(maps.Values(l.current.Load().byID))) }

func (l *Library) Entry(itemID string) (*Entry, bool) {
	entry, found := l.current.Load().byID[itemID]
	if !found {
		return nil, false
	}
	return entry.clone(), true
}

func (l *Library) EntryByFolder(folder string) (*Entry, bool) {
	entry, found := l.current.Load().byFolder[folder]
	if !found {
		return nil, false
	}
	return entry.clone(), true
}

func (l *Library) EntryWithFile(folder, filename string) (*Entry, error) {
	entry, _, err := l.named(folder, filename)
	if err != nil {
		return nil, err
	}
	return entry.clone(), nil
}

func (l *Library) named(folder, filename string) (*Entry, store.LibraryFileSnapshot, error) {
	entry, found := l.current.Load().byFolder[folder]
	if !found {
		return nil, store.LibraryFileSnapshot{}, fmt.Errorf("entry %s: %w", folder, ErrNotFound)
	}
	file, found := entry.File(filename)
	if !found {
		return nil, store.LibraryFileSnapshot{}, fmt.Errorf("file %s in entry %s: %w", filename, folder, ErrNotFound)
	}
	return entry, file, nil
}

func (l *Library) RootInfo() *FileInfo {
	info := folderInfo("", EntryKindSystem, l.current.Load().builtAt)
	return &info
}

func (l *Library) GetEntries() []FileInfo {
	held := l.current.Load()
	names := []string{EntryAllFolder, EntryBadFolder, EntryTorrentFolder, EntryNZBFolder}
	out := make([]FileInfo, 0, len(names)+len(l.config.Providers)+1)
	for _, name := range names {
		out = append(out, folderInfo(name, EntryKindSystem, held.builtAt))
	}
	for _, name := range l.config.Providers {
		out = append(out, folderInfo(name, EntryKindProvider, held.builtAt))
	}
	for _, name := range held.folders.Names() {
		out = append(out, folderInfo(name, EntryKindVirtual, held.builtAt))
	}
	return append(out, versionInfo(EntryKindSystem, held.builtAt))
}

func versionInfo(kind string, modTime time.Time) FileInfo {
	content := []byte(version.GetInfo().String() + "\n")
	return FileInfo{name: versionFile, modTime: modTime, size: int64(len(content)), content: content, kind: kind}
}

func (l *Library) GetEntryChildren(group string) (*FileInfo, []FileInfo) {
	held := l.current.Load()
	if group == versionFile {
		info := versionInfo(EntryKindFile, held.builtAt)
		return &info, nil
	}
	if kind, keep := l.groupFilter(group); keep != nil {
		return held.group(group, keep, kind)
	}
	if !held.folders.Has(group) {
		return nil, nil
	}
	return held.group(group, func(entry *Entry) bool {
		return held.folders.Matches(group, entry.subject(), entry.fileNames)
	}, EntryKindVirtual)
}

func (l *Library) groupFilter(group string) (string, func(*Entry) bool) {
	switch group {
	case EntryAllFolder:
		return EntryKindSystem, func(*Entry) bool { return true }
	case EntryTorrentFolder:
		return EntryKindSystem, func(entry *Entry) bool { return !entry.IsNZB() }
	case EntryNZBFolder:
		return EntryKindSystem, (*Entry).IsNZB
	case EntryBadFolder:
		return EntryKindSystem, func(entry *Entry) bool { return entry.Bad }
	}
	if slices.Contains(l.config.Providers, group) {
		return EntryKindProvider, func(entry *Entry) bool { return entry.Active.Provider == group }
	}
	return "", nil
}

func (l *Library) GetTorrentChildren(folder string) (*FileInfo, []FileInfo) {
	entry, found := l.current.Load().byFolder[folder]
	if !found {
		return nil, nil
	}
	files := entry.LiveFiles()
	children := make([]FileInfo, 0, len(files))
	for _, file := range files {
		children = append(children, entry.fileInfo(file))
	}
	current := entry.info()
	return &current, children
}

func (l *Library) GetTorrentEntry(folder string) (*FileInfo, error) {
	entry, found := l.current.Load().byFolder[folder]
	if !found {
		return nil, fmt.Errorf("entry %s: %w", folder, ErrNotFound)
	}
	info := entry.info()
	return &info, nil
}

func (l *Library) GetTorrentFile(folder, filename string) (*FileInfo, error) {
	entry, file, err := l.named(folder, filename)
	if err != nil {
		return nil, err
	}
	info := entry.fileInfo(file)
	return &info, nil
}

func (l *Library) RemoveEntry(ctx context.Context, info *FileInfo, reason string) error {
	if info == nil || !info.CanDelete() {
		return errors.New("only an entry or one of its files can be deleted")
	}
	remove := func() error { return l.config.Source.RemoveLibraryItem(ctx, info.itemID, reason) }
	if !info.isDir {
		remove = func() error { return l.config.Source.RemoveLibraryFile(ctx, info.itemID, info.fileID, reason) }
	}
	if err := remove(); err != nil {
		return err
	}
	return l.reload(ctx, map[string]bool{info.itemID: true})
}

func (l *Library) ApplyVirtualFolders(definitions []config.VirtualFolder) error {
	folders, err := virtualfolders.Compile(definitions)
	if err != nil {
		return err
	}
	l.writing.Lock()
	defer l.writing.Unlock()
	l.current.Store(newIndex(l.current.Load().byID, folders, l.now()))
	return nil
}

type VirtualFolderPreviewItem struct {
	Name     string `json:"name"`
	Provider string `json:"provider,omitempty"`
	Protocol string `json:"protocol,omitempty"`
	Size     int64  `json:"size"`
}

func (l *Library) PreviewVirtualFolder(
	definition config.VirtualFolder, limit int,
) (int, []VirtualFolderPreviewItem, error) {
	folders, err := virtualfolders.Compile([]config.VirtualFolder{definition})
	if err != nil {
		return 0, nil, err
	}
	if limit < 1 || limit > maxPreviewSamples {
		limit = defaultPreviewCount
	}
	total, samples := 0, make([]VirtualFolderPreviewItem, 0, limit)
	for _, entry := range l.current.Load().ordered {
		if !folders.Matches(definition.Name, entry.subject(), entry.fileNames) {
			continue
		}
		total++
		if len(samples) < limit {
			samples = append(samples, VirtualFolderPreviewItem{
				Name: entry.Folder, Provider: entry.Active.Provider, Protocol: string(entry.Protocol), Size: entry.Size,
			})
		}
	}
	return total, samples, nil
}
