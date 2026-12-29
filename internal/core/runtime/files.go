package runtime

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/utils"
)

const (
	fileIDBytes    = 8
	folderSuffix   = 8
	fallbackFolder = "release"
)

type mountHold struct {
	itemID string
	users  int
}

type mounts struct {
	mu   sync.Mutex
	held map[string]mountHold
}

type itemLock struct {
	mu    sync.Mutex
	users int
}

type itemLocks struct {
	mu   sync.Mutex
	held map[string]*itemLock
}

func (l *itemLocks) lock(itemID string) func() {
	l.mu.Lock()
	lock, found := l.held[itemID]
	if !found {
		lock = &itemLock{}
		l.held[itemID] = lock
	}
	lock.users++
	l.mu.Unlock()
	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()
		l.mu.Lock()
		defer l.mu.Unlock()
		if lock.users--; lock.users == 0 {
			delete(l.held, itemID)
		}
	}
}

type plannedFile struct {
	store.LibraryFile

	link string
}

type blueprint struct {
	itemID    string
	mountPath string
	files     []plannedFile
	existing  store.LibraryItemSnapshot
	known     bool
	release   func()
}

func (b blueprint) free() {
	if b.release != nil {
		b.release()
	}
}

func (r *Runtime) draft(ctx context.Context, snapshot store.GrabSnapshot) (blueprint, error) {
	found, err := r.released(snapshot)
	if err != nil || len(found) == 0 {
		return blueprint{}, err
	}
	out := blueprint{itemID: snapshot.State.LookupKey}
	out.existing, out.known, err = r.store.GetLibraryItem(ctx, out.itemID)
	if err != nil {
		return blueprint{}, err
	}
	out.files = identify(out.itemID, found, out.existing.Files)
	out.mountPath = out.existing.MountPath
	if out.known {
		return out, nil
	}
	out.mountPath, out.release, err = r.reserveMount(ctx, out.itemID, snapshot.State.ReleaseName)
	return out, err
}

func (r *Runtime) released(snapshot store.GrabSnapshot) ([]plannedFile, error) {
	if snapshot.State.Protocol == grab.ProtocolNZB {
		return r.manifestFiles(snapshot.State.NZBMetaID)
	}
	placement, active := snapshot.ActivePlacement()
	if !active {
		return nil, errors.New("the grab holds no placement")
	}
	files, err := provider.DecodeFiles(placement.FilesJSON)
	if err != nil {
		return nil, err
	}
	out := make([]plannedFile, 0, len(files))
	for _, file := range files {
		out = append(out, plannedFile{
			Name: file.Name, RelPath: file.Path, SizeBytes: max(0, file.Size), link: file.Link,
		})
	}
	return out, nil
}

func (r *Runtime) manifestFiles(metaID string) ([]plannedFile, error) {
	if r.config.Manifests == nil {
		return nil, errors.New("no manifest store is configured")
	}
	manifest, err := r.config.Manifests.Read(metaID)
	if err != nil {
		return nil, err
	}
	out := make([]plannedFile, 0, len(manifest.Files))
	for _, file := range manifest.Files {
		if !file.Deleted {
			out = append(out, plannedFile{Name: file.Name, RelPath: file.Name, SizeBytes: max(0, file.Size)})
		}
	}
	return out, nil
}

func identify(itemID string, found []plannedFile, held []store.LibraryFileSnapshot) []plannedFile {
	files := slices.Clone(found)
	given := make([]offer, len(files))
	for i, file := range files {
		name := utils.PathElement(path.Base(cmp.Or(file.Name, file.RelPath)), "file")
		given[i] = offer{name: name, relPath: file.RelPath, size: file.SizeBytes}
	}
	names, paths, taken := newReserved(), newReserved(), map[string]bool{}
	for i, at := range pair(held, given, append(sameContent(), samePath, sameName)) {
		taken[held[i].ID] = true
		if at == unmatched {
			continue
		}
		files[at].ID, files[at].Name, files[at].RelPath = held[i].ID, held[i].Name, held[i].RelPath
		names.take(held[i].Name)
		paths.take(held[i].RelPath)
	}
	for i := range files {
		file := &files[i]
		if file.ID != "" {
			continue
		}
		file.Name = names.distinct(given[i].name)
		if !safePath(file.RelPath) {
			file.RelPath = file.Name
		}
		file.RelPath = paths.distinct(file.RelPath)
		for salt := 0; file.ID == ""; salt++ {
			if id := fileID(itemID, file.Name, salt); !taken[id] {
				file.ID, taken[id] = id, true
			}
		}
	}
	return files
}

func safePath(name string) bool {
	return name != "." && filepath.IsLocal(name) && path.Clean(name) == name && !strings.ContainsRune(name, 0)
}

func fileID(itemID, name string, salt int) string {
	text := itemID + "\x00" + name
	if salt > 0 {
		text = fmt.Sprintf("%s\x00%d", text, salt)
	}
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:fileIDBytes])
}

func (r *Runtime) reserveMount(ctx context.Context, itemID, releaseName string) (string, func(), error) {
	r.mounts.mu.Lock()
	defer r.mounts.mu.Unlock()
	items, err := r.store.ListLibraryItems(ctx)
	if err != nil {
		return "", nil, err
	}
	taken := make(map[string]bool, len(items)+len(r.mounts.held))
	for _, item := range items {
		taken[item.MountPath] = true
	}
	for held, hold := range r.mounts.held {
		if hold.itemID == itemID && !taken[held] {
			return held, r.holdMount(held, itemID), nil
		}
	}
	for held := range r.mounts.held {
		taken[held] = true
	}
	folder := utils.PathElement(releaseName, fallbackFolder)
	chosen := filepath.Join(r.config.MountRoot, folder)
	for salt := 0; taken[chosen]; salt++ {
		mark := fileID(itemID, folder, salt)[:folderSuffix]
		chosen = filepath.Join(r.config.MountRoot, folder+" ["+mark+"]")
	}
	return chosen, r.holdMount(chosen, itemID), nil
}

func (r *Runtime) holdMount(path, itemID string) func() {
	r.mounts.held[path] = mountHold{itemID: itemID, users: r.mounts.held[path].users + 1}
	return sync.OnceFunc(func() {
		r.mounts.mu.Lock()
		defer r.mounts.mu.Unlock()
		hold := r.mounts.held[path]
		if hold.users--; hold.users > 0 {
			r.mounts.held[path] = hold
			return
		}
		delete(r.mounts.held, path)
	})
}
