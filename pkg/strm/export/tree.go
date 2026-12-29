package export

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/fsutil"
	"github.com/sirrobot01/decypharr/pkg/strm"
)

const (
	partialPrefix = ".decypharr-"
	partialSuffix = ".partial"
	streamSuffix  = ".strm"
)

func openTree(cfg *config.Config, create bool) (*os.Root, error) {
	if create {
		if err := fsutil.MkdirShared(cfg.Strm.Path, cfg.SharedDirModeValue()); err != nil {
			return nil, err
		}
	}
	return fsutil.OpenRoot(cfg.Strm.Path)
}

func openFolder(cfg *config.Config, folder string, create bool) (*os.Root, error) {
	tree, err := openTree(cfg, create)
	if err != nil {
		return nil, err
	}
	dir, err := fsutil.OpenDir(tree, folder, cfg.SharedDirModeValue(), create)
	return dir, errors.Join(err, tree.Close())
}

func partialName(fileID string) string { return partialPrefix + fileID + partialSuffix }

func stage(dir *os.Root, partial string, mode fs.FileMode, fill func(io.Writer) error) error {
	if err := dir.Remove(partial); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	file, err := dir.OpenFile(partial, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode.Perm())
	if err != nil {
		return err
	}
	if err = errors.Join(fill(file), file.Close()); err != nil {
		return errors.Join(err, dir.Remove(partial))
	}
	return nil
}

func place(dir *os.Root, partial, name string) error {
	if err := dir.Rename(partial, name); err != nil {
		return errors.Join(err, dir.Remove(partial))
	}
	return nil
}

func regular(dir *os.Root, name string) (int64, bool) {
	info, err := dir.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return 0, false
	}
	return info.Size(), true
}

func readStrm(dir *os.Root, name string) (string, bool) {
	size, ok := regular(dir, name)
	if !ok || size > maxStrmRead {
		return "", false
	}
	text, err := dir.ReadFile(name)
	return strings.TrimSpace(string(text)), err == nil
}

type exported struct {
	name  string
	owner string
}

func ownedBy(dir *os.Root, name, base string) (string, bool) {
	if !strings.EqualFold(path.Ext(name), streamSuffix) {
		return "", false
	}
	text, ok := readStrm(dir, name)
	if !ok {
		return "", false
	}
	named, ours := strm.Owned(base, text)
	return named.ItemID, ours
}

func exports(dir *os.Root, base string) []exported {
	var out []exported
	_ = fs.WalkDir(dir.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr == nil && !entry.IsDir() {
			if owner, ours := ownedBy(dir, name, base); ours {
				out = append(out, exported{name: name, owner: owner})
			}
		}
		return nil
	})
	return out
}

func prune(tree *os.Root, dir string) {
	for ; dir != "."; dir = path.Dir(dir) {
		info, err := tree.Lstat(dir)
		if err != nil || !info.IsDir() || tree.Remove(dir) != nil {
			return
		}
	}
}
