package migrate_test

import (
	"database/sql"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/migrate"
	"github.com/sirrobot01/decypharr/internal/core/migrate/legacytest"
)

func TestNeverModifiesTheSource(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(t *testing.T, dir string){
		"clean": func(*testing.T, string) {},
		"torn last record": func(t *testing.T, dir string) {
			t.Helper()
			path := filepath.Join(dir, legacytest.Library)
			data, err := os.ReadFile(path)
			if err == nil {
				err = os.WriteFile(path, append(data, 200, 0, 0, 0, 1), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
		},
		"interrupted compaction": rename(".compact.ready"),
		"interrupted swap":       rename(".compact.backup"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			opts := options(t, record(torrent(movieHash, nil)))
			legacytest.Write(t, opts.FromDir, legacytest.Queue, record(torrent("9999", nil)))
			prepare(t, opts.FromDir)
			before := stamps(t, opts.FromDir)

			dry := opts
			dry.DryRun = true
			run(t, dry)
			if report := run(t, opts); report.MigratedItems != 1 {
				t.Errorf("report: %s", report.Format())
			}

			if after := stamps(t, opts.FromDir); !maps.Equal(before, after) {
				t.Errorf("the source changed: %v, then %v", before, after)
			}
		})
	}
}

func rename(suffix string) func(t *testing.T, dir string) {
	return func(t *testing.T, dir string) {
		t.Helper()
		path := filepath.Join(dir, legacytest.Library)
		if err := os.Rename(path, path+suffix); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRefusesAnIncompleteSnapshot(t *testing.T) {
	t.Parallel()
	empty := func(t *testing.T, path string) {
		t.Helper()
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, damage := range map[string]func(t *testing.T, dir string){
		"only an unfinished compaction": rename(".compact.tmp"),
		"empty log": func(t *testing.T, dir string) {
			t.Helper()
			empty(t, filepath.Join(dir, legacytest.Library))
		},
		"empty log beside a backup": func(t *testing.T, dir string) {
			t.Helper()
			rename(".compact.backup")(t, dir)
			empty(t, filepath.Join(dir, legacytest.Library))
		},
		"empty backup alone": func(t *testing.T, dir string) {
			t.Helper()
			rename(".elsewhere")(t, dir)
			empty(t, filepath.Join(dir, legacytest.Library+".compact.backup"))
		},
		"empty queue": func(t *testing.T, dir string) {
			t.Helper()
			empty(t, filepath.Join(dir, legacytest.Queue))
		},
		"only an unfinished queue": func(t *testing.T, dir string) {
			t.Helper()
			empty(t, filepath.Join(dir, legacytest.Queue+".compact.tmp"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			opts := options(t, record(torrent(movieHash, nil)))
			damage(t, opts.FromDir)

			_, err := migrate.Run(t.Context(), opts)

			if err == nil || !strings.Contains(err.Error(), "incomplete snapshot") {
				t.Fatalf("run: %v", err)
			}
			absent(t, opts.ToDB)
		})
	}
}

func TestRefusesAnExistingTarget(t *testing.T) {
	t.Parallel()
	for name, occupy := range map[string]func(t *testing.T, target string){
		"migrated database": func(t *testing.T, target string) {
			t.Helper()
			other := options(t, record(torrent("1234", nil)))
			other.ToDB = target
			run(t, other)
		},
		"empty database": func(t *testing.T, target string) { t.Helper(); open(t, target) },
		"unrelated file": put(""),
		"stale log":      put("-wal"),
		"shared memory":  put("-shm"),
		"rollback log":   put("-journal"),
		"dangling symlink": func(t *testing.T, target string) {
			t.Helper()
			if err := os.Symlink(target+".gone", target); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			opts := options(t, record(torrent(movieHash, nil)))
			occupy(t, opts.ToDB)
			before := listing(t, filepath.Dir(opts.ToDB))

			_, err := migrate.Run(t.Context(), opts)

			if !errors.Is(err, fs.ErrExist) {
				t.Fatalf("run: %v", err)
			}
			if after := listing(t, filepath.Dir(opts.ToDB)); !maps.Equal(before, after) {
				t.Errorf("the target directory changed: %v, then %v", before, after)
			}
			dry := opts
			dry.DryRun = true
			if report := run(t, dry); !warned(report, "a real run is refused") {
				t.Errorf("dry run: %s", report.Format())
			}
		})
	}
}

func put(suffix string) func(t *testing.T, target string) {
	return func(t *testing.T, target string) {
		t.Helper()
		if err := os.WriteFile(target+suffix, []byte("not ours"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func listing(t *testing.T, dir string) map[string]int64 {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int64{}
	for _, entry := range entries {
		info, infoErr := entry.Info()
		if infoErr != nil {
			t.Fatal(infoErr)
		}
		out[entry.Name()] = info.Size()
	}
	return out
}

func TestLeavesUnrelatedFilesBesideTheTarget(t *testing.T) {
	t.Parallel()
	opts := options(t, record(torrent(movieHash, nil)))
	put(".migrating")(t, opts.ToDB)

	run(t, opts)

	if held, err := os.ReadFile(opts.ToDB + ".migrating"); err != nil || string(held) != "not ours" {
		t.Errorf("an unrelated file: %q, %v", held, err)
	}
	noStaging(t, opts.ToDB)
}

func TestRefusesATargetReachedThroughASymlink(t *testing.T) {
	t.Parallel()
	for name, alias := range map[string]func(opts *migrate.Options, link string){
		"target through an alias": func(o *migrate.Options, link string) {
			o.ToDB = filepath.Join(link, "nested", "decypharr.db")
		},
		"source through an alias": func(o *migrate.Options, link string) {
			o.ToDB = filepath.Join(o.FromDir, "decypharr.db")
			o.FromDir = link
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			opts := options(t, record(torrent(movieHash, nil)))
			link := filepath.Join(t.TempDir(), "alias")
			if err := os.Symlink(opts.FromDir, link); err != nil {
				t.Fatal(err)
			}
			alias(&opts, link)

			_, err := migrate.Run(t.Context(), opts)

			if err == nil || !strings.Contains(err.Error(), "inside the legacy store directory") {
				t.Fatalf("run: %v", err)
			}
		})
	}
}

func damage(t *testing.T, path, statement string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(t.Context(), statement)
	if err = errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyFindsRowsThatDoNotBelong(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ statement, want string }{
		"outbox intent": {
			statement: `INSERT INTO outbox_intents (kind, dedupe_key, target_bucket, payload_json, state,
				next_attempt_ns, created_at_ns, updated_at_ns)
				VALUES ('provider_delete', 'k', 'b', '{}', 'pending', 0, 0, 0)`,
			want: "1 outbox intents",
		},
		"grab": {
			statement: `INSERT INTO grabs (id, lookup_key, protocol, profile_name, category, release_name,
				download_action, download_uncached, manual, download_dir, phase, phase_since_ns, created_at_ns,
				updated_at_ns) VALUES ('g', 'g', 'torrent', 'p', 'c', 'r', 'none', 0, 0, '/d', 'queued', 0, 0, 0)`,
			want: "1 grabs",
		},
		"orphan file": {
			statement: `INSERT INTO library_files (file_id, item_id, name, rel_path, size_bytes)
				VALUES ('orphan', 'nobody', 'n', 'n', 1)`,
			want: "broken foreign key",
		},
		"changed provider files": {
			statement: `UPDATE library_placements SET files_json = '[]'`,
			want:      "placement",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			opts := options(t, record(torrent(movieHash, nil)))
			run(t, opts)
			damage(t, opts.ToDB, tc.statement)
			opts.Verify = true

			_, err := migrate.Run(t.Context(), opts)

			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("verify: %v, want %q", err, tc.want)
			}
		})
	}
}

func TestVerifyNeverWritesTheDatabase(t *testing.T) {
	t.Parallel()
	opts := options(t, record(torrent(movieHash, nil)))
	run(t, opts)
	before, err := os.ReadFile(opts.ToDB)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = migrate.Verify(t.Context(), opts); err != nil {
		t.Fatal(err)
	}

	after, err := os.ReadFile(opts.ToDB)
	if err != nil || string(after) != string(before) {
		t.Errorf("the database changed: %v", err)
	}

	other := opts
	other.ToDB = filepath.Join(t.TempDir(), "other.db")
	damage(t, other.ToDB, `CREATE TABLE unrelated (x INTEGER)`)
	held := listing(t, filepath.Dir(other.ToDB))
	if _, err = migrate.Verify(t.Context(), other); err == nil {
		t.Error("verified an unrelated database")
	}
	if now := listing(t, filepath.Dir(other.ToDB)); !maps.Equal(held, now) {
		t.Errorf("verifying changed an unrelated database: %v, then %v", held, now)
	}
}
