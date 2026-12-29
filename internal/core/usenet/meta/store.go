package meta

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/sirrobot01/decypharr/internal/fsutil"
)

const (
	extension       = ".meta"
	legacyTemporary = extension + ".tmp"
	temporaryPrefix = ".tmp-"
	temporarySuffix = ".partial"
	dirMode         = 0o750
)

type Store struct {
	dir         string
	codec       codec
	mu          sync.Mutex
	activeTemps map[string]struct{}
	collecting  func(string)
	beforeSync  func(string)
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
	return &Store{dir: dir, codec: c, activeTemps: map[string]struct{}{}}, nil
}

func (s *Store) Close() error { return s.codec.close() }

func (s *Store) Write(manifest Manifest) error {
	path, err := s.path(manifest.ID)
	if err != nil {
		return fmt.Errorf("write NZB manifest: %w", err)
	}
	data, err := s.codec.encode(manifest)
	if err == nil {
		err = s.replace(path, data)
	}
	if err != nil {
		return fmt.Errorf("write NZB manifest %q: %w", manifest.ID, err)
	}
	return nil
}

func (s *Store) createTemp() (*os.File, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	temporary, err := os.CreateTemp(s.dir, temporaryPrefix+"*"+temporarySuffix)
	if err != nil {
		return nil, "", err
	}
	name := filepath.Base(temporary.Name())
	s.activeTemps[name] = struct{}{}
	return temporary, name, nil
}

func (s *Store) releaseTemp(name string) {
	s.mu.Lock()
	delete(s.activeTemps, name)
	s.mu.Unlock()
}

func (s *Store) replace(path string, data []byte) error {
	temporary, tempName, err := s.createTemp()
	if err != nil {
		return err
	}
	_, writeErr := temporary.Write(data)
	if writeErr == nil && s.beforeSync != nil {
		s.beforeSync(temporary.Name())
	}
	if writeErr == nil {
		writeErr = temporary.Sync()
	}
	err = errors.Join(writeErr, temporary.Close())
	if err == nil {
		err = s.rename(temporary.Name(), path, tempName)
	}
	if err != nil {
		removeErr := os.Remove(temporary.Name())
		s.releaseTemp(tempName)
		return errors.Join(err, removeErr)
	}
	return syncDir(s.dir)
}

func (s *Store) rename(from, to, tempName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := os.Rename(from, to)
	if err == nil {
		delete(s.activeTemps, tempName)
	}
	return err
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
	data, err := readBounded(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = s.absent(id)
		}
		if errors.Is(err, errTooLarge) {
			return Manifest{}, &CorruptError{ID: id, Cause: err}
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

func readBounded(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > maxFileBytes {
		return nil, fmt.Errorf("%d bytes on disk: %w", info.Size(), errTooLarge)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxFileBytes+1))
	if err == nil && len(data) > maxFileBytes {
		err = errTooLarge
	}
	return data, err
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
		gone, removeErr := s.removeOlderThan(entry.Name(), now.Add(-minAge))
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
	if temporary(name) {
		return true
	}
	id, manifest := strings.CutSuffix(name, extension)
	return manifest && !keepIDs[id]
}

func temporary(name string) bool {
	return strings.HasSuffix(name, legacyTemporary) ||
		strings.HasPrefix(name, temporaryPrefix) && strings.HasSuffix(name, temporarySuffix)
}

func (s *Store) removeOlderThan(name string, cutoff time.Time) (bool, error) {
	path, err := fsutil.JoinName(s.dir, name)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, active := s.activeTemps[name]; active {
		return false, nil
	}
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.ModTime().After(cutoff) {
		return false, nil
	}
	if s.collecting != nil {
		s.collecting(name)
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
