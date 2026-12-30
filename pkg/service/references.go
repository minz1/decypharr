package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/pkg/library"
)

const (
	maxLinkHops   = 8
	percent       = 100
	keptPercent   = 90
	noLinkedItems = "no link under %s leads to a library item: is the folder mounted?"
)

var ErrPruneDisabled = errors.New("prune is disabled")

type referenceScan struct {
	links      int
	dangling   int
	referenced map[string]bool
}

type lookupFunc func(folder, file string) []string

type references struct {
	roots []string
	mount string
	log   zerolog.Logger

	mu       sync.Mutex
	library  *library.Library
	baseline int
	last     PruneStatus
	// scanned reports whether the pass in flight has completed a scan; last.Links,
	// Referenced and Dangling are only that pass's when it has.
	scanned bool
}

type PruneStatus struct {
	RanAt      time.Time `json:"ran_at,omitzero"`
	Aborted    string    `json:"aborted"`
	Links      int       `json:"links"`
	Referenced int       `json:"referenced"`
	Dangling   int       `json:"dangling"`
	Marked     int       `json:"marked"`
	Cleared    int       `json:"cleared"`
	Deleted    int       `json:"deleted"`
	Unknown    int       `json:"unknown"`
}

type PruneCandidate struct {
	ItemID            string    `json:"item_id"`
	Name              string    `json:"name"`
	Provider          string    `json:"provider"`
	Size              int64     `json:"size"`
	UnreferencedSince time.Time `json:"unreferenced_since"`
	EligibleAt        time.Time `json:"eligible_at"`
}

func newReferences(roots []string, mountPath string, log ...zerolog.Logger) *references {
	logger := zerolog.Nop()
	if len(log) > 0 {
		logger = log[0]
	}
	return &references{roots: roots, mount: filepath.Clean(mountPath), log: logger}
}

func (r *references) follow(held *library.Library) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.library = held
}

func (r *references) References(
	ctx context.Context, items []store.LibraryItemSnapshot,
) (map[string]runtime.Reference, error) {
	r.mu.Lock()
	r.scanned = false
	r.mu.Unlock()
	scan, err := r.scan(ctx, r.finder(items))
	if err != nil {
		return nil, err
	}
	if err = r.accept(scan); err != nil {
		return nil, err
	}
	out := make(map[string]runtime.Reference, len(items))
	for _, item := range items {
		out[item.ID] = runtime.Unreferenced
		if scan.referenced[item.ID] {
			out[item.ID] = runtime.Referenced
		}
	}
	return out, nil
}

func (r *references) finder(items []store.LibraryItemSnapshot) lookupFunc {
	r.mu.Lock()
	held := r.library
	r.mu.Unlock()
	entries := make(map[string]*library.Entry, len(items))
	if held != nil {
		for _, entry := range held.All() {
			entries[entry.ID] = entry
		}
	}
	for _, item := range items {
		entries[item.ID] = library.NewEntry(item)
	}
	folders := make(map[string][]*library.Entry, len(entries))
	for _, entry := range entries {
		folders[entry.Folder] = append(folders[entry.Folder], entry)
	}
	return func(folder, file string) []string {
		var owners []string
		for _, entry := range folders[folder] {
			if _, found := entry.File(file); found {
				owners = append(owners, entry.ID)
			}
		}
		return owners
	}
}

func (r *references) accept(scan referenceScan) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.last.Links, r.last.Referenced, r.last.Dangling = scan.links, len(scan.referenced), scan.dangling
	r.scanned = true
	if len(scan.referenced)*percent < r.baseline*keptPercent {
		return fmt.Errorf("the links lead to %d library items, down from %d in the last run: "+
			"accept the new count if that is right", len(scan.referenced), r.baseline)
	}
	r.baseline = len(scan.referenced)
	return nil
}

func (r *references) forgetBaseline() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.baseline = 0
}

func (r *references) pruned(report runtime.PruneReport, err error) {
	r.mu.Lock()
	r.last.RanAt, r.last.Aborted = time.Now(), ""
	if err != nil {
		r.last.Aborted = err.Error()
	}
	r.last.Marked, r.last.Cleared = len(report.Marked), len(report.Cleared)
	r.last.Deleted, r.last.Unknown = len(report.Retired), len(report.Unknown)
	status, scanned := r.last, r.scanned
	r.scanned = false
	r.mu.Unlock()

	if err != nil {
		event := r.log.Warn().Err(err)
		if scanned {
			event = event.Int("links", status.Links).
				Int("referenced", status.Referenced).
				Int("dangling", status.Dangling)
		}
		event.Int("marked", status.Marked).
			Int("cleared", status.Cleared).
			Int("retired", status.Deleted).
			Int("unknown", status.Unknown).
			Msg("Prune pass finished with errors")
		return
	}
	r.log.Info().
		Int("links", status.Links).
		Int("referenced", status.Referenced).
		Int("dangling", status.Dangling).
		Int("marked", status.Marked).
		Int("cleared", status.Cleared).
		Int("retired", status.Deleted).
		Int("unknown", status.Unknown).
		Msg("Prune pass completed")
}

func (r *references) status() PruneStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last
}

func (r *references) scan(ctx context.Context, lookup lookupFunc) (referenceScan, error) {
	out := referenceScan{referenced: map[string]bool{}}
	if !filepath.IsAbs(r.mount) || r.mount == string(filepath.Separator) {
		return out, fmt.Errorf("the mount path %q must be absolute and not the root", r.mount)
	}
	for _, root := range r.roots {
		under := referenceScan{referenced: map[string]bool{}}
		if err := under.walk(ctx, root, r.mount, lookup); err != nil {
			return out, fmt.Errorf("scan %s: %w", root, err)
		}
		if len(under.referenced) == 0 {
			return out, fmt.Errorf(noLinkedItems, root)
		}
		out.links += under.links
		out.dangling += under.dangling
		for id := range under.referenced {
			out.referenced[id] = true
		}
	}
	return out, nil
}

func (r *referenceScan) walk(ctx context.Context, root, mount string, lookup lookupFunc) error {
	physical, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	return filepath.WalkDir(physical, func(path string, found fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if found.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		r.links++
		return r.follow(path, mount, lookup)
	})
}

func (r *referenceScan) follow(link, mount string, lookup lookupFunc) error {
	path := link
	for range maxLinkHops {
		target, err := os.Readlink(path)
		if err != nil {
			return err
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(path), target)
		}
		target = filepath.Clean(target)
		if target == mount || strings.HasPrefix(target, mount+"/") {
			return r.reach(link, target, mount, lookup)
		}
		info, err := os.Lstat(target)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			return nil
		}
		path = target
	}
	return fmt.Errorf("the link chain of %s is too long", link)
}

func (r *referenceScan) reach(link, target, mount string, lookup lookupFunc) error {
	rest, inside := strings.CutPrefix(target, filepath.Join(mount, library.EntryAllFolder)+"/")
	folder, file, nested := strings.Cut(rest, "/")
	if !inside || !nested || folder == "" || file == "" || strings.Contains(file, "/") {
		return fmt.Errorf("the link %s leads to %s, which names no library file", link, target)
	}
	owners := lookup(folder, file)
	if len(owners) == 0 {
		r.dangling++
	}
	for _, id := range owners {
		r.referenced[id] = true
	}
	return nil
}

func (s *Service) Prune(ctx context.Context, acceptBaseline bool) (PruneStatus, error) {
	if !s.booted.Prune.Enabled {
		return PruneStatus{}, ErrPruneDisabled
	}
	if acceptBaseline {
		s.references.forgetBaseline()
	}
	_, err := s.Runtime.Prune(ctx)
	return s.references.status(), err
}

func (s *Service) PruneStatus(ctx context.Context) (PruneStatus, []PruneCandidate, error) {
	ledger, err := s.Runtime.PruneLedger(ctx)
	if err != nil {
		return PruneStatus{}, nil, err
	}
	candidates := make([]PruneCandidate, 0, len(ledger))
	for _, marked := range ledger {
		entry, found := s.Library.Entry(marked.ItemID)
		if !found {
			continue
		}
		candidates = append(candidates, PruneCandidate{
			ItemID: entry.ID, Name: entry.Folder, Provider: entry.Active.Provider, Size: entry.Size,
			UnreferencedSince: marked.UnreferencedSince,
			EligibleAt:        marked.UnreferencedSince.Add(s.booted.Prune.GraceDuration()),
		})
	}
	return s.references.status(), candidates, nil
}
