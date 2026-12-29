package service

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/sirrobot01/decypharr/internal/config"
)

const (
	legacyDir     = "db"
	legacyLibrary = "entries.db"
)

var ErrNotMigrated = errors.New("the library of the previous version was not migrated")

func LegacyStoreDir(cfg *config.Config) string { return filepath.Join(cfg.Dir(), legacyDir) }

func refuseUnmigrated(cfg *config.Config) error {
	if _, err := os.Stat(DatabasePath(cfg)); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	legacy := filepath.Join(LegacyStoreDir(cfg), legacyLibrary)
	_, err := os.Stat(legacy)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	}
	return fmt.Errorf("%w: run `decypharr migrate` first, or move %s away to start with an empty library",
		ErrNotMigrated, LegacyStoreDir(cfg))
}
