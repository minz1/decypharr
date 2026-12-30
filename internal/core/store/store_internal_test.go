package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"modernc.org/sqlite"
)

func openFile(tb testing.TB, path string) *Store {
	tb.Helper()
	s, err := Open(tb.Context(), path)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = s.Close() })
	return s
}

func rawFile(tb testing.TB, path string, statements ...string) *Store {
	tb.Helper()
	s, err := connect(fileURI(path), 0)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = s.Close() })
	for _, statement := range statements {
		if _, err = s.db.ExecContext(tb.Context(), statement); err != nil {
			tb.Fatal(err)
		}
	}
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

func TestFileURI(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"/config/decypharr.db":      "file:///config/decypharr.db",
		"/odd ?#%.db":               "file:///odd%20%3F%23%25.db",
		"/C:/unix.db":               "file:///C:/unix.db",
		`C:\config\decypharr.db`:    "file:///C:/config/decypharr.db",
		"C:/config/decypharr.db":    "file:///C:/config/decypharr.db",
		`z:\decypharr.db`:           "file:///z:/decypharr.db",
		`C:\odd ?#%.db`:             "file:///C:/odd%20%3F%23%25.db",
		`//server/share/decypharr`:  "file:////server/share/decypharr",
		`C:\config\?mode=memory.db`: "file:///C:/config/%3Fmode=memory.db",
	}
	if runtime.GOOS != "windows" {
		cases[`/unix\name.db`] = "file:///unix%5Cname.db"
	}
	for path, want := range cases {
		uri := fileURI(path)
		if got := uri.String(); got != want || uri.Host != "" {
			t.Errorf("fileURI(%q) = %q with host %q, want %q", path, got, uri.Host, want)
		}
		if _, err := sqlite.NewConnector(uri.String() + "?_foreign_keys=ON"); err != nil {
			t.Errorf("fileURI(%q) is refused: %v", path, err)
		}
	}
}

func TestSQLiteAcceptsADrivePathURI(t *testing.T) {
	t.Parallel()
	uri := fileURI(`C:\missing directory\decypharr.db`)
	s, err := connect(uri, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err = s.db.PingContext(t.Context()); err == nil || strings.Contains(err.Error(), "authority") {
		t.Errorf("open %s = %v, want only the missing directory refused", uri, err)
	}
}

func TestOpenKeepsRowsAndUsesTheExactPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	name := `odd ?mode=memory#50%25\.db`
	if runtime.GOOS == "windows" {
		name = "odd #50%25.db"
	}
	first, err := Open(t.Context(), filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	if err = insert(t.Context(), first.db, validRows()...); err != nil {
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
	for opener := range 8 {
		wg.Go(func() {
			s, err := Open(t.Context(), path)
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = s.Close() }()
			own := validRow("grabs").with(row{"id": strconv.Itoa(opener), "active_attempt_id": nil})
			if err = insert(t.Context(), s.db, entry{"grabs", own}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}

func lockedError(tb testing.TB) error {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "locked.db")
	holder, blocked := rawFile(tb, path), rawFile(tb, path)
	tx, err := holder.db.BeginTx(tb.Context(), nil)
	if err != nil {
		tb.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = blocked.db.ExecContext(tb.Context(), "CREATE TABLE t (x)"); !locked(err) {
		tb.Fatalf("write to a locked database = %v, want it locked", err)
	}
	return err
}

func TestRetryLockedWaitsOutALock(t *testing.T) {
	t.Parallel()
	lock, other := lockedError(t), errors.New("other")
	for name, tc := range map[string]struct {
		results []error
		want    error
	}{
		"no lock":            {[]error{nil}, nil},
		"lock released":      {[]error{lock, lock, lock, nil}, nil},
		"another error":      {[]error{other}, other},
		"lock, then another": {[]error{lock, other}, other},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				err := retryLocked(t.Context(), func() error {
					calls++
					return tc.results[calls-1]
				})
				if !errors.Is(err, tc.want) || calls != len(tc.results) {
					t.Errorf("retryLocked = %v after %d calls, want %v after %d", err, calls, tc.want, len(tc.results))
				}
			})
		})
	}
}

func TestRetryLockedIsBounded(t *testing.T) {
	t.Parallel()
	lock := lockedError(t)
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		err := retryLocked(t.Context(), func() error { return lock })
		if waited := time.Since(start); !errors.Is(err, lock) || waited != lockPatience {
			t.Errorf("retryLocked = %v after %v, want the lock after %v", err, waited, lockPatience)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start := time.Now()
		err := retryLocked(ctx, func() error { return lock })
		if waited := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || waited != time.Second {
			t.Errorf("retryLocked = %v after %v, want the context's end after 1s", err, waited)
		}
	})
}

func TestOpenOfALockedDatabaseEndsWithItsContext(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "decypharr.db")
	holder := rawFile(t, path, "PRAGMA locking_mode = EXCLUSIVE", "CREATE TABLE t (x)")
	if err := holder.db.PingContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := Open(ctx, path); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Open = %v, want the context's end", err)
	}
	if waited := time.Since(start); waited >= lockWaitMillis*time.Millisecond {
		t.Errorf("Open returned %v after its context ended", waited)
	}
}

func TestOpenRefusesAnUnrelatedDatabaseUntouched(t *testing.T) {
	t.Parallel()
	setAppID := fmt.Sprintf("PRAGMA application_id = %d", applicationID)
	for name, tc := range map[string]struct {
		statements []string
		want       string
	}{
		"no version":    {[]string{"CREATE TABLE movies (id)"}, `it holds ["movies"]`},
		"view only":     {[]string{"CREATE VIEW reports AS SELECT 1"}, `it holds ["reports"]`},
		"app id only":   {[]string{"PRAGMA application_id = 42"}, "application id 0x2a"},
		"our version":   {[]string{"CREATE TABLE movies (id)", "PRAGMA user_version = 1"}, "application id 0x0"},
		"old schema":    {[]string{Schema(), "PRAGMA user_version = 1"}, "application id 0x0"},
		"later version": {[]string{"CREATE TABLE grabs (id)", "PRAGMA user_version = 4"}, "schema version 4 is not 3"},
		"one table missing": {
			[]string{Schema(), "DROP TABLE prune_ledger", setAppID, "PRAGMA user_version = 1"},
			`["prune_ledger"] are missing`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "other.db")
			raw := rawFile(t, path, tc.statements...)
			before := column(t, raw.db, "SELECT name FROM sqlite_master ORDER BY name")
			if _, err := Open(t.Context(), path); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Open = %v, want %q", err, tc.want)
			}
			if after := column(
				t,
				raw.db,
				"SELECT name FROM sqlite_master ORDER BY name",
			); !slices.Equal(
				after,
				before,
			) {
				t.Errorf("Open changed the schema from %q to %q", before, after)
			}
			if mode := column(t, raw.db, "PRAGMA journal_mode"); !slices.Equal(mode, []string{"delete"}) {
				t.Errorf("Open changed the journal mode to %q", mode)
			}
		})
	}
}

func TestOpenMigratesV1DatabaseToCurrentAndRecoversOutbox(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "v1.db")
	setAppID := fmt.Sprintf("PRAGMA application_id = %d", applicationID)
	v1Schema := strings.Replace(
		Schema(),
		"'articles_missing', 'provider_rejected', 'content_rejected'",
		"'articles_missing', 'provider_rejected'",
		1,
	)
	raw := rawFile(t, path,
		v1Schema,
		"ALTER TABLE outbox_intents DROP COLUMN checkpoint_json",
		setAppID,
		"PRAGMA user_version = 1",
		`INSERT INTO outbox_intents (
			kind, dedupe_key, target_bucket, grab_id, payload_json, state,
			attempts, next_attempt_ns, created_at_ns, updated_at_ns
		) VALUES ('dir_cleanup', 'dir_cleanup:g1', 'local', 'g1',
			'{"kind":"dir_cleanup","grab_id":"g1","download_dir":"/tmp/x"}', 'running', 1, 0, 1, 1)`,
	)
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	s := openFile(t, path)
	if got := column(t, s.db, "PRAGMA user_version"); !slices.Equal(got, []string{"3"}) {
		t.Fatalf("user_version = %q, want [3]", got)
	}
	recovered, err := s.RecoverRunningIntents(t.Context(), time.Now().UTC())
	if err != nil {
		t.Fatalf("RecoverRunningIntents after v1 upgrade: %v", err)
	}
	if len(recovered) != 1 || recovered[0].State != IntentPending {
		t.Errorf("recovered = %+v, want 1 pending intent", recovered)
	}
}

func TestOpenMigratesV2DatabaseToV3AndAcceptsContentRejected(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "v2.db")
	setAppID := fmt.Sprintf("PRAGMA application_id = %d", applicationID)
	v2Schema := strings.Replace(
		Schema(),
		"'articles_missing', 'provider_rejected', 'content_rejected'",
		"'articles_missing', 'provider_rejected'",
		1,
	)
	raw := rawFile(t, path,
		v2Schema,
		setAppID,
		"PRAGMA user_version = 2",
	)
	var seed []entry
	for _, item := range validRows() {
		if item.table == "grabs" || item.table == "placements" {
			seed = append(seed, item)
		}
	}
	if err := insert(t.Context(), raw.db, seed...); err != nil {
		t.Fatalf("seed v2 grabs/placements: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	s := openFile(t, path)
	if got := column(t, s.db, "PRAGMA user_version"); !slices.Equal(got, []string{"3"}) {
		t.Fatalf("user_version = %q, want [3]", got)
	}
	if got := column(t, s.db, "SELECT id FROM grabs"); !slices.Equal(got, []string{"g"}) {
		t.Fatalf("grabs after v2->v3 migration = %q, want [g]", got)
	}
	if got := column(t, s.db, "SELECT provider_torrent_id FROM placements"); !slices.Equal(got, []string{"ABC"}) {
		t.Fatalf("placements after v2->v3 migration = %q, want [ABC]", got)
	}
	if err := update(t, s, "grabs.failure_verdict", "content_rejected"); err != nil {
		t.Fatalf("update grabs.failure_verdict = content_rejected after v2->v3 migration: %v", err)
	}
	// Verify foreign keys remain enforced after migration.
	if _, err := s.db.ExecContext(t.Context(),
		"UPDATE grabs SET active_attempt_id = 999 WHERE id = 'g'"); err == nil {
		t.Error("foreign keys were not enforced after v2->v3 migration")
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

func TestEnableWALRefusesAnotherJournalMode(t *testing.T) {
	t.Parallel()
	if err := memoryStore(t).enableWAL(t.Context()); err == nil || !strings.Contains(err.Error(), `"memory"`) {
		t.Errorf("enableWAL on a memory database = %v, want its mode refused", err)
	}
}
