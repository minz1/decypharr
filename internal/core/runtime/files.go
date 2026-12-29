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

type mounts struct {
	mu     sync.Mutex
	owners map[string]string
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
	out.mountPath, err = r.reserveMount(ctx, out.itemID, snapshot.State.ReleaseName)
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

func identify(itemID string, files []plannedFile, held []store.LibraryFileSnapshot) []plannedFile {
	names, paths := map[string]bool{}, map[string]bool{}
	for i := range files {
		file := &files[i]
		file.Name = distinct(utils.PathElement(path.Base(cmp.Or(file.Name, file.RelPath)), "file"), names)
		if !safePath(file.RelPath) || paths[file.RelPath] {
			file.RelPath = file.Name
		}
		file.RelPath = distinct(file.RelPath, paths)
	}
	left := slices.Clone(held)
	claim := func(match func(store.LibraryFileSnapshot, plannedFile) bool) {
		for i := range files {
			if files[i].ID != "" {
				continue
			}
			at := slices.IndexFunc(left, func(h store.LibraryFileSnapshot) bool { return match(h, files[i]) })
			if at >= 0 {
				files[i].ID = left[at].ID
				left = slices.Delete(left, at, at+1)
			}
		}
	}
	claim(func(h store.LibraryFileSnapshot, f plannedFile) bool { return h.Name == f.Name })
	claim(func(h store.LibraryFileSnapshot, f plannedFile) bool { return h.RelPath == f.RelPath })
	taken := map[string]bool{}
	for _, file := range files {
		taken[file.ID] = true
	}
	for i := range files {
		for salt := 0; files[i].ID == ""; salt++ {
			if id := fileID(itemID, files[i].Name, salt); !taken[id] {
				files[i].ID, taken[id] = id, true
			}
		}
	}
	return files
}

func safePath(name string) bool {
	return name != "." && filepath.IsLocal(name) && path.Clean(name) == name && !strings.ContainsRune(name, 0)
}

func distinct(name string, taken map[string]bool) string {
	ext := path.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	out := name
	for n := 2; taken[out]; n++ {
		out = fmt.Sprintf("%s (%d)%s", stem, n, ext)
	}
	taken[out] = true
	return out
}

func fileID(itemID, name string, salt int) string {
	text := itemID + "\x00" + name
	if salt > 0 {
		text = fmt.Sprintf("%s\x00%d", text, salt)
	}
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:fileIDBytes])
}

func (r *Runtime) reserveMount(ctx context.Context, itemID, releaseName string) (string, error) {
	r.mounts.mu.Lock()
	defer r.mounts.mu.Unlock()
	items, err := r.store.ListLibraryItems(ctx)
	if err != nil {
		return "", err
	}
	for held, owner := range r.mounts.owners {
		if owner == itemID {
			return held, nil
		}
	}
	taken := make(map[string]bool, len(items)+len(r.mounts.owners))
	for _, item := range items {
		taken[item.MountPath] = true
	}
	for held := range r.mounts.owners {
		taken[held] = true
	}
	folder := utils.PathElement(releaseName, fallbackFolder)
	chosen := filepath.Join(r.config.MountRoot, folder)
	for salt := 0; taken[chosen]; salt++ {
		mark := fileID(itemID, folder, salt)[:folderSuffix]
		chosen = filepath.Join(r.config.MountRoot, folder+" ["+mark+"]")
	}
	r.mounts.owners[chosen] = itemID
	return chosen, nil
}

func (r *Runtime) releaseMount(itemID string) {
	r.mounts.mu.Lock()
	defer r.mounts.mu.Unlock()
	for held, owner := range r.mounts.owners {
		if owner == itemID {
			delete(r.mounts.owners, held)
		}
	}
}
