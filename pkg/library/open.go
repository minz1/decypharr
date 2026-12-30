package library

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"syscall"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/pkg/library/link"
	"github.com/sirrobot01/decypharr/pkg/usenet"
)

func (l *Library) OpenStream(
	ctx context.Context, entry *Entry, filename string, offset int64, client string,
) (StreamReader, error) {
	return l.OpenStreamWithRewindOwner(ctx, entry, filename, offset, client, RewindOwnerApplication)
}

func (l *Library) OpenStreamWithRewindOwner(
	ctx context.Context, entry *Entry, filename string, offset int64, client string, owner RewindOwner,
) (StreamReader, error) {
	opened, err := l.openSession(ctx, entry, filename, offset, owner)
	if err != nil {
		return nil, err
	}
	id := l.TrackStream(entry, filename, client)
	opened.onRead = func(resumes int64) { l.streams.touch(id, l.now(), resumes) }
	opened.bindClose(func() { l.streams.release(id) })
	return opened, nil
}

func (l *Library) OpenStreamUntracked(
	ctx context.Context, entry *Entry, filename string, offset int64,
) (StreamReader, error) {
	return l.untracked(ctx, entry, filename, offset, RewindOwnerApplication)
}

func (l *Library) OpenStreamUntrackedForCache(
	ctx context.Context, entry *Entry, filename string, offset int64,
) (StreamReader, error) {
	return l.untracked(ctx, entry, filename, offset, RewindOwnerDownstream)
}

func (l *Library) untracked(
	ctx context.Context, entry *Entry, filename string, offset int64, owner RewindOwner,
) (StreamReader, error) {
	opened, err := l.openSession(ctx, entry, filename, offset, owner)
	if err != nil {
		return nil, err
	}
	return opened, nil
}

func (l *Library) OpenStreamForFile(
	ctx context.Context, info *FileInfo, offset int64, client string,
) (StreamReader, error) {
	entry, err := l.EntryForFile(info)
	if err != nil {
		return nil, err
	}
	return l.OpenStream(ctx, entry, info.Name(), offset, client)
}

func (l *Library) DownloadURL(ctx context.Context, entry *Entry, filename string) (string, error) {
	current, file, err := l.latest(entry, filename)
	if err != nil {
		return "", err
	}
	if current.IsNZB() || l.config.Links == nil {
		return "", errors.New("only a torrent file has a download URL")
	}
	resolved, err := l.config.Links.Get(ctx, current, file)
	return resolved.URL, err
}

func (l *Library) EntryForFile(info *FileInfo) (*Entry, error) {
	current, file, err := l.same(info.itemID, info.fileID, info.size)
	if err != nil {
		return nil, fmt.Errorf("open %s/%s: %w", info.parent, info.name, err)
	}
	if file.Name != info.name {
		return nil, fmt.Errorf("open %s/%s: %w", info.parent, info.name, stale("it was renamed to "+file.Name))
	}
	return current.clone(), nil
}

func (l *Library) latest(entry *Entry, filename string) (*Entry, store.LibraryFileSnapshot, error) {
	opened, known := entry.File(filename)
	if !known {
		return nil, store.LibraryFileSnapshot{}, customerror.NewError(
			fmt.Errorf("file %s not found in entry %s", filename, entry.Folder), http.StatusNotFound, "file_not_found",
			false, false,
		).Permanent()
	}
	return l.same(entry.ID, opened.ID, opened.SizeBytes)
}

func (l *Library) same(itemID, fileID string, size int64) (*Entry, store.LibraryFileSnapshot, error) {
	current, found := l.current.Load().byID[itemID]
	if !found {
		return nil, store.LibraryFileSnapshot{}, stale("its library item is gone")
	}
	file, kept := current.FileByID(fileID)
	switch {
	case !kept:
		return nil, store.LibraryFileSnapshot{}, stale("its library item no longer has it")
	case file.SizeBytes != size:
		return nil, store.LibraryFileSnapshot{}, stale(fmt.Sprintf("its size went from %d to %d", size, file.SizeBytes))
	}
	return current, file, nil
}

func stale(reason string) error {
	return link.NewPermanentError(fmt.Errorf("%w: %s", syscall.ESTALE, reason), "stale_file")
}

func (l *Library) openSession(
	ctx context.Context, entry *Entry, filename string, offset int64, owner RewindOwner,
) (*session, error) {
	current, file, err := l.latest(entry, filename)
	if err != nil {
		return nil, err
	}
	if file.SizeBytes <= 0 {
		return nil, fmt.Errorf("file %s has invalid size %d", filename, file.SizeBytes)
	}
	if offset < 0 || offset > file.SizeBytes {
		return nil, fmt.Errorf("offset %d out of range for %s (size %d)", offset, filename, file.SizeBytes)
	}
	var source transport
	if current.IsNZB() {
		source, err = l.articles(entry, filename, file, owner)
	} else {
		source, err = l.debrid(entry, filename, file)
	}
	if err != nil {
		return nil, err
	}
	return newSession(ctx, source, file.SizeBytes, offset), nil
}

func (l *Library) articles(
	entry *Entry, filename string, file store.LibraryFileSnapshot, owner RewindOwner,
) (transport, error) {
	if l.config.Articles == nil {
		return nil, errors.New("usenet is not configured")
	}
	return &usenetTransport{
		size: file.SizeBytes,
		openFile: func(ctx context.Context) (DirectReader, error) {
			current, held, err := l.latest(entry, filename)
			if err != nil {
				return nil, err
			}
			source := usenet.Source{MetaID: current.NZBMetaID, FileID: held.ID, Files: current.LiveFiles()}
			return l.config.Articles.OpenFile(ctx, source, retentionFor(owner))
		},
		onArticleNotFound: func() { l.broken(entry.ID) },
	}, nil
}

func (l *Library) debrid(entry *Entry, filename string, file store.LibraryFileSnapshot) (transport, error) {
	if l.config.Links == nil || l.config.StreamClient == nil {
		return nil, errors.New("no debrid provider is configured")
	}
	resolve := func(ctx context.Context) (Link, error) {
		current, held, err := l.latest(entry, filename)
		if err != nil {
			return Link{}, err
		}
		resolved, err := l.config.Links.Get(ctx, current, held)
		if permanent(err) {
			l.broken(entry.ID)
		}
		return resolved, err
	}
	return &httpTransport{
		client: l.config.StreamClient, size: file.SizeBytes, window: sessionWindowMin, getLink: resolve,
		refresh: func(ctx context.Context, bad Link, cause *link.Error) error {
			l.config.Links.Reject(bad, cause)
			_, err := resolve(ctx)
			return err
		},
		onBroken: func() { l.broken(entry.ID) },
	}, nil
}

// broken reports an item whose streams cannot be served, at most once per
// brokenReportRest: every concurrent or repeated read of a broken item lands
// here, and one report is all the repair path needs.
func (l *Library) broken(itemID string) {
	if l.config.OnBroken == nil || !l.reports.due(itemID, l.now()) {
		return
	}
	l.config.OnBroken(itemID)
}

// brokenReports remembers when each item was last reported broken.
type brokenReports struct {
	mu   sync.Mutex
	last map[string]time.Time
}

// due reports whether itemID may be reported at now, and if so records it.
// Entries older than brokenReportRest are dropped on the way, which keeps the
// map to the items that broke recently.
func (r *brokenReports) due(itemID string, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.last == nil {
		r.last = map[string]time.Time{}
	}
	for id, at := range r.last {
		if now.Sub(at) >= brokenReportRest {
			delete(r.last, id)
		}
	}
	if _, resting := r.last[itemID]; resting {
		return false
	}
	r.last[itemID] = now
	return true
}

func retentionFor(owner RewindOwner) usenet.Retention {
	if owner == RewindOwnerDownstream {
		return usenet.RetentionDelivery
	}
	return usenet.RetentionRewind
}
