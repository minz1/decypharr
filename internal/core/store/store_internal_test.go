package store

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/profile"
)

type row map[string]any

func (r row) with(changes row) row {
	out := maps.Clone(r)
	maps.Copy(out, changes)
	return out
}

func validRows() map[string]row {
	return map[string]row{
		"grabs": {
			"id": "g", "lookup_key": "hash", "protocol": "torrent", "profile_name": "sonarr", "category": "tv",
			"release_name": "Release", "download_action": "symlink", "download_uncached": 1, "manual": 0,
			"download_dir": "/downloads/tv/g", "phase": "provider", "phase_since_ns": 1,
			"created_at_ns": 1, "updated_at_ns": 1,
		},
		"placements": {
			"grab_id": "g", "provider": "realdebrid", "provider_torrent_id": "ABC",
			"status": "downloading", "added_at_ns": 1,
		},
		"library_items": {
			"id": "i", "protocol": "torrent", "name": "Release", "category": "tv", "mount_path": "/mnt/Release",
			"active_provider": "realdebrid", "active_torrent_id": "ABC", "created_at_ns": 1, "updated_at_ns": 1,
		},
		"library_files": {
			"file_id": "f", "item_id": "i", "name": "a.mkv", "rel_path": "a.mkv", "size_bytes": 1,
		},
		"library_placements": {
			"item_id": "i", "provider": "realdebrid", "provider_torrent_id": "ABC",
			"files_json": "[]", "downloaded_at_ns": 1,
		},
		"outbox_intents": {
			"kind": "arr_fail", "dedupe_key": "arr_fail:g:1", "target_bucket": "sonarr:realdebrid",
			"payload_json": "{}", "state": "pending", "next_attempt_ns": 1, "created_at_ns": 1, "updated_at_ns": 1,
		},
		"breaker_sightings": {
			"bucket": "sonarr:realdebrid", "source": "sweep", "reason": "gone", "seen_at_ns": 1,
		},
		"prune_ledger": {"item_id": "i", "unreferenced_since_ns": 1, "last_seen_scan_ns": 1},
	}
}

func insertionOrder() []string {
	return []string{
		"grabs", "placements", "library_items", "library_files", "library_placements",
		"outbox_intents", "breaker_sightings", "prune_ledger",
	}
}

func memoryStore(tb testing.TB) *Store {
	tb.Helper()
	s, err := OpenMemory(tb.Context())
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = s.Close() })
	return s
}

func insert(ctx context.Context, db *sql.DB, table string, r row) error {
	columns := slices.Sorted(maps.Keys(r))
	values := make([]any, 0, len(columns))
	for _, column := range columns {
		values = append(values, r[column])
	}
	_, err := db.ExecContext(ctx, "INSERT INTO "+table+" ("+strings.Join(columns, ", ")+") VALUES (?"+
		strings.Repeat(", ?", len(columns)-1)+")", values...)
	return err
}

func filledStore(tb testing.TB) *Store {
	tb.Helper()
	s := memoryStore(tb)
	for _, table := range insertionOrder() {
		if err := insert(tb.Context(), s.db, table, validRows()[table]); err != nil {
			tb.Fatalf("insert into %s: %v", table, err)
		}
	}
	return s
}

func resultCode(err error) int {
	if failure, ok := errors.AsType[*sqlite.Error](err); ok {
		return failure.Code()
	}
	return sqlite3.SQLITE_OK
}

func column(tb testing.TB, db *sql.DB, query string) []string {
	tb.Helper()
	rows, err := db.QueryContext(tb.Context(), query)
	if err != nil {
		tb.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var value string
		if err = rows.Scan(&value); err != nil {
			tb.Fatal(err)
		}
		out = append(out, value)
	}
	if err = rows.Err(); err != nil {
		tb.Fatal(err)
	}
	return out
}

func TestSchemaCreatesEveryTableAndIndex(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	tables := column(t, s.db,
		"SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
	if want := slices.Sorted(slices.Values(insertionOrder())); !slices.Equal(tables, want) {
		t.Errorf("tables = %q, want %q", tables, want)
	}
	indexes := column(t, s.db, `SELECT m.name || ':' || m.tbl_name || ':' || group_concat(i.name, ',')
		FROM sqlite_master m JOIN pragma_index_info(m.name) i
		WHERE m.type = 'index' AND m.sql IS NOT NULL GROUP BY m.name ORDER BY m.name`)
	want := []string{
		"idx_breaker_bucket_time:breaker_sightings:bucket,seen_at_ns",
		"idx_grabs_lookup_key:grabs:lookup_key",
		"idx_grabs_phase:grabs:phase",
		"idx_outbox_due:outbox_intents:state,next_attempt_ns,created_at_ns,id",
		"idx_placements_grab:placements:grab_id",
		"idx_placements_provider_ref:placements:provider,provider_torrent_id,grab_id",
	}
	if !slices.Equal(indexes, want) {
		t.Errorf("indexes = %q, want %q", indexes, want)
	}
	if !strings.Contains(Schema(), "CREATE TABLE grabs") {
		t.Error("Schema() does not hold the embedded schema")
	}
}

func TestSchemaAcceptsEveryAllowedValue(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		table, column string
		values        []any
	}{
		"grab protocol":    {"grabs", "protocol", []any{"torrent", "nzb"}},
		"grab action":      {"grabs", "download_action", []any{"symlink", "download", "strm", "none"}},
		"profile actions":  {"grabs", "download_action", profileActions()},
		"grab uncached":    {"grabs", "download_uncached", []any{0, 1}},
		"grab manual":      {"grabs", "manual", []any{0, 1}},
		"progress":         {"placements", "progress", []any{0, 0.5, 1}},
		"library protocol": {"library_items", "protocol", []any{"torrent", "nzb"}},
		"intent kind": {"outbox_intents", "kind", []any{
			"arr_fail", "provider_delete", "dir_cleanup", "arr_reacquire",
		}},
		"reducer intents": {"outbox_intents", "kind", reducerIntents()},
		"intent state": {"outbox_intents", "state", []any{
			"pending", "running", "done", "cancelled", "dead",
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := filledStore(t)
			for _, value := range tc.values {
				if _, err := s.db.ExecContext(t.Context(),
					"UPDATE "+tc.table+" SET "+tc.column+" = ?", value); err != nil {
					t.Errorf("%s.%s = %v: %v", tc.table, tc.column, value, err)
				}
			}
		})
	}
}

func profileActions() []any {
	return []any{
		string(profile.ActionSymlink), string(profile.ActionDownload),
		string(profile.ActionSTRM), string(profile.ActionNone),
	}
}

func reducerIntents() []any {
	return []any{
		string(grab.IntentArrFail), string(grab.IntentProviderDelete),
		string(grab.IntentDirCleanup), string(grab.IntentArrReacquire),
	}
}

func TestSchemaChecksRefuseInvalidValues(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		table, column string
		values        []any
	}{
		"grab protocol":              {"grabs", "protocol", []any{"", "usenet", "TORRENT"}},
		"grab action":                {"grabs", "download_action", []any{"", "copy", "Symlink"}},
		"grab uncached":              {"grabs", "download_uncached", []any{-1, 2}},
		"grab manual":                {"grabs", "manual", []any{-1, 2}},
		"placement provider":         {"placements", "provider", []any{""}},
		"placement torrent":          {"placements", "provider_torrent_id", []any{"", "0", 0}},
		"placement progress":         {"placements", "progress", []any{-0.01, 1.01, 50, 100, "half"}},
		"library protocol":           {"library_items", "protocol", []any{"", "usenet"}},
		"library placement provider": {"library_placements", "provider", []any{""}},
		"library placement torrent":  {"library_placements", "provider_torrent_id", []any{"", "0", 0}},
		"intent kind":                {"outbox_intents", "kind", []any{"", "arr_blocklist"}},
		"intent state":               {"outbox_intents", "state", []any{"", "failed"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := filledStore(t)
			for _, value := range tc.values {
				_, err := s.db.ExecContext(t.Context(), "UPDATE "+tc.table+" SET "+tc.column+" = ?", value)
				if resultCode(err) != sqlite3.SQLITE_CONSTRAINT_CHECK {
					t.Errorf("update %s.%s = %v: %v, want a CHECK failure", tc.table, tc.column, value, err)
				}
				if _, err = s.db.ExecContext(t.Context(), "DELETE FROM "+tc.table); err != nil {
					t.Fatal(err)
				}
				err = insert(t.Context(), s.db, tc.table, validRows()[tc.table].with(row{tc.column: value}))
				if resultCode(err) != sqlite3.SQLITE_CONSTRAINT_CHECK {
					t.Errorf("insert %s.%s = %v: %v, want a CHECK failure", tc.table, tc.column, value, err)
				}
				if err = insert(t.Context(), s.db, tc.table, validRows()[tc.table]); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestSchemaRequiresEveryUndefaultedColumn(t *testing.T) {
	t.Parallel()
	for table, valid := range validRows() {
		t.Run(table, func(t *testing.T) {
			t.Parallel()
			s := filledStore(t)
			for column := range valid {
				_, err := s.db.ExecContext(t.Context(), "UPDATE "+table+" SET "+column+" = NULL")
				if code := resultCode(err); code != sqlite3.SQLITE_CONSTRAINT_NOTNULL && !primaryKey(table, column) {
					t.Errorf("%s.%s = NULL: %v, want a NOT NULL failure", table, column, err)
				}
			}
		})
	}
}

func primaryKey(table, column string) bool {
	return slices.Contains([]string{
		"grabs.id", "library_items.id", "library_files.file_id", "prune_ledger.item_id",
	}, table+"."+column)
}

func TestSchemaRefusesDuplicates(t *testing.T) {
	t.Parallel()
	const primary, unique = sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY, sqlite3.SQLITE_CONSTRAINT_UNIQUE
	for name, tc := range map[string]struct {
		table   string
		changes row
		want    int
	}{
		"grab id":                   {"grabs", row{}, primary},
		"placement in one grab":     {"placements", row{}, unique},
		"library item id":           {"library_items", row{}, primary},
		"file id":                   {"library_files", row{"name": "b.mkv"}, primary},
		"file name in one item":     {"library_files", row{"file_id": "f2"}, unique},
		"provider in one item":      {"library_placements", row{"provider_torrent_id": "DEF"}, primary},
		"intent dedupe key":         {"outbox_intents", row{"kind": "dir_cleanup"}, unique},
		"prune entry":               {"prune_ledger", row{}, primary},
		"second placement is fine":  {"placements", row{"provider_torrent_id": "DEF"}, sqlite3.SQLITE_OK},
		"second sighting is fine":   {"breaker_sightings", row{}, sqlite3.SQLITE_OK},
		"second release, same hash": {"grabs", row{"id": "g2"}, sqlite3.SQLITE_OK},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := filledStore(t)
			err := insert(t.Context(), s.db, tc.table, validRows()[tc.table].with(tc.changes))
			if got := resultCode(err); got != tc.want || (err == nil) != (tc.want == sqlite3.SQLITE_OK) {
				t.Errorf("insert = %v (code %d), want code %d", err, got, tc.want)
			}
		})
	}
}

func TestForeignKeysRefuseOrphansAndCascade(t *testing.T) {
	t.Parallel()
	children := map[string][]string{
		"grabs":         {"placements"},
		"library_items": {"library_files", "library_placements", "prune_ledger"},
	}
	for parent, tables := range children {
		t.Run(parent, func(t *testing.T) {
			t.Parallel()
			empty := memoryStore(t)
			filled := filledStore(t)
			if _, err := filled.db.ExecContext(t.Context(), "DELETE FROM "+parent); err != nil {
				t.Fatal(err)
			}
			for _, table := range tables {
				err := insert(t.Context(), empty.db, table, validRows()[table])
				if resultCode(err) != sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY {
					t.Errorf("orphan in %s: %v, want a foreign key failure", table, err)
				}
				if left := column(t, filled.db, "SELECT count(*) FROM "+table); left[0] != "0" {
					t.Errorf("%s keeps %s rows after its %s row is gone", table, left[0], parent)
				}
			}
		})
	}
}

func TestAttemptIDsAreNeverReused(t *testing.T) {
	t.Parallel()
	s := filledStore(t)
	if _, err := s.db.ExecContext(t.Context(), "DELETE FROM placements"); err != nil {
		t.Fatal(err)
	}
	if err := insert(t.Context(), s.db, "placements", validRows()["placements"]); err != nil {
		t.Fatal(err)
	}
	if got := column(t, s.db, "SELECT attempt_id FROM placements"); !slices.Equal(got, []string{"2"}) {
		t.Errorf("attempt after a deleted attempt 1 = %q, want 2", got)
	}
}

func openFile(tb testing.TB, path string) *Store {
	tb.Helper()
	s, err := Open(tb.Context(), path)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = s.Close() })
	return s
}

func TestEveryFileConnectionCarriesThePragmas(t *testing.T) {
	t.Parallel()
	s := openFile(t, filepath.Join(t.TempDir(), "decypharr.db"))
	const connections = 3
	for range connections {
		conn, err := s.db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		for pragma, want := range map[string]string{
			"journal_mode": "wal", "foreign_keys": "1", "busy_timeout": "5000", "synchronous": "1",
		} {
			var got string
			if err = conn.QueryRowContext(t.Context(), "PRAGMA "+pragma).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("PRAGMA %s = %q, want %q", pragma, got, want)
			}
		}
	}
	if open := s.db.Stats().OpenConnections; open != connections {
		t.Errorf("checked %d connections, want %d", open, connections)
	}
}

func TestMemoryStoreIsPrivateAndEnforcesForeignKeys(t *testing.T) {
	t.Parallel()
	filledStore(t)
	other := memoryStore(t)
	if limit := other.db.Stats().MaxOpenConnections; limit != 1 {
		t.Errorf("a memory store may open %d connections, each its own database; want 1", limit)
	}
	if got := column(t, other.db, "SELECT id FROM grabs"); len(got) != 0 {
		t.Errorf("a second memory store holds grabs %q", got)
	}
	if got := column(t, other.db, "PRAGMA foreign_keys"); !slices.Equal(got, []string{"1"}) {
		t.Errorf("foreign_keys = %q, want on", got)
	}
}

func TestOpenKeepsRowsAndUsesTheExactPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const name = "odd ?mode=memory#50%25.db"
	first, err := Open(t.Context(), filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	if err = insert(t.Context(), first.db, "grabs", validRows()["grabs"]); err != nil {
		t.Fatal(err)
	}
	if err = first.Close(); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "*"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(files, []string{filepath.Join(dir, name)}) {
		t.Errorf("files = %q, want only %q", files, name)
	}
	second := openFile(t, filepath.Join(dir, name))
	if got := column(t, second.db, "SELECT id FROM grabs"); !slices.Equal(got, []string{"g"}) {
		t.Errorf("grabs after a reopen = %q, want g", got)
	}
}

func TestConcurrentFirstOpensShareOneSchema(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "decypharr.db")
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			s, err := Open(t.Context(), path)
			if err != nil {
				t.Error(err)
				return
			}
			_ = s.Close()
		})
	}
	wg.Wait()
}

func TestOpenRefusesAnotherSchemaVersion(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "decypharr.db")
	s := openFile(t, path)
	if got := column(t, s.db, "PRAGMA user_version"); !slices.Equal(got, []string{"1"}) {
		t.Fatalf("user_version = %q, want 1", got)
	}
	if _, err := s.db.ExecContext(t.Context(), "PRAGMA user_version = 2"); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), path); err == nil || !strings.Contains(err.Error(), "schema version 2 is not 1") {
		t.Errorf("Open = %v, want the version refused", err)
	}
}

func TestOpenRefusesAMissingPath(t *testing.T) {
	t.Parallel()
	if _, err := Open(t.Context(), ""); err == nil {
		t.Error("an empty path opened a store")
	}
	if _, err := Open(t.Context(), filepath.Join(t.TempDir(), "missing", "decypharr.db")); err == nil {
		t.Error("a path in a missing directory opened a store")
	}
}

func TestRequireWALRefusesAnotherJournalMode(t *testing.T) {
	t.Parallel()
	if err := memoryStore(t).requireWAL(t.Context()); err == nil || !strings.Contains(err.Error(), `"memory"`) {
		t.Errorf("requireWAL on a memory database = %v, want its mode refused", err)
	}
}
