package storage

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/sirrobot01/decypharr/internal/config"
)

// writeLegacyDB writes a store log carrying an older format header. Only the
// header matters: appendstore decides to migrate before it reads any record.
func writeLegacyDB(t *testing.T, path string, version uint32) {
	t.Helper()
	header := make([]byte, 16)
	copy(header, "HYBR")
	binary.LittleEndian.PutUint32(header[4:8], version)
	if err := os.WriteFile(path, header, 0o644); err != nil {
		t.Fatal(err)
	}
}

func dbVersion(t *testing.T, path string) uint32 {
	t.Helper()
	header, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return binary.LittleEndian.Uint32(header[4:8])
}

// Upgrading rewrites the databases in a format older Decypharr builds reject,
// so startup must leave each original behind for a downgrade.
func TestStartupKeepsDowngradePath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, name := range storeNames() {
		writeLegacyDB(t, filepath.Join(dir, name+".db"), 3)
	}

	s, err := NewStorage(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for _, name := range storeNames() {
		path := filepath.Join(dir, name+".db")
		if got := dbVersion(t, path); got == 3 {
			t.Fatalf("%s was not migrated", name)
		}
		backup := path + ".v3.bak"
		if got := dbVersion(t, backup); got != 3 {
			t.Fatalf("%s backup is not the pre-upgrade format: v%d", name, got)
		}
	}
}

// A database already in the current format has nothing to preserve.
func TestStartupWithoutMigrationLeavesNoBackups(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s, err := NewStorage(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if closeErr := s.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}

	// Reopening a fresh database must not migrate anything.
	s, err = NewStorage(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".bak" {
			t.Fatalf("unexpected backup %s", e.Name())
		}
	}
}

func TestBackfillAddedOn(t *testing.T) {
	t.Parallel()
	s, err := NewStorage(t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	const infohash = "aabbccddeeff00112233445566778899aabbccdd"
	entry := &Entry{
		InfoHash: infohash,
		Name:     "Show.S01E01",
		Protocol: config.ProtocolNZB,
		Files: map[string]*File{
			"Show.S01E01.mkv": {Name: "Show.S01E01.mkv", Size: 100, InfoHash: infohash},
		},
	}
	if addErr := s.AddOrUpdate(entry); addErr != nil {
		t.Fatal(addErr)
	}

	changed, err := s.BackfillAddedOn()
	if err != nil {
		t.Fatal(err)
	}
	if changed != 1 {
		t.Fatalf("changed = %d, want 1", changed)
	}

	got, err := s.Get(infohash)
	if err != nil {
		t.Fatal(err)
	}
	if !got.AddedOn.Equal(got.UpdatedAt) {
		t.Fatalf("AddedOn = %v, want UpdatedAt %v", got.AddedOn, got.UpdatedAt)
	}
	item, err := s.GetEntryItem("Show.S01E01")
	if err != nil {
		t.Fatal(err)
	}
	if f := item.Files["Show.S01E01.mkv"]; !f.AddedOn.Equal(got.AddedOn) {
		t.Fatalf("name index file AddedOn = %v, want %v", f.AddedOn, got.AddedOn)
	}
	_ = s.ForEachMeta(func(meta *EntryMetaInfo) error {
		if !meta.AddedOn.Equal(got.AddedOn) {
			t.Fatalf("index AddedOn = %v, want %v", meta.AddedOn, got.AddedOn)
		}
		return nil
	})

	if second, _ := s.BackfillAddedOn(); second != 0 {
		t.Fatalf("second run changed %d entries, want 0", second)
	}
}

func TestEntryIterationSkipsInternalKeys(t *testing.T) {
	t.Parallel()
	s, err := NewStorage(t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if saveErr := s.SaveMigrationStatus(&SystemMigrationStatus{}); saveErr != nil {
		t.Fatal(saveErr)
	}
	const infohash = "aabbccddeeff00112233445566778899aabbccdd"
	if addErr := s.AddOrUpdate(&Entry{
		InfoHash: infohash,
		Name:     "Movie",
		Protocol: config.ProtocolTorrent,
	}); addErr != nil {
		t.Fatal(addErr)
	}

	var metas, each, strict, batched []string
	if metaErr := s.ForEachMeta(func(m *EntryMetaInfo) error {
		metas = append(metas, m.InfoHash)
		return nil
	}); metaErr != nil {
		t.Fatal(metaErr)
	}
	if eachErr := s.ForEach(func(e *Entry) error {
		each = append(each, e.InfoHash)
		return nil
	}); eachErr != nil {
		t.Fatal(eachErr)
	}
	if strictErr := s.ForEachStrict(func(e *Entry) error {
		strict = append(strict, e.InfoHash)
		return nil
	}); strictErr != nil {
		t.Fatal(strictErr)
	}
	if batchErr := s.ForEachBatch(10, func(batch []*Entry) error {
		for _, e := range batch {
			batched = append(batched, e.InfoHash)
		}
		return nil
	}); batchErr != nil {
		t.Fatal(batchErr)
	}
	listed, err := s.List(nil)
	if err != nil {
		t.Fatal(err)
	}

	counts := map[string]int{
		"ForEachMeta":   len(metas),
		"ForEach":       len(each),
		"ForEachStrict": len(strict),
		"ForEachBatch":  len(batched),
		"List":          len(listed),
	}
	for name, got := range counts {
		if got != 1 {
			t.Errorf("%s returned %d entries, want 1", name, got)
		}
	}
	if _, err = s.GetMigrationStatus(); err != nil {
		t.Fatalf("GetMigrationStatus() = %v, want the record kept", err)
	}
}
