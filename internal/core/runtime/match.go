package runtime

import (
	"cmp"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
	"github.com/sirrobot01/decypharr/internal/utils"
)

const unmatched = -1

type offer struct {
	name    string
	relPath string
	size    int64
}

type likeness func(held store.LibraryFileSnapshot, given offer) bool

func samePath(held store.LibraryFileSnapshot, given offer) bool { return held.RelPath == given.relPath }

func sameName(held store.LibraryFileSnapshot, given offer) bool { return held.Name == given.name }

func (l likeness) sized(held store.LibraryFileSnapshot, given offer) bool {
	return l(held, given) && held.SizeBytes == given.size
}

func (l likeness) fitting(held store.LibraryFileSnapshot, given offer) bool {
	return l(held, given) && (held.SizeBytes <= 0 || given.size <= 0 || held.SizeBytes == given.size)
}

func sameContent() []likeness {
	at, named := likeness(samePath), likeness(sameName)
	return []likeness{at.sized, at.fitting, named.sized, named.fitting}
}

func pair(held []store.LibraryFileSnapshot, given []offer, rules []likeness) []int {
	out := make([]int, len(held))
	for i := range out {
		out[i] = unmatched
	}
	used := make([]bool, len(given))
	for _, alike := range rules {
		for i, file := range held {
			if out[i] != unmatched {
				continue
			}
			for at := range given {
				if !used[at] && alike(file, given[at]) {
					out[i], used[at] = at, true
					break
				}
			}
		}
	}
	return out
}

func MatchFiles(filesJSON string, held []store.LibraryFileSnapshot) (map[string]provider.File, error) {
	files, err := provider.DecodeFiles(filesJSON)
	if err != nil {
		return nil, err
	}
	given := make([]offer, 0, len(files))
	for _, file := range files {
		given = append(given, offer{name: file.Name, relPath: file.Path, size: file.Size})
	}
	out := make(map[string]provider.File, len(held))
	for i, at := range pair(held, given, sameContent()) {
		if at != unmatched {
			out[held[i].ID] = files[at]
		}
	}
	return out, nil
}

func liveFiles(files []store.LibraryFileSnapshot) []store.LibraryFileSnapshot {
	return slices.DeleteFunc(slices.Clone(files), func(file store.LibraryFileSnapshot) bool { return file.Deleted })
}

func lacking(filesJSON string, wanted []store.LibraryFileSnapshot) (map[string]bool, error) {
	live := liveFiles(wanted)
	matched, err := MatchFiles(filesJSON, live)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, file := range live {
		if _, ok := matched[file.ID]; !ok {
			out[file.ID] = true
		}
	}
	return out, nil
}

func covers(filesJSON string, wanted []store.LibraryFileSnapshot) bool {
	missing, err := lacking(filesJSON, wanted)
	return err == nil && len(missing) == 0
}

type reserved struct {
	files map[string]bool
	dirs  map[string]bool
}

func newReserved() reserved { return reserved{files: map[string]bool{}, dirs: map[string]bool{}} }

func (r reserved) take(name string) {
	r.files[name] = true
	for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
		r.dirs[dir] = true
	}
}

func (r reserved) nested(name string) bool {
	for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
		if r.files[dir] {
			return true
		}
	}
	return false
}

func (r reserved) free(name string) bool { return !r.files[name] && !r.dirs[name] && !r.nested(name) }

func (r reserved) distinct(name string) string {
	if r.nested(name) {
		name = path.Base(name)
	}
	ext := path.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	out := name
	for n := 2; !r.free(out); n++ {
		out = fmt.Sprintf("%s (%d)%s", stem, n, ext)
	}
	r.take(out)
	return out
}

func MatchManifest(manifest meta.Manifest, held []store.LibraryFileSnapshot) map[string]meta.File {
	files := make([]meta.File, 0, len(manifest.Files))
	given := make([]offer, 0, len(manifest.Files))
	for _, file := range manifest.Files {
		if !file.Deleted {
			files = append(files, file)
			given = append(given, offer{name: elementName(file.Name, file.Name), relPath: file.Name, size: file.Size})
		}
	}
	rules := append([]likeness{sameManifestName}, sameContent()...)
	out := make(map[string]meta.File, len(held))
	for i, at := range pair(held, given, rules) {
		if at != unmatched {
			out[held[i].ID] = files[at]
		}
	}
	return out
}

func sameManifestName(held store.LibraryFileSnapshot, given offer) bool {
	return held.Name == given.relPath
}

func elementName(name, relPath string) string {
	return utils.PathElement(path.Base(cmp.Or(name, relPath)), "file")
}
