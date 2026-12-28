package storage

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/sirrobot01/decypharr/internal/config"
)

const (
	firstOwner  = "1111111111111111111111111111111111111111"
	secondOwner = "2222222222222222222222222222222222222222"
)

func backfillStore(t *testing.T) *Storage {
	t.Helper()
	s, err := NewStorage(t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func addUndated(t *testing.T, s *Storage, infohash, file string, created time.Time) *Entry {
	t.Helper()
	entry := &Entry{
		InfoHash:  infohash,
		Name:      "Show",
		Protocol:  config.ProtocolTorrent,
		CreatedAt: created,
		Files:     map[string]*File{file: {Name: file, Size: 1, InfoHash: infohash}},
	}
	if err := s.AddOrUpdate(entry); err != nil {
		t.Fatal(err)
	}
	return entry
}

func assertIndexAddedOn(t *testing.T, s *Storage, folder string, want map[string]time.Time) {
	t.Helper()
	item, err := s.GetEntryItem(folder)
	if err != nil {
		t.Fatal(err)
	}
	for name, addedOn := range want {
		if got := item.Files[name].AddedOn; !got.Equal(addedOn) {
			t.Errorf("name index %q file %q AddedOn = %v, want %v", folder, name, got, addedOn)
		}
	}
}

func TestBackfillAddedOnKeepsEachOwnersTimeInASharedFolder(t *testing.T) {
	t.Parallel()
	s := backfillStore(t)
	first, second := time.Unix(1_600_000_000, 0), time.Unix(1_700_000_000, 0)
	addUndated(t, s, firstOwner, "a.mkv", first)
	addUndated(t, s, secondOwner, "b.mkv", second)

	changed, err := s.BackfillAddedOn()
	if err != nil || changed != 2 {
		t.Fatalf("BackfillAddedOn = %d, %v; want 2 entries", changed, err)
	}
	assertIndexAddedOn(t, s, "Show", map[string]time.Time{"a.mkv": first, "b.mkv": second})

	size := s.entryItems.DiskSize()
	if changed, err = s.BackfillAddedOn(); err != nil || changed != 0 {
		t.Fatalf("second BackfillAddedOn = %d, %v; want nothing", changed, err)
	}
	if got := s.entryItems.DiskSize(); got != size {
		t.Fatalf("an unchanged name index was rewritten: %d bytes, then %d", size, got)
	}
}

func TestBackfillAddedOnFinishesAnIndexLeftBehindByACrash(t *testing.T) {
	t.Parallel()
	s := backfillStore(t)
	created := time.Unix(1_600_000_000, 0)
	entry := addUndated(t, s, firstOwner, "a.mkv", created)

	entry.AddedOn, entry.Files["a.mkv"].AddedOn = created, created
	data, err := proto.Marshal(EntryToProto(entry))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.entries.Put(firstOwner, data, s.entryPutOptions(entry)); err != nil {
		t.Fatal(err)
	}
	assertIndexAddedOn(t, s, "Show", map[string]time.Time{"a.mkv": {}})

	if _, err = s.BackfillAddedOn(); err != nil {
		t.Fatal(err)
	}
	assertIndexAddedOn(t, s, "Show", map[string]time.Time{"a.mkv": created})
}

func TestBackfillAddedOnReportsUnreadableRecords(t *testing.T) {
	t.Parallel()
	s := backfillStore(t)
	created := time.Unix(1_600_000_000, 0)
	addUndated(t, s, firstOwner, "a.mkv", created)
	garbage := []byte{0xff, 0xff, 0xff}
	if err := s.entries.Put(secondOwner, garbage, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.entryItems.Put("Broken", garbage, nil); err != nil {
		t.Fatal(err)
	}

	changed, err := s.BackfillAddedOn()
	if changed != 1 {
		t.Errorf("changed = %d, want the readable entry", changed)
	}
	if err == nil || !strings.Contains(err.Error(), secondOwner) || !strings.Contains(err.Error(), "Broken") {
		t.Errorf("error = %v, want both unreadable records named", err)
	}
	assertIndexAddedOn(t, s, "Show", map[string]time.Time{"a.mkv": created})
}

func TestBackfillAddedOnFindsTheOwnerOfASeasonFile(t *testing.T) {
	t.Parallel()
	s := backfillStore(t)
	created := time.Unix(1_600_000_000, 0)
	season := &Entry{
		InfoHash:  firstOwner,
		Name:      "Show.S01",
		Protocol:  config.ProtocolTorrent,
		CreatedAt: created,
		Files:     map[string]*File{"e01.mkv": {Name: "e01.mkv", Size: 1, InfoHash: secondOwner}},
	}
	if err := s.AddOrUpdate(season); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BackfillAddedOn(); err != nil {
		t.Fatal(err)
	}
	assertIndexAddedOn(t, s, "Show.S01", map[string]time.Time{"e01.mkv": created})
}
