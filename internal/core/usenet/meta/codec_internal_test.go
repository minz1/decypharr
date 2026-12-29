package meta

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func sample(id string) Manifest {
	return Manifest{
		ID: id, Name: "Synthetic Release", Title: "Synthetic Title", Password: "secret", TotalSize: 30,
		DatePosted: time.Unix(1700000000, 0).UTC(), Groups: []string{"alt.synthetic"},
		Files: []File{
			{
				Name: "Synthetic Release.mkv", Size: 20, Groups: []string{"alt.synthetic"}, Type: TypeMedia,
				Segments: []Segment{
					{
						Number: 1, MessageID: "one@synthetic", Bytes: 10, EndOffset: 9, Group: "alt.synthetic",
					},
					{
						Number: 2, MessageID: "a&amp;b@synthetic", Bytes: 10, StartOffset: 10, EndOffset: 19,
						Group: "alt.synthetic",
					},
				},
			},
			{
				Name: "inner.mkv", InternalPath: "dir/inner.mkv", Size: 10, StartOffset: 3, Type: TypeRAR,
				Password: "secret", Deleted: true, Stored: true, SegmentSize: 16, Encrypted: true,
				EncryptionKey: []byte("0123456789abcdef"), EncryptionIV: []byte("fedcba9876543210"),
				Segments: []Segment{{
					Number: 3, MessageID: "three@synthetic", Bytes: 16, EndOffset: 15, Group: "alt.other",
					SegmentDataStart: 7,
				}},
			},
		},
	}
}

func openStore(tb testing.TB, dir string) *Store {
	tb.Helper()
	store, err := Open(dir)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		if closeErr := store.Close(); closeErr != nil {
			tb.Error(closeErr)
		}
	})
	return store
}

func TestReadDecodesWhatTheLegacyCodecWrote(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join("testdata", "legacy-v2.meta"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err = os.WriteFile(filepath.Join(dir, "legacy.meta"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := openStore(t, dir).Read("legacy")
	if err != nil {
		t.Fatal(err)
	}
	if want := sample("legacy"); !reflect.DeepEqual(got, want) {
		t.Fatalf("legacy manifest decoded as\n%+v\nwant\n%+v", got, want)
	}
}

func TestWriteReadExistsDelete(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "meta")
	store := openStore(t, dir)
	want := sample("release")
	if err := store.Write(want); err != nil {
		t.Fatal(err)
	}
	got, err := store.Read("release")
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("read back %+v, %v; want %+v", got, err, want)
	}
	if exists, existsErr := store.Exists("release"); !exists || existsErr != nil {
		t.Fatalf("Exists = %v, %v", exists, existsErr)
	}
	info, err := os.Stat(filepath.Join(dir, "release.meta"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("manifest mode = %v, %v; want 0600 for its passwords and keys", info.Mode(), err)
	}
	for range 2 {
		if err = store.Delete("release"); err != nil {
			t.Fatal(err)
		}
	}
	if exists, existsErr := store.Exists("release"); exists || existsErr != nil {
		t.Fatalf("Exists after Delete = %v, %v", exists, existsErr)
	}
	_, err = store.Read("release")
	if _, missing := errors.AsType[*NotFoundError](err); !missing {
		t.Fatalf("Read after Delete = %v, want not found", err)
	}
}

func TestWriteReplacesAndLeavesNoTemporary(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := openStore(t, dir)
	first, second := sample("release"), sample("release")
	second.Name = "Replaced"
	for _, manifest := range []Manifest{first, second} {
		if err := store.Write(manifest); err != nil {
			t.Fatal(err)
		}
	}
	got, err := store.Read("release")
	if err != nil || got.Name != "Replaced" {
		t.Fatalf("read %q, %v", got.Name, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("directory holds %v, %v; want the one manifest", entries, err)
	}
}

func TestWriteThatCannotBeRenamedLeavesNothing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := openStore(t, dir)
	if err := os.MkdirAll(filepath.Join(dir, "release.meta", "occupied"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(sample("release")); err == nil {
		t.Fatal("wrote over a directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("directory holds %v, %v; want no temporary left", entries, err)
	}
}

func TestReadRefusesCorruptFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := openStore(t, dir)
	if err := store.Write(sample("good")); err != nil {
		t.Fatal(err)
	}
	good, err := os.ReadFile(filepath.Join(dir, "good.meta"))
	if err != nil {
		t.Fatal(err)
	}
	broken := map[string][]byte{
		"empty":     {},
		"protobuf":  []byte("\x0a\x03abc"),
		"truncated": good[:len(good)/2],
		"headonly":  good[:1],
		"garbage":   append([]byte{codecMagicV2, 4}, "junkjunk"...),
		"renamed":   good,
	}
	for id, data := range broken {
		if err = os.WriteFile(filepath.Join(dir, id+".meta"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		_, readErr := store.Read(id)
		if _, corrupt := errors.AsType[*CorruptError](readErr); !corrupt {
			t.Errorf("%s: Read = %v, want corrupt", id, readErr)
		}
	}
}

func encoded(tb testing.TB, c codec, manifest Manifest) []byte {
	tb.Helper()
	data, err := c.encode(manifest)
	if err != nil {
		tb.Fatal(err)
	}
	return data
}

func FuzzDecode(f *testing.F) {
	fuzzed, err := newCodec()
	if err != nil {
		f.Fatal(err)
	}
	f.Add(encoded(f, fuzzed, sample("seed")))
	f.Add([]byte{codecMagicV2, 0, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		manifest, decodeErr := fuzzed.decode(data)
		if decodeErr != nil {
			return
		}
		again, encodeErr := fuzzed.decode(encoded(t, fuzzed, manifest))
		if encodeErr != nil {
			t.Fatalf("a decoded manifest does not encode again: %v", encodeErr)
		}
		if again.ID != manifest.ID || len(again.Files) != len(manifest.Files) {
			t.Fatalf("round trip changed %+v into %+v", manifest, again)
		}
	})
}

func TestUnsafeIDsAreRefused(t *testing.T) {
	t.Parallel()
	store := openStore(t, t.TempDir())
	for _, id := range []string{"", "../escape", "a/b"} {
		if err := store.Write(sample(id)); err == nil {
			t.Errorf("Write(%q) accepted", id)
		}
		if _, err := store.Read(id); err == nil {
			t.Errorf("Read(%q) accepted", id)
		}
		if _, err := store.Exists(id); err == nil {
			t.Errorf("Exists(%q) accepted", id)
		}
		if err := store.Delete(id); err == nil {
			t.Errorf("Delete(%q) accepted", id)
		}
	}
}

func TestAMissingDirectoryIsNotAMissingManifest(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "meta")
	store := openStore(t, dir)
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	_, err := store.Read("release")
	if _, missing := errors.AsType[*NotFoundError](err); err == nil || missing {
		t.Fatalf("Read without a directory = %v, want an unavailable directory", err)
	}
	if exists, existsErr := store.Exists("release"); exists || existsErr == nil {
		t.Fatalf("Exists without a directory = %v, %v", exists, existsErr)
	}
}
