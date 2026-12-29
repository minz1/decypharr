package migrate_test

import (
	"maps"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/migrate"
	"github.com/sirrobot01/decypharr/internal/core/migrate/legacytest"
)

func unflagged(override fields) fields {
	out := torrent(movieHash, fields{"state": "downloading", "status": "downloaded", "is_complete": false})
	maps.Copy(out, override)
	return out
}

func TestAnUnflaggedRecordNeedsACompletedGrabOfTheSameAttempt(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		library, queued fields
		skip            string
	}{
		"completed grab":          {queued: unflagged(fields{"state": "pausedUP", "is_complete": true})},
		"republished acting grab": {queued: unflagged(nil), skip: migrate.SkipActive},
		"failed grab": {
			queued: unflagged(fields{"state": "error", "status": "error"}), skip: migrate.SkipFailed,
		},
		"bad flag does not stand in for completion": {
			library: fields{"bad": true}, queued: unflagged(nil), skip: migrate.SkipActive,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			opts := options(t, record(unflagged(tc.library)))
			legacytest.Write(t, opts.FromDir, legacytest.Queue, record(tc.queued))

			report := run(t, opts)

			wanted := 0
			if tc.skip == "" {
				wanted = 1
			}
			if got := skipped(report)[movieHash]; got != tc.skip || report.MigratedItems != wanted {
				t.Errorf("skipped %q, want %q: %s", got, tc.skip, report.Format())
			}
		})
	}
}

func TestALaterFailedGrabKeepsAnIndependentlyCompletedItem(t *testing.T) {
	t.Parallel()
	for name, later := range map[string]int64{"same attempt": created, "later attempt": created + 100} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			opts := options(t, record(torrent(movieHash, nil)))
			legacytest.Write(t, opts.FromDir, legacytest.Queue, record(torrent(movieHash, fields{
				"state": "error", "status": "error", "is_complete": false, "created_at_unix": later,
			})))

			report := run(t, opts)

			if report.MigratedItems != 1 || report.Scanned != 1 || len(report.Skipped) != 0 ||
				!warned(report, "unfinished") {
				t.Errorf("report: %s", report.Format())
			}
		})
	}
}

func TestUnprovenCompletionIsTheOperatorsChoice(t *testing.T) {
	t.Parallel()
	for name, queued := range map[string][]legacytest.Record{
		"no queue record":         nil,
		"grab of another attempt": {record(unflagged(fields{"created_at_unix": created + 100}))},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			opts := options(t, record(unflagged(nil)))
			legacytest.Write(t, opts.FromDir, legacytest.Queue, queued...)

			blocked(t, opts, movieHash+` nothing records that the post-download action`)

			skip := opts
			skip.Unproven = migrate.UnprovenSkip
			report := run(t, skip)
			if report.MigratedItems != 0 || skipped(report)[movieHash] != migrate.SkipNoEvidence {
				t.Errorf("skip: %s", report.Format())
			}

			keep := opts
			keep.Unproven = migrate.UnprovenMigrate
			keep.ToDB += ".keep"
			report = run(t, keep)
			if report.MigratedItems != 1 || !warned(report, "nothing records") {
				t.Errorf("migrate: %s", report.Format())
			}
		})
	}
}

func TestAnIneligibleDuplicateCannotShadowACompletedOne(t *testing.T) {
	t.Parallel()
	for name, newer := range map[string]fields{
		"queued":   {"state": "downloading", "status": "queued", "is_complete": false, "providers": placements{}},
		"failed":   {"state": "error", "status": "error"},
		"unproven": {"state": "downloading", "is_complete": false},
		"no usable placement": {"providers": placements{
			"realdebrid": placement("realdebrid", "RD9", "error", created, "Movie.mkv"),
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			override := fields{
				"updated_at_unix": updated + 1, "category": "newer",
				"files": placements{"Movie.mkv": file("Movie.mkv", "9999999999999999", 100)},
			}
			maps.Copy(override, newer)
			opts := options(t,
				record(torrent("abcd", fields{"category": "completed"})),
				record(torrent("ABCD", override)),
			)

			report := run(t, opts)

			if report.MigratedItems != 1 || report.SkipCounts()[migrate.SkipDuplicate] != 1 ||
				!warned(report, "9999999999999999") {
				t.Fatalf("report: %s", report.Format())
			}
			if got := item(t, open(t, opts.ToDB), "abcd"); got.Category != "completed" {
				t.Errorf("category %q", got.Category)
			}
		})
	}
}

func TestKeepsTheNewestOfTwoCompletedSpellingsAndReportsWhatIsLost(t *testing.T) {
	t.Parallel()
	opts := options(t,
		record(torrent("abcd", fields{"category": "old", "providers": placements{
			"torbox": placement("torbox", "TB1", "downloaded", created, "Movie.mkv"),
		}})),
		record(torrent("ABCD", fields{"category": "new", "updated_at_unix": updated + 1})),
	)

	report := run(t, opts)

	if report.Scanned != 2 || report.MigratedItems != 1 || report.SkipCounts()[migrate.SkipDuplicate] != 1 ||
		!warned(report, `placement "TB1" at "torbox"`) {
		t.Fatalf("report: %s", report.Format())
	}
	if got := item(t, open(t, opts.ToDB), "abcd"); got.Category != "new" {
		t.Errorf("category %q", got.Category)
	}
}
