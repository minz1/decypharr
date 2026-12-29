package migrate

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
)

type manifests struct {
	dir   string
	store *meta.Store
	fault error
}

func manifestDir(opts Options) string {
	if opts.NZBMetaDir != "" {
		return opts.NZBMetaDir
	}
	return filepath.Join(filepath.Dir(filepath.Clean(opts.FromDir)), "usenet", "meta")
}

func (m *manifests) open() error {
	if m.store != nil || m.fault != nil {
		return m.fault
	}
	info, err := os.Stat(m.dir)
	switch {
	case err != nil:
		m.fault = fmt.Errorf("the NZB manifest directory is unavailable: %w", err)
	case !info.IsDir():
		m.fault = fmt.Errorf("the NZB manifest directory %s is not a directory", m.dir)
	default:
		m.store, m.fault = meta.Open(m.dir)
	}
	return m.fault
}

func (m *manifests) check(id string, files []store.LibraryFile) error {
	if err := m.open(); err != nil {
		return err
	}
	decoded, err := m.store.Read(id)
	if err != nil {
		if _, corrupt := errors.AsType[*meta.CorruptError](err); corrupt {
			return fmt.Errorf("%w (a legacy protobuf manifest must be rewritten in the v2 format first)", err)
		}
		return err
	}
	held := make(map[string]meta.File, len(decoded.Files))
	for _, file := range decoded.Files {
		if !file.Deleted {
			held[file.Name] = file
		}
	}
	var missing []string
	for _, file := range files {
		if file.Deleted {
			continue
		}
		entry, ok := held[file.Name]
		if !ok || !playableManifestFile(entry, file.SizeBytes) {
			missing = append(missing, file.Name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("manifest %q has no playable entry for %q", id, missing)
	}
	return nil
}

func playableManifestFile(entry meta.File, wantSize int64) bool {
	if len(entry.Segments) > 0 {
		return wantSize <= 0 || entry.Size > 0
	}
	return entry.Size == 0 && wantSize == 0
}

func (m *manifests) close() error {
	if m.store == nil {
		return nil
	}
	return m.store.Close()
}
