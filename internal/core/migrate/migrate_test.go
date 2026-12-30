package migrate_test

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/migrate"
	"github.com/sirrobot01/decypharr/internal/core/migrate/legacytest"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

func TestMigratesACompletedTorrentWithBackupPlacements(t *testing.T) {
	t.Parallel()
	opts := options(t, record(torrent(movieHash, fields{
		"providers": placements{
			"realdebrid": placement("realdebrid", "RD1", "downloaded", created, "Movie.mkv", "Movie.srt"),
			"torbox":     placement("torbox", "TB7", "downloaded", created+10, "Movie.mkv", "Movie.srt"),
		},
		"files": placements{
			"Movie.mkv": file("Movie.mkv", "0123456789abcdef", 100),
			"Movie.srt": file("Movie.srt", "1111111111111111", 10),
			"old.nfo":   {"name": "old.nfo", "id": "2222222222222222", "size": int64(1), "deleted": true},
		},
	})))
	opts.AccountID = func(name string) string { return name + "-main" }

	report := run(t, opts)

	if report.Scanned != 1 || report.MigratedItems != 1 || report.MigratedFiles != 3 ||
		report.MigratedPlacements != 2 || !report.Verified || len(report.Skipped) != 0 || len(report.Warnings) != 0 {
		t.Fatalf("report: %s", report.Format())
	}
	got := item(t, open(t, opts.ToDB), movieHash)
	active := grab.PlacementKey{Provider: "realdebrid", AccountID: "realdebrid-main", ProviderTorrentID: "RD1"}
	if got.Protocol != grab.ProtocolTorrent || got.Name != "Movie.2023" || got.Category != "radarr" ||
		got.MountPath != mountRoot+"/__all__/Movie.2023" || got.Active != active || got.NZBMetaID != "" || got.Bad {
		t.Errorf("item: %+v", got)
	}
	if got.CreatedAt.Unix() != created || got.UpdatedAt.Unix() != updated {
		t.Errorf("times %v %v", got.CreatedAt, got.UpdatedAt)
	}
	want := []store.LibraryFile{
		{ID: "0123456789abcdef", Name: "Movie.mkv", RelPath: "Movie.mkv", SizeBytes: 100},
		{ID: "1111111111111111", Name: "Movie.srt", RelPath: "Movie.srt", SizeBytes: 10},
		{ID: "2222222222222222", Name: "old.nfo", RelPath: "old.nfo", SizeBytes: 1, Deleted: true},
	}
	if !slices.Equal(filesOf(got), want) {
		t.Errorf("files: %+v", filesOf(got))
	}
	if len(got.Placements) != 2 {
		t.Fatalf("placements: %+v", got.Placements)
	}
	backup := got.Placements[1]
	if backup.Key.Provider != "torbox" || backup.Key.AccountID != "torbox-main" ||
		backup.Key.ProviderTorrentID != "TB7" || backup.DownloadedAt.Unix() != created+10 {
		t.Errorf("backup: %+v", backup)
	}
	files, err := provider.DecodeFiles(backup.FilesJSON)
	if err != nil || len(files) != 2 {
		t.Fatalf("files snapshot %q: %v", backup.FilesJSON, err)
	}
	if files[0].ID != "id-Movie.mkv" || files[0].Name != "Movie.mkv" || files[0].Path != "Movie/Movie.mkv" ||
		files[0].Size != 100 || files[0].Link != "https://torbox/Movie.mkv" {
		t.Errorf("file snapshot: %+v", files[0])
	}
}

func TestMigratesACompletedUsenetItem(t *testing.T) {
	t.Parallel()
	opts := options(t, record(usenet(nzbID, fields{"mount_path": "/legacy/__all__/Book"})))

	manifests := filepath.Join(filepath.Dir(opts.FromDir), "usenet", "meta")
	before := stamps(t, manifests)

	report := run(t, opts)

	if after := stamps(t, manifests); !maps.Equal(before, after) {
		t.Errorf("the manifests changed: %v, then %v", before, after)
	}

	if report.MigratedItems != 1 || report.MigratedFiles != 1 || report.MigratedPlacements != 0 {
		t.Fatalf("report: %s", report.Format())
	}
	got := item(t, open(t, opts.ToDB), nzbID)
	if got.Protocol != grab.ProtocolNZB || got.NZBMetaID != nzbID || got.Active != (grab.PlacementKey{}) ||
		got.MountPath != "/legacy/__all__/Book" || len(got.Placements) != 0 || got.Category != "books" {
		t.Errorf("item: %+v", got)
	}
	want := []store.LibraryFile{{ID: "fedcba9876543210", Name: "Book.epub", RelPath: "Book.epub", SizeBytes: 42}}
	if !slices.Equal(filesOf(got), want) {
		t.Errorf("files: %+v", filesOf(got))
	}
}

func TestSkipsWhatIsNotACompletedLibraryItem(t *testing.T) {
	t.Parallel()
	unflagged := func(hash, state, status, placementStatus string) fields {
		return torrent(hash, fields{
			"state": state, "status": status, "is_complete": false,
			"providers": placements{"realdebrid": placement("realdebrid", "RD1", placementStatus, 0)},
		})
	}
	library := map[string]fields{
		"a1": unflagged("a1", "error", "error", "error"),
		"a2": unflagged("a2", "downloading", "queued", "queued"),
		"a3": unflagged("a3", "downloading", "downloading", "downloading"),
		"a4": torrent("a4", fields{"state": "downloading", "status": "", "is_complete": false}),
		"a5": unflagged("a5", "", "", "downloading"),
		"a6": torrent("a6", fields{"files": placements{
			"gone.mkv": {"name": "gone.mkv", "id": "3333333333333333", "deleted": true},
		}}),
		"a7": torrent("a7", fields{"files": placements{}}),
		"a8": torrent("a8", fields{"protocol": "carrier-pigeon"}),
	}
	var records []legacytest.Record
	for _, hash := range slices.Sorted(maps.Keys(library)) {
		records = append(records, record(library[hash]))
	}
	opts := options(t, records...)
	legacytest.Write(t, opts.FromDir, legacytest.Queue,
		record(torrent("a4", fields{"state": "downloading", "status": "downloading", "is_complete": false})),
		record(unflagged("b1", "error", "error", "error")),
		record(unflagged("b2", "downloading", "queued", "queued")),
		record(unflagged("b3", "downloading", "downloading", "downloading")),
		record(unflagged("b4", "downloading", "downloaded", "downloaded")),
		record(torrent("b5", nil)),
	)

	report := run(t, opts)

	want := map[string]string{
		"a1": migrate.SkipFailed, "a2": migrate.SkipQueued, "a3": migrate.SkipDownloading,
		"a4": migrate.SkipActive, "a5": migrate.SkipNotCompleted, "a6": migrate.SkipDeleted,
		"a7": migrate.SkipNoFiles, "a8": migrate.SkipProtocol, "b1": migrate.SkipFailed, "b2": migrate.SkipQueued,
		"b3": migrate.SkipDownloading, "b4": migrate.SkipActive, "b5": migrate.SkipNeverFinished,
	}
	if got := skipped(report); !maps.Equal(got, want) {
		t.Errorf("skipped %v, want %v", got, want)
	}
	if report.Scanned != len(want) || report.MigratedItems != 0 || !report.Verified {
		t.Errorf("report: %s", report.Format())
	}
	if counts := report.SkipCounts(); counts[migrate.SkipFailed] != 2 || counts[migrate.SkipQueued] != 2 {
		t.Errorf("counts: %v", counts)
	}
}

func TestDropsUnnamedPlacementsAndKeepsAValidBackup(t *testing.T) {
	t.Parallel()
	opts := options(t,
		record(torrent("c1", fields{"files": placements{"a": file("a", "c100000000000000", 1)}, "providers": placements{
			"realdebrid": placement("realdebrid", "", "downloaded", created, "a"),
			"alldebrid":  placement("alldebrid", "0", "downloaded", created, "a"),
			"torbox":     placement("torbox", "TB1", "downloaded", created, "a"),
		}})),
		record(torrent("c2", fields{"files": placements{"a": file("a", "c200000000000000", 1)}, "providers": placements{
			"realdebrid": placement("realdebrid", "0", "downloaded", created, "a"),
			"":           placement("", "X1", "downloaded", created, "a"),
		}})),
	)

	report := run(t, opts)

	if report.MigratedItems != 1 || report.MigratedPlacements != 1 {
		t.Fatalf("report: %s", report.Format())
	}
	if want := []migrate.Skip{{ID: "c2", Name: "Movie.2023", Reason: migrate.SkipNoPlacement}}; !slices.Equal(
		report.Skipped, want) {
		t.Errorf("skipped %+v", report.Skipped)
	}
	unnamed := 0
	for _, warning := range report.Warnings {
		if strings.Contains(warning.Reason, "unnamed placement") {
			unnamed++
		}
	}
	if unnamed != 4 || !warned(report, `"realdebrid" is missing or less ready; using "torbox"`) {
		t.Errorf("warnings: %s", report.Format())
	}
	got := item(t, open(t, opts.ToDB), "c1")
	if got.Active.Provider != "torbox" || got.Active.AccountID != account || len(got.Placements) != 1 {
		t.Errorf("item: %+v", got)
	}
}

func TestKeepsBadFlagAndFillsWhatTheLibraryNeverStored(t *testing.T) {
	t.Parallel()
	opts := options(t, legacytest.Record{Key: "D1D1", Folder: "Synced", Entry: torrent("D1D1", fields{
		"bad": true, "category": "", "name": "Synced", "created_at_unix": int64(0), "updated_at_unix": int64(0),
		"added_on_unix": int64(0),
		"files":         placements{"a": {"name": "a", "size": int64(5)}},
	})})

	report := run(t, opts)

	got := item(t, open(t, opts.ToDB), "d1d1")
	if !got.Bad || got.Category != migrate.DefaultCategory || got.MountPath != mountRoot+"/__all__/Synced" ||
		got.CreatedAt.Unix() != 1 || len(got.Files) != 1 || len(got.Files[0].ID) != 16 {
		t.Errorf("item: %+v", got)
	}
	for _, part := range []string{"lowercased", "no category", "no created time", "had no id"} {
		if !warned(report, part) {
			t.Errorf("no warning about %q: %s", part, report.Format())
		}
	}
	again := opts
	again.ToDB = filepath.Join(t.TempDir(), "again.db")
	run(t, again)
	if second := item(t, open(t, again.ToDB), "d1d1"); second.Files[0].ID != got.Files[0].ID {
		t.Errorf("generated id changed between runs: %s, %s", got.Files[0].ID, second.Files[0].ID)
	}
}

func TestMigratingLegacyBadItemMarksLiveFilesBroken(t *testing.T) {
	t.Parallel()
	opts := options(t, record(torrent(movieHash, fields{
		"bad": true,
		"files": placements{
			"a.mkv":   file("a.mkv", "aaaa000000000001", 100),
			"b.mkv":   file("b.mkv", "bbbb000000000002", 200),
			"del.nfo": {"name": "del.nfo", "id": "cccc000000000003", "size": int64(5), "deleted": true},
		},
		"providers": placements{
			"realdebrid": placement("realdebrid", "RD1", "downloaded", created, "a.mkv", "b.mkv"),
		},
	})))

	report := run(t, opts)
	if !report.Verified || report.MigratedItems != 1 || report.MigratedFiles != 3 {
		t.Fatalf("report: %s", report.Format())
	}

	got := item(t, open(t, opts.ToDB), movieHash)
	if !got.Bad || len(got.Files) != 3 {
		t.Fatalf("item: %+v", got)
	}
	for _, f := range got.Files {
		wantBroken := !f.Deleted
		if f.Broken != wantBroken || f.BrokenReason != "" || !f.ReacquireRequestedAt.IsZero() {
			t.Errorf("file %s (deleted=%v): broken=%v reason=%q reqAt=%v, want broken=%v reason=\"\" reqAt=zero",
				f.Name, f.Deleted, f.Broken, f.BrokenReason, f.ReacquireRequestedAt, wantBroken)
		}
	}
}

func TestDryRunReportsWithoutTouchingTheTarget(t *testing.T) {
	t.Parallel()
	opts := options(t,
		record(torrent(movieHash, fields{"providers": placements{
			"realdebrid": placement("realdebrid", "RD1", "downloaded", created, "Movie.mkv"),
			"torbox":     placement("torbox", "", "downloaded", created, "Movie.mkv"),
		}})),
		record(torrent("f1", fields{"status": "error"})),
	)
	opts.DryRun = true

	report := run(t, opts)

	if report.Scanned != 2 || report.MigratedItems != 1 || report.MigratedFiles != 1 ||
		report.MigratedPlacements != 1 || len(report.Skipped) != 1 || !warned(report, "unnamed") || report.Verified {
		t.Errorf("report: %s", report.Format())
	}
	absent(t, opts.ToDB)
	for _, want := range []string{
		"Dry run: the legacy store and the target database are untouched.",
		"Would migrate 1 items, 1 files, 1 placements", "1  failed", `f1 "`,
	} {
		if !strings.Contains(report.Format(), want) {
			t.Errorf("the summary lacks %q:\n%s", want, report.Format())
		}
	}
}

func TestVerifyFindsEveryKindOfDifference(t *testing.T) {
	t.Parallel()
	later := time.Unix(updated+100, 0)
	for name, damage := range map[string]func(ctx context.Context, db *store.Store, at time.Time) error{
		"missing item": func(ctx context.Context, db *store.Store, _ time.Time) error {
			_, err := db.DeleteLibraryItem(ctx, store.DeleteLibraryItemParams{
				ItemID: movieHash, At: later, EveryGrab: true,
			})
			return err
		},
		"bad flag": func(ctx context.Context, db *store.Store, at time.Time) error {
			_, err := db.MarkLibraryItemBad(ctx, movieHash, true, at, later)
			return err
		},
		"active placement": func(ctx context.Context, db *store.Store, at time.Time) error {
			_, err := db.SwitchLibraryPlacement(ctx, movieHash, "torbox", account, "TB7", at, later)
			return err
		},
		"extra item": func(ctx context.Context, db *store.Store, at time.Time) error {
			_, err := db.PublishLibraryItem(ctx, store.PublishLibraryItemParams{
				ID: "extra", Protocol: grab.ProtocolNZB, Name: "n", Category: "c", MountPath: "/m",
				NZBMetaID: "extra", PublishedAt: at,
			})
			return err
		},
		"file id and mount path": func(ctx context.Context, db *store.Store, _ time.Time) error {
			held, _, err := db.GetLibraryItem(ctx, movieHash)
			if err != nil {
				return err
			}
			params := store.PublishLibraryItemParams{
				ID: held.ID, Protocol: held.Protocol, Name: held.Name, Category: held.Category,
				MountPath: "/elsewhere", Active: held.Active, PublishedAt: later,
				Files: []store.LibraryFile{{ID: "5555555555555555", Name: "Movie.mkv", RelPath: "Movie.mkv"}},
			}
			for _, p := range held.Placements {
				params.Placements = append(params.Placements, p.LibraryPlacement)
			}
			_, err = db.PublishLibraryItem(ctx, params)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			opts := options(t, record(torrent(movieHash, fields{"providers": placements{
				"realdebrid": placement("realdebrid", "RD1", "downloaded", created, "Movie.mkv"),
				"torbox":     placement("torbox", "TB7", "downloaded", created, "Movie.mkv"),
			}})))
			run(t, opts)
			verify := opts
			verify.Verify = true
			if report := run(t, verify); !report.Verified {
				t.Fatalf("clean: %s", report.Format())
			}
			db := open(t, opts.ToDB)
			if err := damage(t.Context(), db, item(t, db, movieHash).UpdatedAt); err != nil {
				t.Fatal(err)
			}

			report, err := migrate.Run(t.Context(), verify)

			if err == nil || report.Verified {
				t.Errorf("the difference passed: %v, %s", err, report.Format())
			}
		})
	}
}

func TestLeavesNoTargetWhenItFails(t *testing.T) {
	t.Parallel()
	library := record(torrent(movieHash, nil))
	for name, change := range map[string]func(opts *migrate.Options){
		"no mount root":       func(o *migrate.Options) { o.MountRoot = "" },
		"relative mount root": func(o *migrate.Options) { o.MountRoot = "mnt" },
		"no source":           func(o *migrate.Options) { o.FromDir = filepath.Join(o.FromDir, "nothing") },
		"empty source path":   func(o *migrate.Options) { o.FromDir = "" },
		"dry run and verify":  func(o *migrate.Options) { o.DryRun, o.Verify = true, true },
		"verify of nothing":   func(o *migrate.Options) { o.Verify = true },
		"target in source":    func(o *migrate.Options) { o.ToDB = filepath.Join(o.FromDir, "decypharr.db") },
		"unknown naming":      func(o *migrate.Options) { o.FolderNaming = "by vibes" },
		"unknown policy":      func(o *migrate.Options) { o.Unproven = "maybe" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			opts := options(t, library)
			change(&opts)

			if _, err := migrate.Run(t.Context(), opts); err == nil {
				t.Fatal("the run succeeded")
			}
			absent(t, opts.ToDB)
		})
	}
}

func TestACancelledRunLeavesNoTarget(t *testing.T) {
	t.Parallel()
	opts := options(t, record(torrent(movieHash, nil)))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := migrate.Run(ctx, opts); !errors.Is(err, context.Canceled) {
		t.Fatalf("run: %v", err)
	}
	absent(t, opts.ToDB)
}

func TestReportsAnUndecodableRecord(t *testing.T) {
	t.Parallel()
	opts := options(t, record(torrent(movieHash, nil)))
	writeRaw(t, filepath.Join(opts.FromDir, legacytest.Library), "broken", []byte{0x00})

	report := run(t, opts)

	if report.MigratedItems != 1 || report.SkipCounts()[migrate.SkipUndecodable] != 1 || !warned(report, "decoded") {
		t.Errorf("report: %s", report.Format())
	}
}
