package outbox

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

func (e *Executor) dirCleanup(held store.OutboxIntent) decision {
	relative, problem := e.grabDirectory(held.Intent)
	if problem != "" {
		return refuse(held.Intent, problem)
	}
	linked, err := os.Lstat(e.root)
	if err != nil {
		return retry(fmt.Sprintf("inspect the downloads root: %v", err))
	}
	if linked.Mode()&fs.ModeSymlink != 0 {
		return refuse(held.Intent, "the downloads root is a symlink")
	}
	root, err := os.OpenRoot(e.root)
	if err != nil {
		return retry(fmt.Sprintf("open the downloads root: %v", err))
	}
	defer func() { _ = root.Close() }()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(linked, opened) {
		return retry("the downloads root changed while it was opened")
	}
	return removeBelow(root, relative, held.Intent)
}

func refuse(intent grab.Intent, problem string) decision {
	return dead(fmt.Sprintf("refusing to remove %q: %s", intent.DownloadDir, problem))
}

func removeBelow(root *os.Root, relative string, intent grab.Intent) decision {
	parts := strings.Split(relative, string(filepath.Separator))
	for i := range parts {
		prefix := filepath.Join(parts[:i+1]...)
		info, err := root.Lstat(prefix)
		switch {
		case os.IsNotExist(err):
			return ack("already removed")
		case err != nil:
			return retry(fmt.Sprintf("inspect the download directory: %v", err))
		}
		linked := info.Mode()&fs.ModeSymlink != 0
		if i == len(parts)-1 {
			if linked || !info.IsDir() {
				return refuse(intent, "it is not a directory")
			}
			continue
		}
		if !linked {
			continue
		}
		if _, err = root.Stat(prefix); os.IsNotExist(err) {
			return ack("already removed")
		} else if err != nil {
			return refuse(intent, fmt.Sprintf("a parent is a symlink out of the downloads root: %v", err))
		}
	}
	if err := root.RemoveAll(relative); err != nil {
		return retry(fmt.Sprintf("remove the download directory: %v", err))
	}
	return ack("removed")
}

func (e *Executor) grabDirectory(intent grab.Intent) (string, string) {
	given := intent.DownloadDir
	if !filepath.IsAbs(given) {
		return "", "it is not an absolute path"
	}
	if slices.Contains(strings.Split(filepath.ToSlash(given), "/"), "..") {
		return "", "it climbs out of a directory"
	}
	directory := filepath.Clean(given)
	below, err := filepath.Rel(e.root, directory)
	if err != nil || below == "." || !filepath.IsLocal(below) {
		return "", "it is not strictly below the downloads root"
	}
	if filepath.Base(directory) != intent.GrabID {
		return "", "it is not named after the grab"
	}
	return below, ""
}
