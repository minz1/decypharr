package migrate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/sirrobot01/appendstore"

	"github.com/sirrobot01/decypharr/internal/kvstore"
)

const (
	libraryStore   = "entries.db"
	queueStore     = "queue.db"
	reservedPrefix = "__"
	folderKey      = "name"
	unfinishedCopy = ".compact.tmp"
)

func recoverableSuffixes() []string {
	return []string{"", ".compact.ready", ".compact.backup", ".compact"}
}

type record struct {
	key    string
	folder string
	entry  *legacyEntry
	fault  error
}

type legacySource struct {
	library []record
	queue   []record
}

func readSource(ctx context.Context, dir string) (legacySource, error) {
	work, err := os.MkdirTemp("", "decypharr-migrate-*")
	if err != nil {
		return legacySource{}, fmt.Errorf("create a working copy of the legacy store: %w", err)
	}
	source, err := readCopies(ctx, dir, work)
	if cleanErr := discard(work); cleanErr != nil {
		err = errors.Join(err, fmt.Errorf("remove the working copy %s: %w", work, cleanErr))
	}
	return source, err
}

func readCopies(ctx context.Context, dir, work string) (legacySource, error) {
	var source legacySource
	found, err := copyStore(dir, work, libraryStore)
	if err != nil {
		return source, err
	}
	if !found {
		return source, fmt.Errorf("no legacy library: %s is not there", filepath.Join(dir, libraryStore))
	}
	if source.library, err = readStore(ctx, filepath.Join(work, libraryStore)); err != nil {
		return source, fmt.Errorf("read the legacy library: %w", err)
	}
	found, err = copyStore(dir, work, queueStore)
	if err != nil || !found {
		return source, err
	}
	if source.queue, err = readStore(ctx, filepath.Join(work, queueStore)); err != nil {
		return source, fmt.Errorf("read the legacy queue: %w", err)
	}
	return source, nil
}

func present(path string) (fs.FileInfo, bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	return info, err == nil, err
}

func inspectStore(dir, name string) (bool, error) {
	for _, suffix := range recoverableSuffixes() {
		path := filepath.Join(dir, name+suffix)
		info, found, err := present(path)
		if err != nil {
			return false, err
		}
		if !found {
			continue
		}
		if info.Size() == 0 {
			return false, fmt.Errorf("incomplete snapshot: %s is empty", path)
		}
		return true, nil
	}
	path := filepath.Join(dir, name+unfinishedCopy)
	_, found, err := present(path)
	if err == nil && found {
		err = fmt.Errorf("incomplete snapshot: only the unfinished copy %s is there", path)
	}
	return false, err
}

func copyStore(from, to, name string) (bool, error) {
	found, err := inspectStore(from, name)
	if err != nil || !found {
		return false, err
	}
	for _, suffix := range append(recoverableSuffixes(), unfinishedCopy) {
		if err = copyFile(filepath.Join(from, name+suffix), filepath.Join(to, name+suffix)); err != nil {
			return false, fmt.Errorf("copy the legacy store %s: %w", name+suffix, err)
		}
	}
	return true, nil
}

func copyFile(from, to string) error {
	in, err := os.Open(filepath.Clean(from))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(filepath.Clean(to), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}

func discard(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var failures []error
	for _, entry := range entries {
		failures = append(failures, os.Remove(filepath.Join(dir, entry.Name())))
	}
	return errors.Join(append(failures, os.Remove(dir))...)
}

func readStore(ctx context.Context, path string) ([]record, error) {
	db, err := kvstore.Open(path, appendstore.Options{SyncInterval: -1, NoMigrationBackup: true})
	if err != nil {
		return nil, err
	}
	records, err := scanStore(ctx, db)
	return records, errors.Join(err, db.Close())
}

func scanStore(ctx context.Context, db *kvstore.Store) ([]record, error) {
	folders := map[string]string{}
	err := db.ForEachMetadata(func(key string, meta *appendstore.Metadata) error {
		folders[key] = meta.Attribute(folderKey)
		return nil
	})
	if err != nil {
		return nil, err
	}
	var records []record
	err = db.ForEach(func(key string, value []byte) error {
		if strings.HasPrefix(key, reservedPrefix) {
			return ctx.Err()
		}
		found := record{key: key, folder: folders[key], entry: &legacyEntry{}}
		found.fault = decode(value, found.entry)
		records = append(records, found)
		return ctx.Err()
	})
	return records, err
}
