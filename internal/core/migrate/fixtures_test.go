package migrate_test

import (
	"crypto/sha256"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sirrobot01/appendstore"

	"github.com/sirrobot01/decypharr/internal/core/migrate"
	"github.com/sirrobot01/decypharr/internal/core/migrate/legacytest"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
	"github.com/sirrobot01/decypharr/internal/kvstore"
)

const (
	mountRoot = "/mnt/decypharr"
	movieHash = "aabbccddeeff00112233445566778899aabbccdd"
	nzbID     = "99887766554433221100ffeeddccbbaa99887766"
	account   = "main"
	created   = int64(1_700_000_000)
	updated   = int64(1_700_000_500)
)

type fields = legacytest.Fields

type placements = map[string]fields

func file(name, id string, size int64) fields {
	return fields{"name": name, "id": id, "size": size, "info_hash": movieHash, "added_on_unix": created}
}

func placement(name, torrentID, status string, downloadedAt int64, files ...string) fields {
	held := placements{}
	for _, f := range files {
		held[f] = fields{"id": "id-" + f, "link": "https://" + name + "/" + f, "path": "Movie/" + f}
	}
	out := fields{"provider": name, "id": torrentID, "status": status, "files": held, "progress": 1.0}
	if downloadedAt != 0 {
		out["has_downloaded_at"], out["downloaded_at_unix"] = true, downloadedAt
	}
	return out
}

func torrent(hash string, override fields) fields {
	out := fields{
		"protocol": "torrent", "info_hash": hash, "name": "Movie.2023", "category": "radarr",
		"state": "pausedUP", "status": "downloaded", "is_complete": true,
		"created_at_unix": created, "updated_at_unix": updated, "added_on_unix": created,
		"active_provider": "realdebrid",
		"files":           placements{"Movie.mkv": file("Movie.mkv", "0123456789abcdef", 100)},
	}
	maps.Copy(out, override)
	if _, given := out["providers"]; !given {
		held, _ := out["files"].(placements)
		out["providers"] = placements{"realdebrid": placement(
			"realdebrid", "RD1", "downloaded", created, slices.Sorted(maps.Keys(held))...)}
	}
	return out
}

func usenet(id string, override fields) fields {
	out := fields{
		"protocol": "nzb", "info_hash": id, "name": "Book", "category": "books",
		"state": "pausedUP", "status": "downloaded", "is_complete": true,
		"created_at_unix": created, "updated_at_unix": created, "active_provider": "usenet",
		"providers": placements{"usenet": placement("usenet", id, "downloaded", created, "Book.epub")},
		"files":     placements{"Book.epub": file("Book.epub", "fedcba9876543210", 42)},
	}
	maps.Copy(out, override)
	return out
}

func record(entry fields) legacytest.Record {
	hash, _ := entry["info_hash"].(string)
	name, _ := entry["name"].(string)
	return legacytest.Record{Key: hash, Folder: name, Entry: entry}
}

func options(t *testing.T, library ...legacytest.Record) migrate.Options {
	t.Helper()
	root := t.TempDir()
	from := filepath.Join(root, "db")
	if err := os.Mkdir(from, 0o700); err != nil {
		t.Fatal(err)
	}
	legacytest.Write(t, from, legacytest.Library, library...)
	for _, held := range library {
		if held.Entry["protocol"] == "nzb" {
			manifest(t, filepath.Join(root, "usenet", "meta"), held.Key, manifestFiles(held.Entry)...)
		}
	}
	return migrate.Options{
		FromDir: from, ToDB: filepath.Join(t.TempDir(), "decypharr.db"),
		MountRoot: mountRoot, DefaultAccountID: account,
	}
}

func manifestFiles(entry fields) []meta.File {
	held, _ := entry["files"].(placements)
	var files []meta.File
	for _, key := range slices.Sorted(maps.Keys(held)) {
		f := held[key]
		name, _ := f["name"].(string)
		if name == "" {
			name = key
		}
		size, _ := f["size"].(int64)
		deleted, _ := f["deleted"].(bool)
		if deleted {
			continue
		}
		files = append(files, meta.File{
			Name: name, Size: size, Type: meta.TypeMedia,
			Segments: []meta.Segment{{Number: 1, MessageID: "seg-1@test", Bytes: max(size, 1)}},
		})
	}
	return files
}

func manifest(t *testing.T, dir, id string, files ...meta.File) {
	t.Helper()
	manifests, err := meta.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		files = []meta.File{{
			Name: "Book.epub", Size: 42, Type: meta.TypeMedia,
			Segments: []meta.Segment{{Number: 1, MessageID: "seg-1@test", Bytes: 42}},
		}}
	}
	err = errors.Join(manifests.Write(meta.Manifest{ID: id, Name: "Book", Files: files}), manifests.Close())
	if err != nil {
		t.Fatal(err)
	}
}

func run(t *testing.T, opts migrate.Options) migrate.Report {
	t.Helper()
	report, err := migrate.Run(t.Context(), opts)
	if err != nil {
		t.Fatalf("%v\n%s", err, report.Format())
	}
	return report
}

func blocked(t *testing.T, opts migrate.Options, parts ...string) migrate.Report {
	t.Helper()
	report, err := migrate.Run(t.Context(), opts)
	if _, is := errors.AsType[*migrate.BlockedError](err); !is {
		t.Fatalf("not blocked: %v\n%s", err, report.Format())
	}
	text := report.Format()
	for _, part := range parts {
		if !slices.ContainsFunc(report.Blocked, func(w migrate.Warning) bool {
			return strings.Contains(w.ID+" "+w.Reason, part)
		}) {
			t.Errorf("no blocker mentions %q:\n%s", part, text)
		}
	}
	if report.Verified {
		t.Errorf("a blocked run claims to be verified:\n%s", text)
	}
	absent(t, opts.ToDB)
	return report
}

func open(t *testing.T, path string) *store.Store {
	t.Helper()
	db, err := store.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := db.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	return db
}

func item(t *testing.T, db *store.Store, id string) store.LibraryItemSnapshot {
	t.Helper()
	found, ok, err := db.GetLibraryItem(t.Context(), id)
	if err != nil || !ok {
		t.Fatalf("library item %s: found %t, %v", id, ok, err)
	}
	return found
}

func filesOf(snapshot store.LibraryItemSnapshot) []store.LibraryFile {
	var out []store.LibraryFile
	for _, f := range snapshot.Files {
		out = append(out, f.LibraryFile)
	}
	return out
}

func skipped(report migrate.Report) map[string]string {
	out := map[string]string{}
	for _, skip := range report.Skipped {
		out[skip.ID] = skip.Reason
	}
	return out
}

func warned(report migrate.Report, part string) bool {
	return slices.ContainsFunc(report.Warnings, func(w migrate.Warning) bool {
		return strings.Contains(w.Reason, part)
	})
}

func absent(t *testing.T, path string) {
	t.Helper()
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s exists: %v", path+suffix, err)
		}
	}
	noStaging(t, path)
}

func noStaging(t *testing.T, path string) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".decypharr-migrate-*"))
	if err != nil || len(left) != 0 {
		t.Errorf("staging left behind: %v, %v", left, err)
	}
}

type stamp struct {
	sum     [sha256.Size]byte
	mode    fs.FileMode
	changed time.Time
}

func stamps(t *testing.T, dir string) map[string]stamp {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]stamp{}
	for _, entry := range entries {
		info, infoErr := entry.Info()
		if infoErr != nil {
			t.Fatal(infoErr)
		}
		data, readErr := os.ReadFile(filepath.Join(dir, entry.Name()))
		if readErr != nil {
			t.Fatal(readErr)
		}
		out[entry.Name()] = stamp{sha256.Sum256(data), info.Mode(), info.ModTime()}
	}
	return out
}

func writeRaw(t *testing.T, path, key string, value []byte) {
	t.Helper()
	db, err := kvstore.Open(path, appendstore.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err = errors.Join(db.Put(key, value, nil), db.Close()); err != nil {
		t.Fatal(err)
	}
}
