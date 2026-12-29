package runtime

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/task"
)

type LibraryChange struct {
	Changed []string
	Removed []string
}

type changes struct {
	mu        sync.Mutex
	next      int
	closed    bool
	listeners map[int]chan LibraryChange
}

func (c *changes) subscribe() (<-chan LibraryChange, func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	listener := make(chan LibraryChange, 1)
	if c.closed {
		close(listener)
		return listener, func() {}
	}
	id := c.next
	c.next++
	c.listeners[id] = listener
	return listener, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if _, open := c.listeners[id]; open {
			delete(c.listeners, id)
			close(listener)
		}
	}
}

func (c *changes) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	for id, listener := range c.listeners {
		delete(c.listeners, id)
		close(listener)
	}
}

func (c *changes) announce(news LibraryChange) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, listener := range c.listeners {
		batch := LibraryChange{}
		select {
		case batch = <-listener:
		default:
		}
		listener <- batch.with(news)
	}
}

func (l LibraryChange) with(news LibraryChange) LibraryChange {
	return LibraryChange{
		Changed: merged(l.Changed, news.Changed, news.Removed),
		Removed: merged(l.Removed, news.Removed, news.Changed),
	}
}

func merged(held, more, gone []string) []string {
	out := slices.DeleteFunc(slices.Concat(held, more), func(id string) bool { return slices.Contains(gone, id) })
	slices.Sort(out)
	return slices.Compact(out)
}

func (r *Runtime) SubscribeLibraryChanges() (<-chan LibraryChange, func()) {
	return r.changes.subscribe()
}

func (r *Runtime) publish(ctx context.Context, snapshot store.GrabSnapshot, design blueprint) (grab.State, error) {
	defer r.items.lock(design.itemID)()
	bounded, cancel := task.Detached(ctx, r.timing.StoreTimeout)
	defer cancel()
	done, err := r.store.CompleteGrabAndPublish(bounded, store.CompleteGrabParams{
		From: snapshot.State, Item: r.edition(snapshot, design), At: r.now(),
	})
	if err != nil {
		return grab.State{}, err
	}
	r.executor.Wake()
	r.moved(bounded, snapshot.State, done.Grab.State)
	r.changes.announce(LibraryChange{Changed: []string{design.itemID}})
	return done.Grab.State, nil
}

func (r *Runtime) edition(held store.GrabSnapshot, design blueprint) store.PublishLibraryItemParams {
	st := held.State
	params := store.PublishLibraryItemParams{
		ID: design.itemID, Protocol: st.Protocol, Name: st.ReleaseName, Category: st.Admission.Category,
		MountPath: design.mountPath, NZBMetaID: st.NZBMetaID,
		PublishedAt: latest(r.now(), design.existing.UpdatedAt), ExpectedUpdatedAt: design.existing.UpdatedAt,
	}
	for _, file := range design.files {
		params.Files = append(params.Files, file.LibraryFile)
	}
	if placement, active := held.ActivePlacement(); active && st.Protocol == grab.ProtocolTorrent {
		params.Active = placement.Ref.Key()
		params.Placements = []store.LibraryPlacement{{
			Key: params.Active, FilesJSON: placement.FilesJSON, DownloadedAt: placement.DownloadedAt,
		}}
	}
	return params
}

func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
