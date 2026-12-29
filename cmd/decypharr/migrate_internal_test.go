package decypharr

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/migrate"
	"github.com/sirrobot01/decypharr/internal/core/migrate/legacytest"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/logger"
	"github.com/sirrobot01/decypharr/pkg/service"
	"github.com/sirrobot01/decypharr/pkg/service/servicetest"
)

const (
	legacyHash    = "aabbccddeeff00112233445566778899aabbccdd"
	legacyCreated = int64(1_700_000_000)
	legacyDebrid  = "torbox main"
)

func legacyEntry(edit func(legacytest.Fields)) legacytest.Fields {
	entry := legacytest.Fields{
		"protocol": "torrent", "info_hash": legacyHash, "name": "Example.Release", "category": "radarr",
		"state": "pausedUP", "status": "downloaded", "is_complete": true, "active_provider": legacyDebrid,
		"created_at_unix": legacyCreated, "updated_at_unix": legacyCreated, "added_on_unix": legacyCreated,
		"files": map[string]legacytest.Fields{"example.mkv": {
			"name": "example.mkv", "id": "0123456789abcdef", "size": int64(100), "info_hash": legacyHash,
			"added_on_unix": legacyCreated,
		}},
		"providers": map[string]legacytest.Fields{legacyDebrid: {
			"provider": legacyDebrid, "id": "TB1", "status": "downloaded", "progress": 1.0,
			"has_downloaded_at": true, "downloaded_at_unix": legacyCreated,
			"files": map[string]legacytest.Fields{"example.mkv": {
				"id": "1", "link": "https://example.invalid/1", "path": "Example/example.mkv",
			}},
		}},
	}
	if edit != nil {
		edit(entry)
	}
	return entry
}

func legacyData(t *testing.T, edit func(legacytest.Fields)) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "db"), 0o700); err != nil {
		t.Fatal(err)
	}
	legacytest.Write(t, filepath.Join(dir, "db"), legacytest.Library,
		legacytest.Record{Key: legacyHash, Folder: "Example.Release", Entry: legacyEntry(edit)})
	return dir
}

func runMigrate(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := Migrate(t.Context(), dir, args, config.MapEnv(nil), &out)
	return out.String(), err
}

func migrated(t *testing.T, dir string) store.LibraryItemSnapshot {
	t.Helper()
	held, err := store.Open(t.Context(), filepath.Join(dir, service.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	item, found, err := held.GetLibraryItem(t.Context(), legacyHash)
	if err != nil || !found {
		t.Fatalf("the migrated item: found %t, %v", found, err)
	}
	return item
}

func TestMigrateMovesTheLegacyLibrary(t *testing.T) {
	t.Parallel()
	dir := legacyData(t, nil)

	out, err := runMigrate(t, dir)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}

	if !strings.Contains(out, "Migrated 1 items, 1 files, 1 placements") {
		t.Fatalf("report = %s", out)
	}
	item := migrated(t, dir)
	if got, want := item.Active.AccountID, config.DebridAccountID(legacyDebrid); got != want {
		t.Fatalf("account = %q, want the ID the runtime gives that debrid, %q", got, want)
	}
	if want := filepath.Join(dir, "mount", "__all__", "Example.Release"); item.MountPath != want {
		t.Fatalf("mount path = %q, want %q", item.MountPath, want)
	}
	if out, err = runMigrate(t, dir, "--verify"); err != nil {
		t.Fatalf("verify: %v\n%s", err, out)
	}
	if _, err = runMigrate(t, dir); err == nil {
		t.Fatal("a second migration overwrote the database")
	}
}

func TestMigrateDryRunWritesNothing(t *testing.T) {
	t.Parallel()
	dir := legacyData(t, nil)
	before := dataFiles(t, dir)

	out, err := runMigrate(t, dir, "--dry-run")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}

	if !strings.Contains(out, "Would migrate 1 items") {
		t.Fatalf("report = %s", out)
	}
	if got := dataFiles(t, dir); !slices.Equal(got, before) {
		t.Fatalf("the data folder holds %v after the dry run, want %v", got, before)
	}
}

func TestMigrateNeverWritesConfiguration(t *testing.T) {
	t.Parallel()
	dir := legacyData(t, nil)
	want := sorted(append(dataFiles(t, dir), service.DatabaseName))
	if out, err := runMigrate(t, dir); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err := runMigrate(t, dir, "--verify"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := dataFiles(t, dir); !slices.Equal(got, want) {
		t.Fatalf("the data folder holds %v, want %v", got, want)
	}
}

func sorted(names []string) []string {
	slices.Sort(names)
	return names
}

func dataFiles(t *testing.T, dir string) []string {
	t.Helper()
	var found []string
	err := fs.WalkDir(os.DirFS(dir), ".", func(path string, _ fs.DirEntry, err error) error {
		found = append(found, path)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return sorted(found)
}

func TestMigrateBlocksOnUnprovenItemsUntilToldWhatToDo(t *testing.T) {
	t.Parallel()
	dir := legacyData(t, func(entry legacytest.Fields) {
		entry["is_complete"], entry["state"] = false, ""
	})

	out, err := runMigrate(t, dir)
	if _, blocked := errors.AsType[*migrate.BlockedError](err); !blocked {
		t.Fatalf("error = %v, want a blocked migration\n%s", err, out)
	}
	if !strings.Contains(out, "Blocking: 1") {
		t.Fatalf("the report was not printed with the error: %s", out)
	}
	if out, err = runMigrate(t, dir, "--unproven=migrate"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	migrated(t, dir)
}

func TestMigrateRefusesUnknownArguments(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, args := range [][]string{{"now"}, {"--unproven=perhaps"}, {"--dry-run", "--verify"}} {
		if _, err := runMigrate(t, dir, args...); err == nil {
			t.Errorf("migrate %v succeeded", args)
		}
	}
	if out, err := runMigrate(t, dir, "--help"); err != nil || !strings.Contains(out, "-unproven") {
		t.Errorf("help = %v\n%s", err, out)
	}
}

func TestServerRefusesToStartOnAnUnmigratedLibrary(t *testing.T) {
	t.Parallel()
	dir := legacyData(t, nil)
	run := func() error {
		cfg, err := config.Load(dir, config.MapEnv(nil))
		if err != nil {
			t.Fatal(err)
		}
		cfg.BindAddress, cfg.Port = "127.0.0.1", "0"
		sup := supervisor{
			load:          func() (*config.Config, error) { return cfg, nil },
			logs:          func(*config.Config) *logger.Factory { return logger.Discard() },
			drainDeadline: waitFor,
			build: func(gen *generation, cfg *config.Config, logs *logger.Factory) (func(), error) {
				cleanup, buildErr := buildServices(gen, cfg, logs)
				if buildErr == nil {
					buildErr = errServed
				}
				return cleanup, buildErr
			},
		}
		return sup.run(t.Context())
	}
	if err := run(); !errors.Is(err, service.ErrNotMigrated) {
		t.Fatalf("start = %v, want it refused until the library is migrated", err)
	}
	if out, err := runMigrate(t, dir); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if err := run(); !errors.Is(err, errServed) {
		t.Fatalf("start after the migration = %v", err)
	}
}

var errServed = errors.New("served")

func TestMigratedItemIsListedByTheService(t *testing.T) {
	t.Parallel()
	dir := legacyData(t, nil)
	if out, err := runMigrate(t, dir); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	cfg, err := config.Load(dir, config.MapEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	svc := servicetest.On(t, config.NewStore(cfg))
	if _, found := svc.FindItem("Example.Release"); !found {
		t.Fatal("the library does not list the migrated release")
	}
}
