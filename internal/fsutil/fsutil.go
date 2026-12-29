// Package fsutil creates the directory trees decypharr shares with other
// services (the *arr apps, media servers) through a common group.
package fsutil

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ErrUnsafeName reports a name that is not one local path element.
var ErrUnsafeName = errors.New("not a single local path element")

// JoinName joins dir and name, where name comes from outside (a debrid
// provider, an NZB) and must stay inside dir: it must be one local path
// element, so separators, "..", absolute paths, NUL and, on Windows,
// reserved names are refused.
func JoinName(dir, name string) (string, error) {
	if !isElement(name) {
		return "", fmt.Errorf("%q: %w", name, ErrUnsafeName)
	}
	return filepath.Join(dir, name), nil
}

func isElement(name string) bool {
	return name != "." && filepath.IsLocal(name) && !strings.ContainsRune(name, 0) &&
		!strings.ContainsRune(name, '/') && !strings.ContainsRune(name, filepath.Separator)
}

// CreateShared creates path with mode's permission bits (less the process
// umask) if it does not exist yet; an existing file is left as it is. It is
// for files a third-party writer then opens without choosing a mode.
func CreateShared(path string, mode fs.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, mode.Perm())
	if err != nil {
		return err
	}
	return f.Close()
}

// MkdirShared creates path and any missing parents with mode's permission
// bits (less the process umask). When mode has the setgid bit, every
// directory it creates gets it too, so files and directories created inside
// inherit the directory's group.
func MkdirShared(path string, mode fs.FileMode) error {
	created := missingDirs(path)
	if err := os.MkdirAll(path, mode.Perm()); err != nil {
		return err
	}
	if mode&fs.ModeSetgid == 0 {
		return nil
	}
	for _, dir := range created {
		if err := addSetgid(dir); err != nil {
			return err
		}
	}
	return nil
}

// missingDirs lists path and its ancestors that do not exist yet, outermost
// first.
func missingDirs(path string) []string {
	var missing []string
	for dir := filepath.Clean(path); ; dir = filepath.Dir(dir) {
		if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
			break
		}
		missing = append([]string{dir}, missing...)
		if parent := filepath.Dir(dir); parent == dir {
			break
		}
	}
	return missing
}

// addSetgid sets the setgid bit on dir, keeping its permission bits (mkdir
// on Linux ignores setgid in its mode argument).
func addSetgid(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSetgid != 0 {
		return nil
	}
	return os.Chmod(dir, info.Mode().Perm()|fs.ModeSetgid)
}

var ErrNotDirectory = errors.New("it is a symlink or no directory")

func OpenRoot(path string) (*os.Root, error) {
	return OpenTree(path, 0, false)
}

// OpenTree opens path as an [os.Root], creating missing components when create
// is true, without following a symlink at any component along path.
func OpenTree(path string, mode fs.FileMode, create bool) (*os.Root, error) {
	if path == "" {
		return nil, ErrNotDirectory
	}
	clean := filepath.Clean(path)
	var (
		base string
		rest string
	)
	if filepath.IsAbs(clean) {
		vol := filepath.VolumeName(clean)
		base = vol + string(filepath.Separator)
		rest = strings.TrimPrefix(clean[len(vol):], string(filepath.Separator))
	} else {
		if !filepath.IsLocal(clean) {
			return nil, fmt.Errorf("%q: %w", path, ErrUnsafeName)
		}
		base = "."
		if clean != "." {
			rest = clean
		}
	}
	cur, err := os.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	for part := range strings.SplitSeq(rest, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		next, stepErr := OpenDir(cur, part, mode, create)
		_ = cur.Close()
		if stepErr != nil {
			return nil, stepErr
		}
		cur = next
	}
	return cur, nil
}

func OpenDir(at *os.Root, name string, mode fs.FileMode, create bool) (*os.Root, error) {
	made := false
	info, err := at.Lstat(name)
	if create && errors.Is(err, fs.ErrNotExist) {
		err = at.Mkdir(name, mode.Perm())
		made = err == nil
		if made || errors.Is(err, fs.ErrExist) {
			info, err = at.Lstat(name)
		}
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, ErrNotDirectory
	}
	child, err := at.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	if child, err = verified(child, info); err != nil {
		return nil, err
	}
	if made && mode&fs.ModeSetgid != 0 {
		if err = child.Chmod(".", info.Mode().Perm()|fs.ModeSetgid); err != nil {
			return nil, errors.Join(err, child.Close())
		}
	}
	return child, nil
}

func verified(opened *os.Root, seen fs.FileInfo) (*os.Root, error) {
	info, err := opened.Stat(".")
	if err == nil && !os.SameFile(seen, info) {
		err = errors.New("it changed while it was opened")
	}
	if err != nil {
		return nil, errors.Join(err, opened.Close())
	}
	return opened, nil
}
