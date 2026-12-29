package meta

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/sirrobot01/decypharr/internal/fsutil"
)

const (
	extension     = ".meta"
	temporaryMark = extension + ".tmp"
	dirMode       = 0o750
)

type Store struct {
	dir   string
	codec codec
}

func Open(dir string) (*Store, error) {
	if dir == "" {
		return nil, errors.New("open NZB manifests: no directory")
	}
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return nil, fmt.Errorf("open NZB manifests: %w", err)
	}
	c, err := newCodec()
	if err != nil {
		return nil, fmt.Errorf("open NZB manifests: %w", err)
	}
	return &Store{dir: dir, codec: c}, nil
}

func (s *Store) Close() error { return s.codec.close() }

func (s *Store) Write(manifest Manifest) error {
	path, err := s.path(manifest.ID)
	if err != nil {
		return fmt.Errorf("write NZB manifest: %w", err)
	}
	if err = s.replace(path, manifest.ID, s.codec.encode(manifest)); err != nil {
		return fmt.Errorf("write NZB manifest %q: %w", manifest.ID, err)
	}
	return nil
}

func (s *Store) replace(path, id string, data []byte) error {
	temporary, err := os.CreateTemp(s.dir, id+temporaryMark+"-*")
	if err != nil {
		return err
	}
	_, writeErr := temporary.Write(data)
	if writeErr == nil {
		writeErr = temporary.Sync()
	}
	err = errors.Join(writeErr, temporary.Close())
	if err == nil {
		err = os.Rename(temporary.Name(), path)
	}
	if err != nil {
		return errors.Join(err, os.Remove(temporary.Name()))
	}
	return syncDir(s.dir)
}

func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	handle, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(handle.Sync(), handle.Close())
}

func (s *Store) Read(id string) (Manifest, error) {
	path, err := s.path(id)
	if err != nil {
		return Manifest{}, fmt.Errorf("read NZB manifest: %w", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = s.absent(id)
		}
		return Manifest{}, fmt.Errorf("read NZB manifest %q: %w", id, err)
	}
	manifest, err := s.codec.decode(data)
	if err == nil && manifest.ID != id {
		err = fmt.Errorf("it holds the manifest of %q", manifest.ID)
	}
	if err != nil {
		return Manifest{}, &CorruptError{ID: id, Cause: err}
	}
	return manifest, nil
}

func (s *Store) absent(id string) error {
	if _, err := os.Stat(s.dir); err != nil {
		return fmt.Errorf("manifest directory unavailable: %w", err)
	}
	return &NotFoundError{ID: id}
}

func (s *Store) Exists(id string) (bool, error) {
	path, err := s.path(id)
	if err != nil {
		return false, fmt.Errorf("find NZB manifest: %w", err)
	}
	_, err = os.Stat(path)
	switch {
	case err == nil:
		return true, nil
	case !errors.Is(err, fs.ErrNotExist):
		return false, fmt.Errorf("find NZB manifest %q: %w", id, err)
	}
	if _, dirErr := os.Stat(s.dir); dirErr != nil {
		return false, fmt.Errorf("manifest directory unavailable: %w", dirErr)
	}
	return false, nil
}

func (s *Store) Delete(id string) error {
	path, err := s.path(id)
	if err != nil {
		return fmt.Errorf("delete NZB manifest: %w", err)
	}
	if err = os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("delete NZB manifest %q: %w", id, err)
	}
	return nil
}

func (s *Store) GCOrphans(
	ctx context.Context, keepIDs map[string]bool, minAge time.Duration, now time.Time,
) ([]string, error) {
	if keepIDs == nil {
		return nil, errors.New("collect orphan manifests: the referenced IDs are unknown")
	}
	if minAge <= 0 {
		return nil, errors.New("collect orphan manifests: a minimum age protects manifests not yet committed")
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("collect orphan manifests: %w", err)
	}
	var removed []string
	var failures []error
	for _, entry := range entries {
		if err = ctx.Err(); err != nil {
			return removed, fmt.Errorf("collect orphan manifests: %w", err)
		}
		if !orphan(entry, keepIDs) {
			continue
		}
		gone, removeErr := s.removeOlderThan(entry, now.Add(-minAge))
		failures = append(failures, removeErr)
		if gone {
			removed = append(removed, entry.Name())
		}
	}
	if err = errors.Join(failures...); err != nil {
		return removed, fmt.Errorf("collect orphan manifests: %w", err)
	}
	return removed, nil
}

func orphan(entry fs.DirEntry, keepIDs map[string]bool) bool {
	name := entry.Name()
	if !entry.Type().IsRegular() {
		return false
	}
	if strings.Contains(name, temporaryMark) {
		return true
	}
	id, manifest := strings.CutSuffix(name, extension)
	return manifest && !keepIDs[id]
}

func (s *Store) removeOlderThan(entry fs.DirEntry, cutoff time.Time) (bool, error) {
	info, err := entry.Info()
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.ModTime().After(cutoff) {
		return false, nil
	}
	path, err := fsutil.JoinName(s.dir, entry.Name())
	if err != nil {
		return false, err
	}
	if err = os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	return true, nil
}

func (s *Store) path(id string) (string, error) {
	if id == "" {
		return "", fmt.Errorf("empty id: %w", fsutil.ErrUnsafeName)
	}
	return fsutil.JoinName(s.dir, id+extension)
}
