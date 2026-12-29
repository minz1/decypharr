package migrate_test

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/migrate"
	"github.com/sirrobot01/decypharr/internal/core/migrate/legacytest"
	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
)

func TestSymlinkParentTraversalIntoSourceIsRefused(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlinks")
	}
	opts := options(t, record(torrent(movieHash, nil)))
	sub := filepath.Join(opts.FromDir, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	alias := filepath.Join(out, "alias")
	if err := os.Symlink(sub, alias); err != nil {
		t.Fatal(err)
	}
	opts.ToDB = alias + "/../v3.db"

	if _, err := migrate.Run(t.Context(), opts); err == nil {
		t.Fatal("symlink + .. escape into source succeeded")
	}
	absent(t, filepath.Join(opts.FromDir, "v3.db"))
}

func TestUnreadableTargetDirLeavesNothingBehindOnPublishError(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires non-root POSIX permissions")
	}
	opts := options(t, record(torrent(movieHash, nil)))
	dir := filepath.Join(t.TempDir(), "writeonly")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	opts.ToDB = filepath.Join(dir, "v3.db")

	if _, err := migrate.Run(t.Context(), opts); err == nil {
		t.Fatal("migration succeeded when target directory could not be opened for sync")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	absent(t, opts.ToDB)
	run(t, opts)
}

func TestVerifyLeavesNoSidecarsAndWorksOnReadOnlyDir(t *testing.T) {
	t.Parallel()
	opts := options(t, record(torrent(movieHash, nil)))
	run(t, opts)

	opts.Verify = true
	if _, err := migrate.Verify(t.Context(), opts); err != nil {
		t.Fatalf("verify writable: %v", err)
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(opts.ToDB + suffix); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("verify created sidecar %s: %v", suffix, err)
		}
	}
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		return
	}
	dir := filepath.Dir(opts.ToDB)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, err := migrate.Verify(t.Context(), opts); err != nil {
		t.Fatalf("verify on read-only dir: %v", err)
	}
}

func TestMissingTimestampsDoNotMatchQueueAsProof(t *testing.T) {
	t.Parallel()
	lib := torrent(movieHash, fields{
		"state": "downloading", "status": "downloaded", "is_complete": false,
		"created_at_unix": int64(0), "added_on_unix": int64(0), "updated_at_unix": updated,
		"providers": placements{"realdebrid": placement("realdebrid", "RD-LIB", "downloaded", updated, "Movie.mkv")},
	})
	opts := options(t, record(lib))
	q := torrent(movieHash, fields{
		"state": "pausedUP", "status": "downloaded", "is_complete": true,
		"created_at_unix": int64(0), "added_on_unix": int64(0), "updated_at_unix": updated,
		"providers": placements{"realdebrid": placement("realdebrid", "RD-Q", "downloaded", updated, "Movie.mkv")},
	})
	legacytest.Write(t, opts.FromDir, legacytest.Queue, record(q))

	blocked(t, opts, movieHash)
}

func TestUsableDuplicateOutranksBlockedCaseVariant(t *testing.T) {
	t.Parallel()
	older := usenet(nzbID, fields{"created_at_unix": created, "updated_at_unix": created})
	newer := usenet(strings.ToUpper(nzbID), fields{
		"created_at_unix": created,
		"updated_at_unix": updated,
		"providers": placements{
			"usenet": placement("usenet", "missing-manifest-id", "downloaded", updated, "Book.epub"),
		},
	})
	opts := options(t, record(older), record(newer))
	report := run(t, opts)
	if report.MigratedItems != 1 {
		t.Fatalf("migrated %d items, want 1:\n%s", report.MigratedItems, report.Format())
	}
	db := open(t, opts.ToDB)
	got := item(t, db, nzbID)
	if got.NZBMetaID != nzbID {
		t.Fatalf("nzb_meta_id = %q, want %q", got.NZBMetaID, nzbID)
	}
}

func TestNZBManifestWithoutPlayableFilesBlocks(t *testing.T) {
	t.Parallel()
	opts := options(t, record(usenet(nzbID, nil)))
	metaDir := filepath.Join(filepath.Dir(opts.FromDir), "usenet", "meta")
	store, err := meta.Open(metaDir)
	if err != nil {
		t.Fatal(err)
	}
	if err = errors.Join(store.Write(meta.Manifest{ID: nzbID, Name: "Book"}), store.Close()); err != nil {
		t.Fatal(err)
	}
	blocked(t, opts, "no playable entry")
}

func TestPlacementReadinessIgnoresDroppedNegativeSizeFile(t *testing.T) {
	t.Parallel()
	entry := torrent(movieHash, fields{
		"files": placements{
			"Movie.mkv": file("Movie.mkv", "id-live", 100),
			"Bad.mkv":   file("Bad.mkv", "id-neg", -1),
		},
		"providers": placements{
			"realdebrid": placement("realdebrid", "RD1", "downloaded", created, "Bad.mkv"),
		},
	})
	opts := options(t, record(entry))
	report := run(t, opts)
	if report.MigratedItems != 0 {
		t.Fatalf("migrated %d items, want 0:\n%s", report.MigratedItems, report.Format())
	}
	if reason := skipped(report)[movieHash]; reason != migrate.SkipNoUsable {
		t.Fatalf("skip reason = %q, want %q", reason, migrate.SkipNoUsable)
	}
}

func TestVerifyRejectsWrongSQLiteIdentity(t *testing.T) {
	t.Parallel()
	opts := options(t, record(torrent(movieHash, nil)))
	run(t, opts)

	raw, err := sql.Open("sqlite", opts.ToDB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = raw.ExecContext(t.Context(), "PRAGMA application_id = 0"); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	if err = raw.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err = migrate.Verify(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "application id") {
		t.Fatalf("verify error = %v, want application id mismatch", err)
	}
}
