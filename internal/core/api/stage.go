package api

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	stagingDirMode   = 0o700
	stagedFileMode   = 0o600
	torrentExtension = ".torrent"
	nzbExtension     = ".nzb"
)

type Stager interface {
	Stage(name string, content []byte) (string, error)
	Discard(path string) error
	Sweep(ctx context.Context, keep map[string]bool, cutoff time.Time) ([]string, error)
}

type FileStager struct {
	dir string
}

func NewFileStager(dir string) FileStager { return FileStager{dir: dir} }

func (s FileStager) Stage(name string, content []byte) (string, error) {
	if !filepath.IsAbs(s.dir) || name != filepath.Base(name) || !filepath.IsLocal(name) {
		return "", fmt.Errorf("stage %q in %q: not a file in an absolute directory", name, s.dir)
	}
	if err := os.MkdirAll(s.dir, stagingDirMode); err != nil {
		return "", fmt.Errorf("stage %s: %w", name, err)
	}
	staged := filepath.Join(s.dir, name)
	file, err := os.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, stagedFileMode)
	if err != nil {
		return "", fmt.Errorf("stage %s: %w", name, err)
	}
	_, writeErr := file.Write(content)
	if err = errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return "", fmt.Errorf("stage %s: %w", name, errors.Join(err, s.Discard(staged)))
	}
	return staged, nil
}

func (s FileStager) Discard(path string) error {
	if filepath.Dir(path) != filepath.Clean(s.dir) {
		return fmt.Errorf("discard %q: not a staged file", path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("discard %s: %w", path, err)
	}
	return nil
}

func (s FileStager) Sweep(ctx context.Context, keep map[string]bool, cutoff time.Time) ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("sweep staged files: %w", err)
	}
	var removed []string
	var failures []error
	for _, entry := range entries {
		if err = ctx.Err(); err != nil {
			return removed, fmt.Errorf("sweep staged files: %w", err)
		}
		gone, removeErr := s.sweep(entry, keep, cutoff)
		failures = append(failures, removeErr)
		if gone {
			removed = append(removed, entry.Name())
		}
	}
	return removed, errors.Join(failures...)
}

func (s FileStager) sweep(entry fs.DirEntry, keep map[string]bool, cutoff time.Time) (bool, error) {
	extension := filepath.Ext(entry.Name())
	staged := extension == torrentExtension || extension == nzbExtension
	if !staged || !entry.Type().IsRegular() || keep[strings.TrimSuffix(entry.Name(), extension)] {
		return false, nil
	}
	info, err := entry.Info()
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil || info.ModTime().After(cutoff) {
		return false, err
	}
	if err = s.Discard(filepath.Join(s.dir, entry.Name())); err != nil {
		return false, err
	}
	return true, nil
}
