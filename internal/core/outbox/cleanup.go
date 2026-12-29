package outbox

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

func (e *Executor) dirCleanup(held store.OutboxIntent) decision {
	directory, problem := e.grabDirectory(held.Intent)
	if problem != "" {
		return dead(fmt.Sprintf("refusing to remove %q: %s", held.Intent.DownloadDir, problem))
	}
	if err := os.RemoveAll(directory); err != nil {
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
	return directory, ""
}
