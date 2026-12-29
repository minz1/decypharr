package migrate_test

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/migrate"
	"github.com/sirrobot01/decypharr/internal/core/migrate/legacytest"
	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
)

func TestALiveByteRangeFileBlocks(t *testing.T) {
	t.Parallel()
	ranged := func(deleted bool) fields {
		return torrent(movieHash, fields{"files": placements{
			"Movie.mkv": file("Movie.mkv", "0123456789abcdef", 100),
			"Disc.iso": {
				"name": "Disc.iso", "id": "4444444444444444", "size": int64(5), "has_byte_range": true,
				"byte_range_start": int64(100), "byte_range_end": int64(104), "deleted": deleted,
			},
		}})
	}

	blocked(t, options(t, record(ranged(false))), `file "Disc.iso" of "Movie.2023" is the byte range [100, 104]`)

	opts := options(t, record(ranged(true)))
	if report := run(t, opts); report.MigratedItems != 1 || !warned(report, "byte range") {
		t.Errorf("deleted byte range: %s", report.Format())
	}
}

func TestNZBManifestsAreValidated(t *testing.T) {
	t.Parallel()
	library := record(usenet(nzbID, nil))
	for name, tc := range map[string]struct {
		damage func(t *testing.T, path string)
		want   string
	}{
		"missing": {
			damage: func(t *testing.T, path string) {
				t.Helper()
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			},
			want: "no NZB manifest",
		},
		"legacy protobuf": {
			damage: func(t *testing.T, path string) {
				t.Helper()
				if err := os.WriteFile(path, []byte("\n\x04abcd"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: "legacy protobuf",
		},
		"no directory": {
			damage: func(t *testing.T, path string) {
				t.Helper()
				if err := os.Rename(filepath.Dir(path), filepath.Dir(path)+".away"); err != nil {
					t.Fatal(err)
				}
			},
			want: "directory is unavailable",
		},
		"zero size without segments": {
			damage: func(t *testing.T, path string) {
				t.Helper()
				manifest(t, filepath.Dir(path), nzbID, meta.File{Name: "Book.epub", Size: 0, Type: meta.TypeMedia})
			},
			want: "no playable entry",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			opts := options(t, library)
			dir := filepath.Join(filepath.Dir(opts.FromDir), "usenet", "meta")
			tc.damage(t, filepath.Join(dir, nzbID+".meta"))

			blocked(t, opts, tc.want)

			if _, err := os.Stat(dir); name == "no directory" && err == nil {
				t.Error("the missing manifest directory was created in the source")
			}
		})
	}
}

func TestNZBManifestDirectoryCanBeNamed(t *testing.T) {
	t.Parallel()
	opts := options(t, record(usenet(nzbID, nil)))
	moved := filepath.Join(t.TempDir(), "manifests")
	if err := os.Rename(filepath.Join(filepath.Dir(opts.FromDir), "usenet", "meta"), moved); err != nil {
		t.Fatal(err)
	}
	opts.NZBMetaDir = moved

	if report := run(t, opts); report.MigratedItems != 1 {
		t.Errorf("report: %s", report.Format())
	}
}

func TestVerifyWantsTheManifestsWhereTheServerReadsThem(t *testing.T) {
	t.Parallel()
	opts := options(t, record(usenet(nzbID, nil)))
	opts.NZBMetaDir = filepath.Join(filepath.Dir(opts.FromDir), "usenet", "meta")
	opts.ServedNZBMetaDir = filepath.Join(t.TempDir(), "usenet", "meta")
	if report := run(t, opts); report.MigratedItems != 1 || !warned(report, opts.ServedNZBMetaDir) {
		t.Fatalf("migrating with a snapshot of the manifests: %s", report.Format())
	}

	opts.Verify = true
	report, err := migrate.Run(t.Context(), opts)
	if err == nil || report.Verified || !strings.Contains(report.Format(), opts.ServedNZBMetaDir) {
		t.Fatalf("verify without the manifests = %v\n%s", err, report.Format())
	}
	if _, err = os.Stat(opts.ServedNZBMetaDir); err == nil {
		t.Error("verify created the manifest folder")
	}

	if err = os.CopyFS(opts.ServedNZBMetaDir, os.DirFS(opts.NZBMetaDir)); err != nil {
		t.Fatal(err)
	}
	if report, err = migrate.Run(t.Context(), opts); err != nil || !report.Verified {
		t.Fatalf("verify with the manifests in place = %v\n%s", err, report.Format())
	}

	manifest(t, opts.ServedNZBMetaDir, nzbID, meta.File{Name: "Book.epub", Size: 0, Type: meta.TypeMedia})
	if report, err = migrate.Run(t.Context(), opts); err == nil || report.Verified ||
		!strings.Contains(report.Format(), "no playable entry") {
		t.Fatalf("verify accepted a zero-size segmentless manifest: %v\n%s", err, report.Format())
	}
}

func TestPrefersAReadyPlacementOverABrokenActiveOne(t *testing.T) {
	t.Parallel()
	two := []string{"a", "b"}
	backup := placement("torbox", "TB1", "downloaded", created-10, two...)
	for name, tc := range map[string]struct {
		active       fields
		placements   int
		wantedActive string
	}{
		"errored": {
			active: placement("realdebrid", "RD1", "error", created, two...), placements: 1, wantedActive: "torbox",
		},
		"downloading again": {
			active: placement("realdebrid", "RD1", "downloading", created, two...), placements: 2,
			wantedActive: "torbox",
		},
		"missing a link": {
			active: placement("realdebrid", "RD1", "downloaded", created, "a"), placements: 2, wantedActive: "torbox",
		},
		"ready": {
			active: placement("realdebrid", "RD1", "downloaded", created, two...), placements: 2,
			wantedActive: "realdebrid",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			opts := options(t, record(torrent(movieHash, fields{
				"files":     placements{"a": file("a", "aaaaaaaaaaaaaaaa", 1), "b": file("b", "bbbbbbbbbbbbbbbb", 1)},
				"providers": placements{"realdebrid": tc.active, "torbox": backup},
			})))

			report := run(t, opts)

			got := item(t, open(t, opts.ToDB), movieHash)
			if got.Active.Provider != tc.wantedActive || len(got.Placements) != tc.placements {
				t.Errorf("active %q of %d: %s", got.Active.Provider, len(got.Placements), report.Format())
			}
		})
	}
}

func TestSurfacesItemsWithoutAUsablePlacement(t *testing.T) {
	t.Parallel()
	for name, held := range map[string]fields{
		"errored":  placement("realdebrid", "RD1", "error", created, "Movie.mkv"),
		"no links": placement("realdebrid", "RD1", "downloaded", created),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			opts := options(t, record(torrent(movieHash, fields{"providers": placements{"realdebrid": held}})))

			report := run(t, opts)

			if report.MigratedItems != 0 || skipped(report)[movieHash] != migrate.SkipNoUsable {
				t.Errorf("report: %s", report.Format())
			}
		})
	}
}

func TestKeepsAPartlyLinkedPlacementWhenNothingBetterExists(t *testing.T) {
	t.Parallel()
	opts := options(t, record(torrent(movieHash, fields{
		"files":     placements{"a": file("a", "aaaaaaaaaaaaaaaa", 1), "b": file("b", "bbbbbbbbbbbbbbbb", 1)},
		"providers": placements{"realdebrid": placement("realdebrid", "RD1", "downloaded", created, "a")},
	})))

	report := run(t, opts)

	if report.MigratedItems != 1 || !warned(report, "1 of 2 live files without a link") {
		t.Errorf("report: %s", report.Format())
	}
}

func TestAnUnmappedProviderBlocks(t *testing.T) {
	t.Parallel()
	library := record(torrent(movieHash, fields{"providers": placements{
		"realdebrid": placement("realdebrid", "RD1", "downloaded", created, "Movie.mkv"),
		"rd-second":  placement("rd-second", "RD2", "downloaded", created, "Movie.mkv"),
	}}))
	opts := options(t, library)
	opts.DefaultAccountID = ""
	opts.AccountID = func(name string) string {
		if name == "realdebrid" {
			return "first"
		}
		return ""
	}

	report := blocked(t, opts, "rd-second no account id")
	if len(report.Blocked) != 1 {
		t.Errorf("blockers: %+v", report.Blocked)
	}

	dry := opts
	dry.DryRun = true
	blocked(t, dry, "rd-second no account id")
}

func TestLiveFileIDCollisionsBlock(t *testing.T) {
	t.Parallel()
	blocked(t, options(t,
		record(torrent("e1", nil)),
		record(torrent("e2", fields{"created_at_unix": created + 1})),
	), `e2 live file "Movie.mkv" and live file "Movie.mkv" of item e1 share the file id 0123456789abcdef`)

	blocked(t, options(t, record(torrent(movieHash, fields{"files": placements{
		"a": file("a", "aaaaaaaaaaaaaaaa", 1), "b": file("b", "aaaaaaaaaaaaaaaa", 1),
	}}))), "share the file id aaaaaaaaaaaaaaaa")
}

func TestADeletedFileGivesUpASharedID(t *testing.T) {
	t.Parallel()
	gone := fields{"name": "Old.mkv", "id": "0123456789abcdef", "deleted": true}
	opts := options(t,
		record(torrent("e1", fields{"files": placements{
			"Old.mkv": gone, "New.mkv": file("New.mkv", "5555555555555555", 1),
		}})),
		record(torrent("e2", fields{"created_at_unix": created + 1, "mount_path": "/legacy/__all__/Movie.2024"})),
	)

	report := run(t, opts)

	db := open(t, opts.ToDB)
	if live := item(t, db, "e2").Files[0].ID; live != "0123456789abcdef" || !warned(report, "shared the id") {
		t.Errorf("live id %s: %s", live, report.Format())
	}
	for _, held := range item(t, db, "e1").Files {
		if held.ID == "0123456789abcdef" {
			t.Errorf("the deleted file kept the id: %+v", held)
		}
	}
}

func TestDerivesTheMissingFolderByTheConfiguredNaming(t *testing.T) {
	t.Parallel()
	entry := torrent("ABC123", fields{
		"name": "Movie.2023.mkv", "original_filename": "Original.Name.mkv",
		"magnet": "magnet:?xt=urn:btih:" + movieHash + "&dn=Submitted%3A+Name",
	})
	for naming, want := range map[string]string{
		"":                   "Movie.2023.mkv",
		"filename":           "Movie.2023.mkv",
		"original":           "Original.Name.mkv",
		"filename_no_ext":    "Movie.2023",
		"original_no_ext":    "Original.Name",
		"arr_submitted_name": "Submitted Name",
		"infohash":           "ABC123",
	} {
		t.Run(want+" "+naming, func(t *testing.T) {
			t.Parallel()
			opts := options(t, legacytest.Record{Key: "ABC123", Entry: entry})
			opts.FolderNaming = naming

			run(t, opts)

			if got := item(t, open(t, opts.ToDB), "abc123").MountPath; got != mountRoot+"/__all__/"+want {
				t.Errorf("mount path %q, want the folder %q", got, want)
			}
		})
	}
}

func TestUnsafePathsBlock(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		record legacytest.Record
		want   string
	}{
		"folder": {
			record: legacytest.Record{Key: movieHash, Folder: "..", Entry: torrent(movieHash, nil)},
			want:   "not a safe folder name",
		},
		"nested folder": {
			record: legacytest.Record{Key: movieHash, Folder: "a/b", Entry: torrent(movieHash, nil)},
			want:   "not a safe folder name",
		},
		"file name": {
			record: record(torrent(movieHash, fields{"files": placements{
				"../up": file("../up", "aaaaaaaaaaaaaaaa", 1),
			}})),
			want: "not a safe relative path",
		},
		"absolute file name": {
			record: record(torrent(movieHash, fields{"files": placements{
				"/etc/x": file("/etc/x", "aaaaaaaaaaaaaaaa", 1),
			}})),
			want: "not a safe relative path",
		},
		"stored mount path": {
			record: record(torrent(movieHash, fields{"mount_path": "/mnt/x/../../etc"})),
			want:   "not a clean absolute path",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			blocked(t, options(t, tc.record), tc.want)
		})
	}
}

func TestMountPathCollisions(t *testing.T) {
	t.Parallel()
	second := func(override fields) fields {
		out := fields{
			"created_at_unix": created + 1,
			"files":           placements{"b": file("b", "bbbbbbbbbbbbbbbb", 1)},
		}
		maps.Copy(out, override)
		return torrent("e2", out)
	}

	for name, paths := range map[string][2]string{
		"the same path":       {"/legacy/__all__/Movie.2023", "/legacy/__all__/Movie.2023"},
		"another parent":      {"/legacy/__all__/Movie.2023", "/legacy/torrents/Movie.2023"},
		"stored and derived":  {"/elsewhere/Movie.2023", ""},
		"both folders derive": {"", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			blocked(t, options(t,
				record(torrent("e1", fields{"mount_path": paths[0]})),
				record(second(fields{"mount_path": paths[1]})),
			), "which is also the folder of item e1")
		})
	}

	opts := options(t,
		record(torrent("e1", fields{"mount_path": "/legacy/__all__/Movie.2023"})),
		record(second(fields{"mount_path": "/legacy/__all__/Movie.2024"})),
	)
	if report := run(t, opts); report.MigratedItems != 2 {
		t.Errorf("distinct folders: %s", report.Format())
	}
}
