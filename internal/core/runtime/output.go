package runtime

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/pkg/strm"
)

const (
	partialPrefix  = ".decypharr-"
	partialSuffix  = ".partial"
	streamSuffix   = ".strm"
	longestStream  = 8 << 10
	outsideOfRoots = "it is not strictly below the download root"
)

type plannedOutput struct {
	file    plannedFile
	name    string
	partial string
	stream  bool
}

func (r *Runtime) layout(st grab.State, files []plannedFile) []plannedOutput {
	streaming := st.Admission.DownloadAction == profile.ActionSTRM
	copies := r.downloader(st.Protocol) != nil
	out := make([]plannedOutput, 0, len(files))
	for _, file := range files {
		copied := copies && strm.IsSidecar(file.Name)
		out = append(out, plannedOutput{file: file, stream: streaming && !copied})
	}
	slices.SortStableFunc(out, func(a, b plannedOutput) int {
		if a.stream != b.stream {
			if b.stream {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.file.RelPath, b.file.RelPath)
	})
	taken := newReserved()
	for i := range out {
		name := out[i].file.RelPath
		if out[i].stream {
			name = strm.FileName(out[i].file.RelPath, false)
			if !taken.free(name) {
				name = strm.FileName(out[i].file.RelPath, true)
			}
		}
		out[i].name = taken.distinct(name)
	}
	for i := range out {
		out[i].partial = taken.distinct(partialPrefix + out[i].file.ID + partialSuffix)
	}
	return out
}

type grabDir struct {
	parent *os.Root
	root   *os.Root
	name   string
}

func (d grabDir) close() { _ = errors.Join(d.root.Close(), d.parent.Close()) }

func (d grabDir) removeIfEmpty() { _ = d.parent.Remove(d.name) }

func (r *Runtime) checkRoot() (fs.FileInfo, error) {
	linked, err := os.Lstat(filepath.Clean(r.config.DownloadRoot))
	if err != nil {
		return nil, fmt.Errorf("inspect the download root: %w", err)
	}
	if !linked.IsDir() {
		return nil, errors.New("the download root is a symlink or no directory")
	}
	return linked, nil
}

func (r *Runtime) grabPath(st grab.State) ([]string, error) {
	given := st.Admission.DownloadDir
	if !filepath.IsAbs(given) || slices.Contains(strings.Split(filepath.ToSlash(given), "/"), "..") {
		return nil, fmt.Errorf("the grab directory %q: %s", given, outsideOfRoots)
	}
	below, err := filepath.Rel(filepath.Clean(r.config.DownloadRoot), filepath.Clean(given))
	if err != nil || below == "." || !filepath.IsLocal(below) {
		return nil, fmt.Errorf("the grab directory %q: %s", given, outsideOfRoots)
	}
	if filepath.Base(below) != st.ID {
		return nil, fmt.Errorf("the grab directory %q is not named after the grab", given)
	}
	return strings.Split(below, string(filepath.Separator)), nil
}

func (r *Runtime) openGrabDir(st grab.State, create bool) (grabDir, error) {
	parts, err := r.grabPath(st)
	if err != nil {
		return grabDir{}, err
	}
	linked, err := r.checkRoot()
	if err != nil {
		return grabDir{}, err
	}
	parent, err := os.OpenRoot(filepath.Clean(r.config.DownloadRoot))
	if err != nil {
		return grabDir{}, err
	}
	if opened, statErr := parent.Stat("."); statErr != nil || !os.SameFile(linked, opened) {
		return grabDir{}, errors.Join(errors.New("the download root changed while it was opened"), parent.Close())
	}
	for i, part := range parts {
		child, stepErr := r.descend(parent, part, create)
		if stepErr != nil {
			return grabDir{}, errors.Join(
				fmt.Errorf("open %q: %w", filepath.Join(parts[:i+1]...), stepErr),
				parent.Close(),
			)
		}
		if i == len(parts)-1 {
			return grabDir{parent: parent, root: child, name: part}, nil
		}
		_ = parent.Close()
		parent = child
	}
	return grabDir{}, parent.Close()
}

func (r *Runtime) descend(at *os.Root, name string, create bool) (*os.Root, error) {
	made := false
	info, err := at.Lstat(name)
	if create && errors.Is(err, fs.ErrNotExist) {
		err = at.Mkdir(name, r.config.DirMode.Perm())
		made = err == nil
		if made || errors.Is(err, fs.ErrExist) {
			info, err = at.Lstat(name)
		}
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("it is a symlink or no directory")
	}
	child, err := at.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := child.Stat(".")
	if err == nil && !os.SameFile(info, opened) {
		err = errors.New("it changed while it was opened")
	}
	if err == nil && made && r.config.DirMode&fs.ModeSetgid != 0 {
		err = child.Chmod(".", opened.Mode().Perm()|fs.ModeSetgid)
	}
	if err != nil {
		return nil, errors.Join(err, child.Close())
	}
	return child, nil
}

type output struct {
	grabDir

	dirMode  fs.FileMode
	fileMode fs.FileMode
}

func (r *Runtime) openOutput(ctx context.Context, st grab.State) (output, error) {
	dir, err := r.openGrabDir(st, true)
	if err != nil {
		return output{}, err
	}
	held, found, err := r.store.GetGrab(ctx, st.ID)
	if err == nil && found && held.State.Phase == grab.PhaseActing {
		return output{grabDir: dir, dirMode: r.config.DirMode, fileMode: r.config.FileMode}, nil
	}
	defer dir.close()
	if err == nil {
		err = errors.New("the grab is no longer acting")
		dir.removeIfEmpty()
	}
	return output{}, err
}

func (o output) put(planned plannedOutput, fill func(partial string) error) error {
	if dir := path.Dir(planned.name); dir != "." {
		if err := o.ensureDir(dir); err != nil {
			return err
		}
	}
	if err := o.clear(planned.partial); err != nil {
		return err
	}
	err := fill(planned.partial)
	if err == nil {
		err = o.root.Rename(planned.partial, planned.name)
	}
	if err != nil {
		return errors.Join(err, o.clear(planned.partial))
	}
	return nil
}

func (o output) ensureDir(dir string) error {
	current := ""
	for part := range strings.SplitSeq(path.Clean(dir), "/") {
		if part == "" || part == "." {
			continue
		}
		if current == "" {
			current = part
		} else {
			current = current + "/" + part
		}
		info, err := o.root.Lstat(current)
		if errors.Is(err, fs.ErrNotExist) {
			err = o.root.Mkdir(current, o.dirMode.Perm())
			if err == nil || errors.Is(err, fs.ErrExist) {
				info, err = o.root.Lstat(current)
			}
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("output directory %q is a symlink or no directory", current)
		}
	}
	return nil
}

func (o output) clear(name string) error {
	if err := o.root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (o output) link(planned plannedOutput, target string) error {
	if dir := path.Dir(planned.name); dir != "." {
		if err := o.ensureDir(dir); err != nil {
			return err
		}
	}
	if current, err := o.root.Readlink(planned.name); err == nil && current == target {
		return nil
	}
	return o.put(planned, func(partial string) error { return o.root.Symlink(target, partial) })
}

func (o output) write(planned plannedOutput, fill func(io.Writer) error) error {
	return o.put(planned, func(partial string) error {
		file, err := o.root.OpenFile(partial, os.O_CREATE|os.O_EXCL|os.O_WRONLY, o.fileMode.Perm())
		if err != nil {
			return err
		}
		return errors.Join(fill(file), file.Sync(), file.Close())
	})
}

func (o output) complete(name string, size int64) bool {
	info, err := o.root.Lstat(name)
	return err == nil && info.Mode().IsRegular() && size > 0 && info.Size() == size
}

type catalog struct {
	mountRoot string
	known     bool
	targets   map[string]bool
	fileIDs   map[string]bool
}

func (r *Runtime) catalogOf(item store.LibraryItemSnapshot, known bool) catalog {
	out := catalog{
		mountRoot: filepath.Clean(r.config.MountRoot), known: known,
		targets: map[string]bool{}, fileIDs: map[string]bool{},
	}
	for _, file := range item.Files {
		out.targets[filepath.Join(item.MountPath, file.Name)], out.fileIDs[file.ID] = true, true
	}
	return out
}

func (c catalog) dangles(root *os.Root, name string, entry fs.DirEntry) bool {
	if entry.Type()&fs.ModeSymlink != 0 {
		target, err := root.Readlink(name)
		if err != nil {
			return false
		}
		below, err := filepath.Rel(c.mountRoot, target)
		return err == nil && filepath.IsLocal(below) && !c.targets[filepath.Clean(target)]
	}
	info, err := entry.Info()
	if err != nil || !entry.Type().IsRegular() || path.Ext(name) != streamSuffix || info.Size() > longestStream {
		return false
	}
	text, err := root.ReadFile(name)
	if err != nil {
		return false
	}
	_, fileID, ours := strm.ParseURL(string(text))
	return ours && (!c.known || !c.fileIDs[fileID])
}

func (r *Runtime) dropDangling(ctx context.Context, st grab.State) error {
	action := st.Admission.DownloadAction
	if action != profile.ActionSymlink && action != profile.ActionSTRM {
		return nil
	}
	item, known, err := r.store.GetLibraryItem(ctx, st.LookupKey)
	if err != nil {
		return err
	}
	dir, err := r.openGrabDir(st, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.close()
	held := r.catalogOf(item, known)
	var dangling []string
	err = fs.WalkDir(dir.root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr == nil && !entry.IsDir() && held.dangles(dir.root, name, entry) {
			dangling = append(dangling, name)
		}
		return walkErr
	})
	for _, name := range dangling {
		err = errors.Join(err, dir.root.Remove(name))
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if dir.root.Remove(parent) != nil {
				break
			}
		}
	}
	if len(dangling) > 0 {
		dir.removeIfEmpty()
		r.log.Info().Str("grab_id", st.ID).Strs("files", dangling).
			Msg("Removed outputs that point at nothing in the library")
	}
	return err
}
