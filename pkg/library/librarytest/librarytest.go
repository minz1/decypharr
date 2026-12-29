package librarytest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/pkg/library"
)

const (
	Provider    = "fake"
	fileIDBytes = 8
	newsBuffer  = 16
)

type Shelf struct {
	mu      sync.Mutex
	order   []string
	items   map[string]store.LibraryItemSnapshot
	news    chan runtime.LibraryChange
	refusal error
}

func NewShelf(items ...store.LibraryItemSnapshot) *Shelf {
	s := &Shelf{items: map[string]store.LibraryItemSnapshot{}, news: make(chan runtime.LibraryChange, newsBuffer)}
	for _, item := range items {
		s.put(item)
	}
	return s
}

func (s *Shelf) put(item store.LibraryItemSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, known := s.items[item.ID]; !known {
		s.order = append(s.order, item.ID)
	}
	s.items[item.ID] = item
}

func (s *Shelf) Put(item store.LibraryItemSnapshot) {
	s.put(item)
	s.news <- runtime.LibraryChange{Changed: []string{item.ID}}
}

func (s *Shelf) Refuse(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refusal = err
}

func (s *Shelf) LibraryItems(context.Context) ([]store.LibraryItemSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]store.LibraryItemSnapshot, 0, len(s.order))
	for _, id := range s.order {
		out = append(out, s.items[id])
	}
	return out, nil
}

func (s *Shelf) LibraryItem(_ context.Context, itemID string) (store.LibraryItemSnapshot, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, found := s.items[itemID]
	return item, found, nil
}

func (s *Shelf) SubscribeLibraryChanges() (<-chan runtime.LibraryChange, func()) {
	return s.news, func() {}
}

func (s *Shelf) RemoveLibraryItem(_ context.Context, itemID, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refusal != nil {
		return s.refusal
	}
	if _, found := s.items[itemID]; !found {
		return runtime.ErrNoLibraryItem
	}
	delete(s.items, itemID)
	s.order = slices.DeleteFunc(s.order, func(id string) bool { return id == itemID })
	return nil
}

func (s *Shelf) RemoveLibraryFile(_ context.Context, itemID, fileID, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refusal != nil {
		return s.refusal
	}
	item, found := s.items[itemID]
	if !found {
		return runtime.ErrNoLibraryItem
	}
	item.Files = slices.DeleteFunc(slices.Clone(item.Files), func(file store.LibraryFileSnapshot) bool {
		return file.ID == fileID
	})
	s.items[itemID] = item
	return nil
}

func File(name string, size int64) store.LibraryFileSnapshot {
	sum := sha256.Sum256([]byte(name))
	return store.LibraryFileSnapshot{
		ID: hex.EncodeToString(sum[:fileIDBytes]), Name: name, RelPath: name, SizeBytes: size,
	}
}

func Item(itemID, release string, files ...store.LibraryFileSnapshot) store.LibraryItemSnapshot {
	return store.LibraryItemSnapshot{
		ID: itemID, Protocol: grab.ProtocolTorrent, Name: release, MountPath: "/mnt/__all__/" + release, Files: files,
		Active:    grab.PlacementKey{Provider: Provider, AccountID: Provider, ProviderTorrentID: itemID},
		CreatedAt: time.Date(2023, time.November, 14, 0, 0, 0, 0, time.UTC),
	}
}

func NZB(itemID, release string, files ...store.LibraryFileSnapshot) store.LibraryItemSnapshot {
	item := Item(itemID, release, files...)
	item.Protocol, item.Active, item.NZBMetaID = grab.ProtocolNZB, grab.PlacementKey{}, itemID
	return item
}

func Entry(itemID, release string, files ...store.LibraryFileSnapshot) *library.Entry {
	return library.NewEntry(Item(itemID, release, files...))
}

func Open(tb testing.TB, cfg library.Config, items ...store.LibraryItemSnapshot) (*library.Library, *Shelf) {
	tb.Helper()
	shelf := NewShelf(items...)
	cfg.Source, cfg.Logger = shelf, zerolog.Nop()
	opened, err := library.Open(tb.Context(), cfg)
	if err != nil {
		tb.Fatal(err)
	}
	return opened, shelf
}

func New(tb testing.TB, items ...store.LibraryItemSnapshot) *library.Library {
	tb.Helper()
	opened, _ := Open(tb, library.Config{}, items...)
	return opened
}
