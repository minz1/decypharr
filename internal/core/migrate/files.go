package migrate

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/store"
)

const fileIDBytes = 8

func (d *draft) files() string {
	byName := d.byName()
	if len(byName) == 0 {
		return SkipNoFiles
	}
	live := false
	for _, file := range byName {
		live = live || !file.deletion
	}
	if !live {
		return SkipDeleted
	}
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		file := byName[name]
		d.checkFile(name, file)
		id := file.id
		if id == "" {
			id = derivedFileID(d.id, name)
			d.warnf("file %q had no id; generated %s", name, id)
		}
		d.item.Params.Files = append(d.item.Params.Files, store.LibraryFile{
			ID: id, Name: name, RelPath: name, SizeBytes: file.size, Deleted: file.deletion,
		})
	}
	return ""
}

func (d *draft) checkFile(name string, file *legacyFile) {
	if !cleanRelative(name) {
		d.blockf("file name %q is not a safe relative path", name)
	}
	switch {
	case !file.hasByteRange:
	case file.deletion:
		d.warnf("deleted file %q was a byte range of its link, which v3 does not store", name)
	default:
		d.blockf("file %q of %q is the byte range [%d, %d] of a shared link, which v3 cannot play",
			name, d.found.entry.name, file.rangeStart, file.rangeEnd)
	}
}

func cleanRelative(name string) bool {
	return name != "." && filepath.IsLocal(name) && path.Clean(name) == name && !strings.ContainsRune(name, 0)
}

func (d *draft) byName() map[string]*legacyFile {
	out := map[string]*legacyFile{}
	for _, key := range slices.Sorted(maps.Keys(d.found.entry.files)) {
		file := d.found.entry.files[key]
		name := cmp.Or(file.name, key)
		kept, seen := out[name]
		switch {
		case name == "" || file.size < 0:
			d.warnf("dropped file %q (id %q) with the size %d", name, file.id, file.size)
			continue
		case seen && key != name:
			d.warnf("two files are named %q; dropped the one with the id %q", name, file.id)
			continue
		case seen:
			d.warnf("two files are named %q; dropped the one with the id %q", name, kept.id)
		}
		out[name] = file
	}
	return out
}

func derivedFileID(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:fileIDBytes])
}
