package migrate

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"

	"github.com/sirrobot01/decypharr/internal/core/store"
)

const (
	stagingPattern = ".decypharr-migrate-*"
	stagedName     = "v3.db"
)

func companions() []string { return []string{"-wal", "-shm", "-journal"} }

func vacant(path string) error {
	for _, suffix := range append(companions(), "") {
		_, err := os.Lstat(path + suffix)
		switch {
		case err == nil:
			return fmt.Errorf("%s is there already; migrate into a new database: %w", path+suffix, fs.ErrExist)
		case !errors.Is(err, fs.ErrNotExist):
			return err
		}
	}
	return nil
}

func write(ctx context.Context, path string, items []Item) error {
	if err := vacant(path); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(filepath.Dir(path), stagingPattern)
	if err != nil {
		return fmt.Errorf("create a staging directory: %w", err)
	}
	err = publishStaged(ctx, filepath.Join(staging, stagedName), path, items)
	if cleanErr := discard(staging); cleanErr != nil {
		err = errors.Join(err, fmt.Errorf("remove the staging directory %s: %w", staging, cleanErr))
	}
	return err
}

func publishStaged(ctx context.Context, staged, path string, items []Item) error {
	if err := stage(ctx, staged, items); err != nil {
		return err
	}
	if err := vacant(path); err != nil {
		return err
	}
	if err := os.Link(staged, path); err != nil {
		return fmt.Errorf("publish the database: %w", err)
	}
	return syncPath(filepath.Dir(path))
}

func stage(ctx context.Context, staged string, items []Item) error {
	db, err := store.Open(ctx, staged)
	if err != nil {
		return err
	}
	if err = errors.Join(populate(ctx, db, items), db.Close()); err != nil {
		return err
	}
	if err = check(ctx, staged, items); err != nil {
		return err
	}
	if info, statErr := os.Stat(staged + "-wal"); statErr == nil && info.Size() > 0 {
		return errors.New("the staged database still has a write-ahead log")
	}
	return syncPath(staged)
}

func syncPath(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	handle, err := os.Open(filepath.Clean(path))
	if err != nil {
		return err
	}
	return errors.Join(handle.Sync(), handle.Close())
}

func rehearse(ctx context.Context, items []Item) error {
	db, err := store.OpenMemory(ctx)
	if err != nil {
		return err
	}
	return errors.Join(populate(ctx, db, items), db.Close())
}

func populate(ctx context.Context, db *store.Store, items []Item) error {
	for _, item := range items {
		if err := publish(ctx, db, item); err != nil {
			return fmt.Errorf("item %s: %w", item.Params.ID, err)
		}
	}
	return nil
}

func publish(ctx context.Context, db *store.Store, item Item) error {
	stored, err := db.PublishLibraryItem(ctx, item.Params)
	if err != nil {
		return err
	}
	if !item.Bad && !item.UpdatedAt.After(item.Params.PublishedAt) {
		return nil
	}
	_, err = db.MarkLibraryItemBad(ctx, item.Params.ID, item.Bad, stored.UpdatedAt, item.UpdatedAt)
	return err
}
