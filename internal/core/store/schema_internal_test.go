package store

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/outcome/persisted"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
)

type row map[string]any

func (r row) with(changes row) row {
	out := maps.Clone(r)
	maps.Copy(out, changes)
	return out
}

type entry struct {
	table string
	row   row
}

func validRows() []entry {
	return []entry{
		{"grabs", row{
			"id": "g", "lookup_key": "hash", "protocol": "torrent", "profile_name": "sonarr", "category": "tv",
			"release_name": "Release", "download_action": "symlink", "download_uncached": 1, "manual": 0,
			"download_dir": "/downloads/tv/g", "phase": "provider", "phase_since_ns": 1, "active_attempt_id": 1,
			"created_at_ns": 1, "updated_at_ns": 1,
		}},
		{"placements", row{
			"grab_id": "g", "provider": "realdebrid", "account_id": "main", "provider_torrent_id": "ABC",
			"status": "downloading", "added_at_ns": 1,
		}},
		{"library_items", row{
			"id": "i", "protocol": "torrent", "name": "Release", "category": "tv", "mount_path": "/mnt/Release",
			"active_provider": "realdebrid", "active_account_id": "main", "active_torrent_id": "ABC",
			"created_at_ns": 1, "updated_at_ns": 1,
		}},
		{"library_files", row{
			"file_id": "f", "item_id": "i", "name": "a.mkv", "rel_path": "a.mkv", "size_bytes": 1,
		}},
		{"library_placements", row{
			"item_id": "i", "provider": "realdebrid", "account_id": "main", "provider_torrent_id": "ABC",
			"files_json": "[]", "downloaded_at_ns": 1,
		}},
		{"outbox_intents", row{
			"kind": "arr_fail", "dedupe_key": "arr_fail:g:1", "target_bucket": "sonarr:realdebrid",
			"payload_json": "{}", "state": "pending", "next_attempt_ns": 1, "created_at_ns": 1, "updated_at_ns": 1,
		}},
		{"breaker_sightings", row{
			"bucket": "sonarr:realdebrid", "source": "sweep", "reason": "gone", "seen_at_ns": 1,
		}},
		{"prune_ledger", row{"item_id": "i", "unreferenced_since_ns": 1, "last_seen_scan_ns": 1}},
	}
}

func validRow(table string) row {
	for _, e := range validRows() {
		if e.table == table {
			return e.row
		}
	}
	return nil
}

func nzbItem() row {
	return validRow("library_items").with(row{
		"id": "n", "protocol": "nzb", "nzb_meta_id": "meta",
		"active_provider": nil, "active_account_id": nil, "active_torrent_id": nil,
	})
}

func insert(ctx context.Context, db *sql.DB, entries ...entry) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, e := range entries {
		columns := slices.Sorted(maps.Keys(e.row))
		values := make([]any, 0, len(columns))
		for _, column := range columns {
			values = append(values, e.row[column])
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO "+e.table+" ("+strings.Join(columns, ", ")+") VALUES (?"+
			strings.Repeat(", ?", len(columns)-1)+")", values...); err != nil {
			return err
		}
	}
	return tx.Commit()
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

func filledStore(tb testing.TB) *Store {
	tb.Helper()
	s := memoryStore(tb)
	if err := insert(tb.Context(), s.db, validRows()...); err != nil {
		tb.Fatal(err)
	}
	return s
}

func resultCode(err error) int {
	if failure, ok := errors.AsType[*sqlite.Error](err); ok {
		return failure.Code()
	}
	return sqlite3.SQLITE_OK
}

func wantCode(tb testing.TB, err error, code int, what string) {
	tb.Helper()
	if got := resultCode(err); got != code || (err == nil) != (code == sqlite3.SQLITE_OK) {
		tb.Errorf("%s: %v (code %d), want code %d", what, err, got, code)
	}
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

func columnsWhere(tb testing.TB, s *Store, condition string) []string {
	tb.Helper()
	return column(tb, s.db, `SELECT t.name || '.' || c.name FROM pragma_table_list t JOIN pragma_table_info(t.name) c
		WHERE t.schema = 'main' AND t.name NOT GLOB 'sqlite_*' AND `+condition+` ORDER BY 1`)
}

func update(tb testing.TB, s *Store, qualified string, value any) error {
	tb.Helper()
	table, name, _ := strings.Cut(qualified, ".")
	_, err := s.db.ExecContext(tb.Context(), "UPDATE "+table+" SET "+name+" = ?", value)
	return err
}

func TestSchemaCreatesEveryTableAndIndex(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	strict := column(t, s.db, `SELECT name FROM pragma_table_list
		WHERE schema = 'main' AND strict = 1 AND type = 'table' ORDER BY name`)
	all := column(t, s.db, `SELECT name FROM pragma_table_list
		WHERE schema = 'main' AND name NOT GLOB 'sqlite_*' ORDER BY name`)
	if !slices.Equal(strict, tables()) || !slices.Equal(all, tables()) {
		t.Errorf("strict tables = %q of %q, want %q", strict, all, tables())
	}
	indexes := column(t, s.db, `SELECT m.name || ':' || m.tbl_name || ':' || group_concat(i.name, ',')
		FROM sqlite_master m JOIN pragma_index_info(m.name) i
		WHERE m.type = 'index' AND m.sql IS NOT NULL GROUP BY m.name ORDER BY m.name`)
	want := []string{
		"idx_breaker_bucket_time:breaker_sightings:bucket,seen_at_ns",
		"idx_grabs_lookup_key:grabs:lookup_key",
		"idx_grabs_phase:grabs:phase",
		"idx_outbox_due:outbox_intents:state,next_attempt_ns,created_at_ns,id",
		"idx_placements_active_ref:placements:provider,account_id,provider_torrent_id,grab_id",
		"idx_placements_grab:placements:grab_id",
	}
	if !slices.Equal(indexes, want) {
		t.Errorf("indexes = %q, want %q", indexes, want)
	}
	if !strings.Contains(Schema(), "CREATE TABLE grabs") {
		t.Error("Schema() does not hold the embedded schema")
	}
}

func TestSchemaRequiresEveryColumnButTheActivePlacement(t *testing.T) {
	t.Parallel()
	s := filledStore(t)
	nullable := columnsWhere(t, s, `c."notnull" = 0`)
	want := []string{
		"breaker_sightings.id", "grabs.active_attempt_id",
		"library_items.active_account_id", "library_items.active_provider", "library_items.active_torrent_id",
		"outbox_intents.id", "placements.attempt_id",
	}
	if !slices.Equal(nullable, want) {
		t.Errorf("nullable columns = %q, want %q", nullable, want)
	}
	required := columnsWhere(t, s, `c."notnull" = 1`)
	if len(required) == 0 {
		t.Fatal("no required columns found")
	}
	for _, name := range required {
		wantCode(t, update(t, s, name, nil), sqlite3.SQLITE_CONSTRAINT_NOTNULL, name+" = NULL")
	}
}

func TestSchemaRefusesTheWrongStorageClass(t *testing.T) {
	t.Parallel()
	s := filledStore(t)
	texts, numbers := columnsWhere(t, s, "c.type = 'TEXT'"), columnsWhere(t, s, "c.type != 'TEXT' AND c.pk = 0")
	if len(texts) == 0 || len(numbers) == 0 {
		t.Fatalf("found %d text and %d number columns", len(texts), len(numbers))
	}
	for _, name := range texts {
		for _, blob := range [][]byte{{}, []byte("0"), []byte("ABC")} {
			wantCode(t, update(t, s, name, blob), sqlite3.SQLITE_CONSTRAINT_DATATYPE, name+" = a blob")
		}
	}
	for _, name := range numbers {
		wantCode(t, update(t, s, name, "half"), sqlite3.SQLITE_CONSTRAINT_DATATYPE, name+" = text")
	}
}

func TestSchemaAcceptsEveryAllowedValue(t *testing.T) {
	t.Parallel()
	missing, rejected, contentRejected := verdictTexts(t)
	for name, values := range map[string][]any{
		"grabs.protocol":           {"torrent", "nzb"},
		"grabs.download_action":    profileActions(),
		"grabs.download_uncached":  {0, 1},
		"grabs.manual":             {0, 1},
		"grabs.phase":              reducerPhases(),
		"grabs.failure_verdict":    {"", missing, rejected, contentRejected},
		"placements.status":        {"queued", "downloading", "downloaded", "failed", "dropped"},
		"placements.progress":      {0, 0.5, 1},
		"library_files.broken":     {0, 1},
		"outbox_intents.kind":      reducerIntents(),
		"outbox_intents.state":     {"pending", "running", "done", "cancelled", "dead"},
		"breaker_sightings.source": {"admit", "sweep", "stream", "manual"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := filledStore(t)
			for _, value := range values {
				if err := update(t, s, name, value); err != nil {
					t.Errorf("%s = %v: %v", name, value, err)
				}
			}
		})
	}
}

func verdictTexts(tb testing.TB) (string, string, string) {
	tb.Helper()
	missing, err := outcome.ArticlesMissing(answertest.Missing(tb)).MarshalText()
	if err != nil {
		tb.Fatal(err)
	}
	refusal := outcome.ProviderRejected(outcome.PlacementContext{Provider: "realdebrid"}, "dead")
	rejected, err := outcome.VerdictOnRelease(refusal).MarshalText()
	if err != nil {
		tb.Fatal(err)
	}
	contentVerdict, err := persisted.DecodeVerdict("content_rejected")
	if err != nil {
		tb.Fatal(err)
	}
	contentRejected, err := contentVerdict.MarshalText()
	if err != nil {
		tb.Fatal(err)
	}
	return string(missing), string(rejected), string(contentRejected)
}

func profileActions() []any {
	return []any{
		string(profile.ActionSymlink), string(profile.ActionDownload),
		string(profile.ActionSTRM), string(profile.ActionNone),
	}
}

func reducerPhases() []any {
	return []any{
		grab.PhaseQueued.String(), grab.PhaseThrottled.String(), grab.PhaseSubmitting.String(),
		grab.PhaseProvider.String(), grab.PhaseAwaitingLinks.String(), grab.PhaseActing.String(),
		grab.PhaseComplete.String(), grab.PhaseFailed.String(), grab.PhaseDeleting.String(),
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
	refused := map[string][]any{
		"grabs.protocol":                          {"", "usenet", "TORRENT"},
		"grabs.download_action":                   {"", "copy", "Symlink"},
		"grabs.download_uncached":                 {-1, 2},
		"grabs.manual":                            {-1, 2},
		"grabs.phase":                             {"", grab.PhaseInvalid.String(), "Queued"},
		"grabs.failure_verdict":                   {"none", "bad"},
		"grabs.active_attempt_id":                 {0, -1},
		"placements.attempt_id":                   {0, -1},
		"placements.provider":                     {""},
		"placements.account_id":                   {""},
		"placements.provider_torrent_id":          {"", "0", 0},
		"placements.status":                       {"", "stalled"},
		"placements.progress":                     {-0.01, 1.01, 50, 100},
		"library_items.protocol":                  {"", "usenet", "nzb"},
		"library_items.active_provider":           {"", nil},
		"library_items.active_account_id":         {"", nil},
		"library_items.active_torrent_id":         {"", "0", 0, nil},
		"library_items.nzb_meta_id":               {"meta"},
		"library_files.broken":                    {-1, 2},
		"library_files.reacquire_requested_at_ns": {-1},
		"library_placements.provider":             {""},
		"library_placements.account_id":           {""},
		"library_placements.provider_torrent_id":  {"", "0", 0},
		"outbox_intents.id":                       {0, -1},
		"outbox_intents.kind":                     {"", "arr_blocklist"},
		"outbox_intents.state":                    {"", "failed"},
		"breaker_sightings.id":                    {0, -1},
		"breaker_sightings.source":                {"", "poll"},
	}
	for _, name := range []string{
		"grabs.id", "grabs.lookup_key", "grabs.profile_name", "grabs.category", "grabs.release_name",
		"grabs.download_dir", "library_items.id", "library_items.name", "library_items.category",
		"library_items.mount_path", "library_files.file_id", "library_files.name", "library_files.rel_path",
		"outbox_intents.dedupe_key", "outbox_intents.target_bucket", "breaker_sightings.bucket",
		"breaker_sightings.reason", "prune_ledger.item_id",
	} {
		refused[name] = []any{""}
	}
	for name, values := range refused {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := filledStore(t)
			for _, value := range values {
				wantCode(t, update(t, s, name, value), sqlite3.SQLITE_CONSTRAINT_CHECK, name+" refused")
			}
		})
	}
}

func TestInsertedIDsArePositive(t *testing.T) {
	t.Parallel()
	for table, id := range map[string]string{
		"placements": "attempt_id", "outbox_intents": "id", "breaker_sightings": "id",
	} {
		t.Run(table, func(t *testing.T) {
			t.Parallel()
			s := filledStore(t)
			fresh := validRow(table).with(row{id: 0})
			if table == "placements" {
				fresh["provider_torrent_id"] = "DEF"
			}
			if table == "outbox_intents" {
				fresh["dedupe_key"] = "arr_fail:g:2"
			}
			for value, code := range map[int]int{
				-1: sqlite3.SQLITE_CONSTRAINT_CHECK, 0: sqlite3.SQLITE_CONSTRAINT_CHECK, 9: sqlite3.SQLITE_OK,
			} {
				err := insert(t.Context(), s.db, entry{table, fresh.with(row{id: value})})
				wantCode(t, err, code, table+" insert")
			}
			delete(fresh, id)
			if table == "placements" {
				fresh["provider_torrent_id"] = "GHI"
			}
			if table == "outbox_intents" {
				fresh["dedupe_key"] = "arr_fail:g:3"
			}
			wantCode(t, insert(t.Context(), s.db, entry{table, fresh}), sqlite3.SQLITE_OK, table+" generated id")
			if got := column(t, s.db, "SELECT max("+id+") FROM "+table); got[0] != "10" {
				t.Errorf("generated %s = %s, want 10", id, got[0])
			}
		})
	}
}

func TestSchemaRefusesDuplicates(t *testing.T) {
	t.Parallel()
	const primary, unique = sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY, sqlite3.SQLITE_CONSTRAINT_UNIQUE
	for name, tc := range map[string]struct {
		table   string
		changes row
		want    int
	}{
		"grab id":                      {"grabs", row{}, primary},
		"library item id":              {"library_items", row{}, primary},
		"file id":                      {"library_files", row{"name": "b.mkv"}, primary},
		"file name in one item":        {"library_files", row{"file_id": "f2"}, unique},
		"account in one item":          {"library_placements", row{"provider_torrent_id": "DEF"}, primary},
		"intent dedupe key":            {"outbox_intents", row{"kind": "dir_cleanup"}, unique},
		"prune entry":                  {"prune_ledger", row{}, primary},
		"another account in one item":  {"library_placements", row{"account_id": "spare"}, sqlite3.SQLITE_OK},
		"another sighting":             {"breaker_sightings", row{}, sqlite3.SQLITE_OK},
		"another grab of the same key": {"grabs", row{"id": "g2", "active_attempt_id": nil}, sqlite3.SQLITE_OK},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := filledStore(t)
			err := insert(t.Context(), s.db, entry{tc.table, validRow(tc.table).with(tc.changes)})
			wantCode(t, err, tc.want, "insert")
		})
	}
}

func TestOneGrabHoldsAnActivePlacementOnce(t *testing.T) {
	t.Parallel()
	for status, want := range map[string]int{
		"queued": sqlite3.SQLITE_CONSTRAINT_UNIQUE, "downloading": sqlite3.SQLITE_CONSTRAINT_UNIQUE,
		"downloaded": sqlite3.SQLITE_CONSTRAINT_UNIQUE, "failed": sqlite3.SQLITE_OK, "dropped": sqlite3.SQLITE_OK,
	} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			s := filledStore(t)
			if err := update(t, s, "placements.status", status); err != nil {
				t.Fatal(err)
			}
			again := entry{"placements", validRow("placements")}
			wantCode(t, insert(t.Context(), s.db, again), want, "retry after "+status)
			for _, changes := range []row{{"account_id": "spare"}, {"provider_torrent_id": "DEF"}} {
				other := entry{"placements", validRow("placements").with(changes)}
				wantCode(t, insert(t.Context(), s.db, other), sqlite3.SQLITE_OK, "a different placement")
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
	for parent, dependents := range children {
		t.Run(parent, func(t *testing.T) {
			t.Parallel()
			empty, filled := memoryStore(t), filledStore(t)
			if _, err := filled.db.ExecContext(t.Context(), "DELETE FROM "+parent); err != nil {
				t.Fatal(err)
			}
			for _, table := range dependents {
				err := insert(t.Context(), empty.db, entry{table, validRow(table)})
				wantCode(t, err, sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY, "orphan in "+table)
				if left := column(t, filled.db, "SELECT count(*) FROM "+table); left[0] != "0" {
					t.Errorf("%s keeps %s rows after its %s row is gone", table, left[0], parent)
				}
			}
		})
	}
}

func TestAnActivePlacementBelongsToItsOwnRecord(t *testing.T) {
	t.Parallel()
	second := entry{"grabs", validRow("grabs").with(row{"id": "g2", "active_attempt_id": 2})}
	foreign := entry{"grabs", validRow("grabs").with(row{"id": "g2", "active_attempt_id": 1})}
	placement := entry{"placements", validRow("placements").with(row{"grab_id": "g2"})}
	item := entry{"library_items", validRow("library_items").with(row{"id": "i2"})}
	held := validRow("library_placements").with(row{"item_id": "i2"})
	const refused = sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY
	for name, tc := range map[string]struct {
		entries []entry
		want    int
	}{
		"grab with its placement":       {[]entry{second, placement}, sqlite3.SQLITE_OK},
		"another grab's placement":      {[]entry{foreign, placement}, refused},
		"a placement that is not there": {[]entry{second}, refused},
		"item with its placement":       {[]entry{item, {"library_placements", held}}, sqlite3.SQLITE_OK},
		"item without a placement":      {[]entry{item}, refused},
		"item at another provider": {
			[]entry{item, {"library_placements", held.with(row{"provider": "torbox"})}}, refused,
		},
		"item at another account": {
			[]entry{item, {"library_placements", held.with(row{"account_id": "spare"})}}, refused,
		},
		"item with another torrent": {
			[]entry{item, {"library_placements", held.with(row{"provider_torrent_id": "DEF"})}}, refused,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := filledStore(t)
			wantCode(t, insert(t.Context(), s.db, tc.entries...), tc.want, "commit")
			if err := insert(t.Context(), s.db, entry{"library_items", nzbItem()}); err != nil {
				t.Errorf("the store is unusable afterwards: %v", err)
			}
		})
	}
}

func TestAnActivePlacementCannotBeDeletedAlone(t *testing.T) {
	t.Parallel()
	for _, table := range []string{"placements", "library_placements"} {
		s := filledStore(t)
		_, err := s.db.ExecContext(t.Context(), "DELETE FROM "+table)
		wantCode(t, err, sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY, "delete from "+table)
	}
}

func TestAnNZBItemHasAManifestAndNoPlacement(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		changes row
		want    int
	}{
		"valid":        {row{}, sqlite3.SQLITE_OK},
		"no manifest":  {row{"nzb_meta_id": ""}, sqlite3.SQLITE_CONSTRAINT_CHECK},
		"a provider":   {row{"active_provider": "realdebrid"}, sqlite3.SQLITE_CONSTRAINT_CHECK},
		"an account":   {row{"active_account_id": "main"}, sqlite3.SQLITE_CONSTRAINT_CHECK},
		"a torrent id": {row{"active_torrent_id": "ABC"}, sqlite3.SQLITE_CONSTRAINT_CHECK},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := insert(t.Context(), memoryStore(t).db, entry{"library_items", nzbItem().with(tc.changes)})
			wantCode(t, err, tc.want, "insert")
		})
	}
}

func TestAttemptIDsAreNeverReused(t *testing.T) {
	t.Parallel()
	s := filledStore(t)
	if err := update(t, s, "grabs.active_attempt_id", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), "DELETE FROM placements"); err != nil {
		t.Fatal(err)
	}
	if err := insert(t.Context(), s.db, entry{"placements", validRow("placements")}); err != nil {
		t.Fatal(err)
	}
	if got := column(t, s.db, "SELECT attempt_id FROM placements"); !slices.Equal(got, []string{"2"}) {
		t.Errorf("attempt after a deleted attempt 1 = %q, want 2", got)
	}
}
