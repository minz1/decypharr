package api

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

const stagingDirMode = 0o700

type Stager interface {
	Stage(name string, content []byte) (string, error)
	Discard(path string) error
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
	temporary, err := os.CreateTemp(s.dir, name+".*.tmp")
	if err != nil {
		return "", fmt.Errorf("stage %s: %w", name, err)
	}
	_, writeErr := temporary.Write(content)
	staged := filepath.Join(s.dir, name)
	err = errors.Join(writeErr, temporary.Sync(), temporary.Close())
	if err == nil {
		err = os.Rename(temporary.Name(), staged)
	}
	if err != nil {
		return "", fmt.Errorf("stage %s: %w", name, errors.Join(err, s.Discard(temporary.Name())))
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
