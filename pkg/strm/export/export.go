package export

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"sync"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/fsutil"
	"github.com/sirrobot01/decypharr/internal/task"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/library"
	"github.com/sirrobot01/decypharr/pkg/strm"
)

// maxStrmRead bounds .strm content reads; canonical URLs are far smaller.
const maxStrmRead = 8 << 10

type Library interface {
	Entries() []*library.Entry
	Entry(itemID string) (*library.Entry, bool)
	EntryByFolder(folder string) (*library.Entry, bool)
}

// Reconciler maintains the STRM export tree and its sidecar files.
// It removes stale files only when their URLs name this server and an item
// the library no longer exports there. treeMu makes each look at the library
// and the change to the tree that follows from it one step, so a sweep never
// removes what a concurrent sync published. It is not held while a sidecar
// downloads; fetching admits one download at a time instead.
type Reconciler struct {
	config     *config.Store
	library    Library
	group      *task.Group
	openStream func(context.Context, *library.Entry, string) (io.ReadCloser, error)
	logger     zerolog.Logger
	sweepMu    sync.Mutex
	treeMu     sync.Mutex
	fetching   chan struct{}
}

// NewReconciler creates the export service with its library and stream
// source. Its background work runs as tasks of g. STRM settings are read live
// from cfg.
func NewReconciler(
	g *task.Group,
	cfg *config.Store,
	entries Library,
	openStream func(context.Context, *library.Entry, string) (io.ReadCloser, error),
	logger zerolog.Logger,
) *Reconciler {
	return &Reconciler{group: g, config: cfg, library: entries, openStream: openStream,
		fetching: make(chan struct{}, 1), logger: logger.With().Str("component", "strm").Logger()}
}

// Report is the outcome of a reconcile pass.
type Report struct {
	Entries  int      `json:"entries"`
	Verified int      `json:"verified"`
	Written  int      `json:"written"`
	Sidecars int      `json:"sidecars"`
	Deleted  int      `json:"deleted"`
	Errors   []string `json:"errors,omitempty"`
}

func (r *Report) addError(err error) {
	r.Errors = append(r.Errors, err.Error())
}

type strmTarget struct {
	fileID  string
	name    string
	content string
}

// desired returns the .strm files and sidecar downloads an entry should have.
// Files whose provider name is not a single path element are reported and
// skipped: their path would leave the entry's folder.
func (s *Reconciler) desired(entry *library.Entry, rep *Report) ([]strmTarget, []store.LibraryFileSnapshot) {
	cfg := s.config.Get()
	base := strm.BaseURL(cfg)
	maxSidecar := cfg.Strm.SidecarMaxBytes()

	var targets []strmTarget
	var sidecars []store.LibraryFileSnapshot
	for _, f := range entry.LiveFiles() {
		switch {
		case utils.IsVideoFile(f.Name):
			name := strm.FileName(f.Name, cfg.Strm.KeepMediaExtension)
			if _, err := fsutil.JoinName("", name); err != nil {
				rep.addError(fmt.Errorf("strm for %s: %w", entry.ID, err))
				continue
			}
			targets = append(targets, strmTarget{
				fileID:  f.ID,
				name:    name,
				content: strm.FileURL(base, cfg.Strm.Secret, entry.ID, f.ID, f.Name),
			})
		case cfg.Strm.SidecarsEnabled() && strm.IsSidecar(f.Name) && f.SizeBytes > 0 && f.SizeBytes <= maxSidecar:
			if _, err := fsutil.JoinName("", f.Name); err != nil {
				rep.addError(fmt.Errorf("sidecar for %s: %w", entry.ID, err))
				continue
			}
			sidecars = append(sidecars, f)
		}
	}
	return targets, sidecars
}

// active reports whether STRM export is on. A nil Reconciler is inactive.
func (s *Reconciler) active() bool {
	return s != nil && s.config.Get().Strm.Active()
}

// SyncEntryAsync reconciles one entry's export folder in the background —
// the post-download and entry-updated trigger. Only entries the library still
// holds are exported; their URLs must resolve.
func (s *Reconciler) SyncEntryAsync(entry *library.Entry) {
	if !s.active() {
		return
	}
	err := s.group.Go("sync "+entry.ID, func(ctx context.Context) error {
		rep := &Report{}
		s.syncEntry(ctx, entry.ID, rep)
		for _, e := range rep.Errors {
			s.logger.Warn().Str("entry", entry.Folder).Msg("strm sync: " + e)
		}
		return nil
	})
	if err != nil {
		s.logger.Debug().Err(err).Str("entry", entry.Folder).Msg("strm sync dropped")
	}
}

// syncEntry reconciles one entry's folder as the library holds it now:
// (re)write desired .strm files, remove stale ones this entry owns, download
// missing sidecars.
func (s *Reconciler) syncEntry(ctx context.Context, itemID string, rep *Report) {
	for _, file := range s.writeEntry(itemID, rep) {
		if ctx.Err() != nil {
			return
		}
		fetched, err := s.syncSidecar(ctx, itemID, file)
		if err != nil {
			rep.addError(fmt.Errorf("sidecar %s: %w", file.Name, err))
			continue
		}
		if fetched {
			rep.Sidecars++
		}
	}
}

func (s *Reconciler) writeEntry(itemID string, rep *Report) []store.LibraryFileSnapshot {
	s.treeMu.Lock()
	defer s.treeMu.Unlock()
	entry, found := s.library.Entry(itemID)
	if !found || len(entry.Files) == 0 {
		return nil
	}
	rep.Entries++
	targets, sidecars := s.desired(entry, rep)
	cfg := s.config.Get()
	dir, err := openFolder(cfg, entry.Folder, len(targets) > 0)
	if errors.Is(err, fs.ErrNotExist) {
		return sidecars
	}
	if err != nil {
		rep.addError(fmt.Errorf("export folder %s: %w", entry.Folder, err))
		return nil
	}
	defer dir.Close()
	base := strm.BaseURL(cfg)
	mode := cfg.SharedFileModeValue()
	for _, target := range targets {
		writeTarget(dir, mode, base, target, rep)
	}
	s.removeStale(dir, entry, targets, rep)
	return sidecars
}

func writeTarget(dir *os.Root, mode fs.FileMode, base string, target strmTarget, rep *Report) {
	existing, statErr := dir.Lstat(target.name)
	switch {
	case statErr == nil && existing.Mode().IsRegular():
		current, ok := readStrm(dir, target.name)
		if !ok {
			rep.addError(fmt.Errorf("strm %s: refusing to overwrite foreign file", target.name))
			return
		}
		if _, ours := strm.Owned(base, current); !ours {
			rep.addError(fmt.Errorf("strm %s: refusing to overwrite foreign file", target.name))
			return
		}
		if current == target.content {
			rep.Verified++
			return
		}
	case statErr != nil && !errors.Is(statErr, fs.ErrNotExist):
		rep.addError(fmt.Errorf("strm %s: %w", target.name, statErr))
		return
	}
	if writeErr := writeStrm(dir, mode, target); writeErr != nil {
		rep.addError(fmt.Errorf("strm %s: %w", target.name, writeErr))
		return
	}
	rep.Written++
}

func writeStrm(dir *os.Root, mode fs.FileMode, target strmTarget) error {
	partial := partialName(target.fileID)
	if err := stage(dir, partial, mode, func(into io.Writer) error {
		_, err := io.WriteString(into, target.content)
		return err
	}); err != nil {
		return err
	}
	return place(dir, partial, target.name)
}

// removeStale deletes .strm files in the entry's folder that carry this
// entry's item ID but are no longer desired (renamed by a repair, naming
// config changed). Other entries may share the folder name; their files are
// left alone.
func (s *Reconciler) removeStale(dir *os.Root, entry *library.Entry, targets []strmTarget, rep *Report) {
	for _, held := range exports(dir, strm.BaseURL(s.config.Get())) {
		if held.owner != entry.ID || names(targets, held.name) {
			continue
		}
		if err := dir.Remove(held.name); err != nil {
			rep.addError(err)
			continue
		}
		rep.Deleted++
	}
}

func names(targets []strmTarget, name string) bool {
	return slices.ContainsFunc(targets, func(target strmTarget) bool { return target.name == name })
}

func (s *Reconciler) syncSidecar(
	ctx context.Context, itemID string, file store.LibraryFileSnapshot,
) (bool, error) {
	select {
	case s.fetching <- struct{}{}:
		defer func() { <-s.fetching }()
	case <-ctx.Done():
		return false, ctx.Err()
	}
	entry, found := s.library.Entry(itemID)
	if !found || !holds(entry, file) {
		return false, nil
	}
	cfg := s.config.Get()
	dir, err := openFolder(cfg, entry.Folder, true)
	if err != nil {
		return false, err
	}
	defer dir.Close()
	if size, ok := regular(dir, file.Name); ok && size == file.SizeBytes {
		return false, nil
	}
	partial := partialName(file.ID)
	if err = stage(dir, partial, cfg.SharedFileModeValue(), func(into io.Writer) error {
		return s.fetch(ctx, entry, file, into)
	}); err != nil {
		return false, err
	}
	return s.publishSidecar(cfg, dir, entry, file, partial)
}

func (s *Reconciler) publishSidecar(
	cfg *config.Config, dir *os.Root, entry *library.Entry, file store.LibraryFileSnapshot, partial string,
) (bool, error) {
	s.treeMu.Lock()
	defer s.treeMu.Unlock()
	current, found := s.library.Entry(entry.ID)
	if found && current.Folder == entry.Folder && holds(current, file) {
		return true, place(dir, partial, file.Name)
	}
	err := dir.Remove(partial)
	tree, openErr := openTree(cfg, false)
	if openErr != nil {
		return false, errors.Join(err, openErr)
	}
	prune(tree, entry.Folder)
	return false, errors.Join(err, tree.Close())
}

func holds(entry *library.Entry, file store.LibraryFileSnapshot) bool {
	held, found := entry.File(file.Name)
	return found && held.ID == file.ID && held.SizeBytes == file.SizeBytes
}

func (s *Reconciler) fetch(
	ctx context.Context, entry *library.Entry, file store.LibraryFileSnapshot, into io.Writer,
) error {
	stream, err := s.openStream(ctx, entry, file.Name)
	if err != nil {
		return err
	}
	defer stream.Close()
	n, err := io.Copy(into, io.LimitReader(stream, file.SizeBytes))
	if err == nil && n != file.SizeBytes {
		err = fmt.Errorf("short download: %d of %d bytes", n, file.SizeBytes)
	}
	return err
}

// Sweep reconciles the whole export tree: every entry's folder is synced,
// then any .strm left in the tree that is ours but no longer desired —
// deleted entries, renamed files, stale folder names — is removed, pruning
// directories that become empty.
func (s *Reconciler) Sweep(ctx context.Context) (*Report, error) {
	if !s.active() {
		return nil, fmt.Errorf("strm is disabled or has no path configured")
	}
	cfg := s.config.Get()

	s.sweepMu.Lock()
	defer s.sweepMu.Unlock()

	rep := &Report{}
	for _, entry := range s.library.Entries() {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return rep, ctxErr
		}
		s.syncEntry(ctx, entry.ID, rep)
	}
	tree, err := openTree(cfg, false)
	if errors.Is(err, fs.ErrNotExist) {
		return rep, nil
	}
	if err != nil {
		return rep, fmt.Errorf("open the strm folder: %w", err)
	}
	defer tree.Close()
	base := strm.BaseURL(cfg)
	for _, held := range exports(tree, base) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return rep, ctxErr
		}
		s.dropStale(tree, held.name, base, rep)
	}
	return rep, nil
}

func (s *Reconciler) dropStale(tree *os.Root, name, base string, rep *Report) {
	s.treeMu.Lock()
	defer s.treeMu.Unlock()
	owner, ours := ownedBy(tree, name, base)
	if !ours || s.wanted(owner, name) {
		return
	}
	if err := tree.Remove(name); err != nil {
		rep.addError(err)
		return
	}
	rep.Deleted++
	prune(tree, path.Dir(name))
}

func (s *Reconciler) wanted(itemID, name string) bool {
	entry, found := s.library.Entry(itemID)
	if !found {
		return false
	}
	targets, _ := s.desired(entry, &Report{})
	return path.Dir(name) == entry.Folder && names(targets, path.Base(name))
}

// SweepAsync runs a background sweep — the regenerate, config-change, and
// startup trigger. A no-op while strm is disabled.
func (s *Reconciler) SweepAsync(reason string) {
	if !s.active() {
		return
	}
	err := s.group.Go("sweep", func(ctx context.Context) error {
		rep, err := s.Sweep(ctx)
		if err != nil {
			s.logger.Warn().Err(err).Str("reason", reason).Msg("strm sweep failed")
			return nil
		}
		s.logger.Info().
			Str("reason", reason).
			Int("entries", rep.Entries).
			Int("written", rep.Written).
			Int("verified", rep.Verified).
			Int("sidecars", rep.Sidecars).
			Int("deleted", rep.Deleted).
			Int("errors", len(rep.Errors)).
			Msg("strm sweep complete")
		return nil
	})
	if err != nil {
		s.logger.Debug().Err(err).Str("reason", reason).Msg("strm sweep dropped")
	}
}

// RemoveEntryAsync deletes an entry's .strm files right after the entry is
// deleted, so its folder doesn't linger until the next sweep. Only files
// carrying the entry's item ID are removed.
func (s *Reconciler) RemoveEntryAsync(entry *library.Entry) {
	if !s.active() {
		return
	}
	err := s.group.Go("remove "+entry.ID, func(context.Context) error {
		s.removeEntry(entry)
		return nil
	})
	if err != nil {
		// The startup sweep would not find the sidecars, so delete now.
		s.logger.Debug().Err(err).Str("entry", entry.Folder).Msg("strm remove runs inline")
		s.removeEntry(entry)
	}
}

func (s *Reconciler) removeEntry(entry *library.Entry) {
	s.treeMu.Lock()
	defer s.treeMu.Unlock()
	cfg := s.config.Get()
	tree, err := openTree(cfg, false)
	if err != nil {
		s.notRemoved(entry, err)
		return
	}
	defer tree.Close()
	dir, err := fsutil.OpenDir(tree, entry.Folder, cfg.SharedDirModeValue(), false)
	if err != nil {
		s.notRemoved(entry, err)
		return
	}
	defer dir.Close()
	for _, held := range exports(dir, strm.BaseURL(cfg)) {
		if held.owner == entry.ID && !s.wanted(entry.ID, path.Join(entry.Folder, held.name)) {
			err = errors.Join(err, dir.Remove(held.name))
		}
	}
	current, shown := s.library.EntryByFolder(entry.Folder)
	for _, file := range entry.Files {
		if !strm.IsSidecar(file.Name) || shown && wantsFile(current, file.Name) {
			continue
		}
		if size, ok := regular(dir, file.Name); ok && size == file.SizeBytes {
			err = errors.Join(err, dir.Remove(file.Name))
		}
	}
	if err != nil {
		s.notRemoved(entry, err)
	}
	prune(tree, entry.Folder)
}

func wantsFile(entry *library.Entry, name string) bool {
	_, found := entry.File(name)
	return found
}

func (s *Reconciler) notRemoved(entry *library.Entry, err error) {
	if !errors.Is(err, fs.ErrNotExist) {
		s.logger.Warn().Err(err).Str("entry", entry.Folder).Msg("Could not remove an entry's strm files")
	}
}
