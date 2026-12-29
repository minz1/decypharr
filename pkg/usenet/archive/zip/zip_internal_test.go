package zip

import (
	stdzip "archive/zip"
	"bytes"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive/archivetest"
)

const (
	movieHash = "27837fdd58b4822b55580af0f50d7f291847bb5d32bd820426beef666c3035e0"
	smallHash = "aecd15affacb304fc748f7d51af648bde5e429778b7a3a5e9a63680d1f6ef213"
	nfoHash   = "7cc72d7ea57d4d9f9512071a8cfb742f27eccfff12a6fe2666d90a0a9a0b05c9"
)

func load(tb testing.TB, dir string) archivetest.Set {
	tb.Helper()
	return archivetest.Load(tb, filepath.Join("..", "testdata", dir))
}

func TestList(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		dir  string
		want map[string]string
	}{
		{"zip-stored", map[string]string{"small.mkv": smallHash, "movie.nfo": nfoHash}},
		{"zip-split", map[string]string{"movie.mkv": movieHash}},
		{"zip-crypt", map[string]string{"small.mkv": ""}},
		{"zip-deflate", map[string]string{"movie.nfo": ""}},
	} {
		t.Run(tt.dir, func(t *testing.T) {
			t.Parallel()
			set := load(t, tt.dir)
			entries, err := List(set.Reader(), set.Vols, "")
			if err != nil {
				t.Fatal(err)
			}
			if got := archivetest.Contents(t, set.Data, entries); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("entries = %v, want %v", got, tt.want)
			}
			for _, e := range entries {
				if e.Encrypted != archivetest.IsEncryptedDir(tt.dir) || e.Stored != (tt.dir != "zip-deflate") {
					t.Errorf("%s: Encrypted = %v, Stored = %v", e.Path, e.Encrypted, e.Stored)
				}
			}
			archivetest.CheckFailedReadsStayRaw(t, List, set, "")
		})
	}
}

func content(i, padding int) []byte {
	return append([]byte{byte(i), byte(i >> 8)}, make([]byte, padding)...)
}

func build(tb testing.TB, files, padding int) archivetest.Set {
	tb.Helper()
	var buf bytes.Buffer
	w := stdzip.NewWriter(&buf)
	for i := range files {
		f, err := w.CreateHeader(&stdzip.FileHeader{Name: fmt.Sprintf("dir/%05d.mkv", i), Method: stdzip.Store})
		if err != nil {
			tb.Fatal(err)
		}
		if _, err = f.Write(content(i, padding)); err != nil {
			tb.Fatal(err)
		}
	}
	if _, err := w.Create("dir/"); err != nil {
		tb.Fatal(err)
	}
	if err := w.SetComment("comment with a false PK\x05\x06 signature"); err != nil {
		tb.Fatal(err)
	}
	if err := w.Close(); err != nil {
		tb.Fatal(err)
	}
	return archivetest.Single("a.zip", buf.Bytes())
}

func TestListCentralDirectoryLargerThanTail(t *testing.T) {
	t.Parallel()
	const files = 70000
	set := build(t, files, 0)
	entries, err := List(set.Reader(), set.Vols, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != files {
		t.Fatalf("got %d entries, want %d", len(entries), files)
	}
	for i, e := range entries {
		want := archivetest.Sum(content(i, 0))
		if e.Path != fmt.Sprintf("dir/%05d.mkv", i) || archivetest.Content(t, set.Data, e) != want {
			t.Fatalf("entry %d = %+v", i, e)
		}
	}
}

func TestListFailedReadBeyondTailStaysRaw(t *testing.T) {
	t.Parallel()
	const files = 5
	large := build(t, files, 30_000)
	archivetest.CheckFailedReadsStayRaw(t, List, large, "")
	comment := make([]byte, 0xffff)
	record := bytes.Index(large.Data, []byte("PK\x05\x06"))
	wide := make([]byte, lenEnd64+lenEnd64Locator)
	end := large.Data[record : record+lenEnd]
	binary.LittleEndian.PutUint32(wide, sigEnd64)
	binary.LittleEndian.PutUint64(wide[end64CountAt:], uint64(binary.LittleEndian.Uint16(end[endCountAt:])))
	binary.LittleEndian.PutUint64(wide[end64SizeAt:], uint64(binary.LittleEndian.Uint32(end[endSizeAt:])))
	binary.LittleEndian.PutUint64(wide[end64OffsetAt:], uint64(binary.LittleEndian.Uint32(end[endOffsetAt:])))
	binary.LittleEndian.PutUint32(wide[lenEnd64:], sigEnd64Locator)
	binary.LittleEndian.PutUint64(wide[lenEnd64+locatorOffsetAt:], 1)
	tail := bytes.Clone(end)
	binary.LittleEndian.PutUint16(tail[endCommentAt:], uint16(len(comment)))
	set := archivetest.Single("a.zip", bytes.Join([][]byte{large.Data[:record], wide, tail, comment}, nil))
	entries, err := List(set.Reader(), set.Vols, "")
	if err != nil || len(entries) != files {
		t.Fatalf("got %d entries, err = %v", len(entries), err)
	}
	archivetest.CheckFailedReadsStayRaw(t, List, set, "")
}

func TestListFaults(t *testing.T) {
	t.Parallel()
	stored := load(t, "zip-stored")
	central := bytes.Index(stored.Data, []byte("PK\x01\x02"))
	junk := func(set archivetest.Set) archivetest.Set {
		return archivetest.Single("a.zip", append(bytes.Clone(set.Data), "trailing"...))
	}
	for _, tt := range []struct {
		name string
		set  archivetest.Set
		want archive.Fault
	}{
		{"local header", stored.Patched(0, 'X'), archive.FaultBroken},
		{"central directory entry", stored.Patched(central, 'X'), archive.FaultBroken},
		{"split local header", load(t, "zip-split").Patched(4, 'X'), archive.FaultBroken},
		{"local header, end record guessed", junk(stored.Patched(0, 'X')), archive.FaultFormat},
		{"central entry, end record guessed", junk(stored.Patched(central, 'X')), archive.FaultFormat},
		{"local header, offsets moved", stored.Patched(0, 'X').Behind(make([]byte, 9)), archive.FaultFormat},
		{"missing start", archivetest.Single("a.zip", stored.Data[100:]), archive.FaultFormat},
		{"not a zip", load(t, "media"), archive.FaultFormat},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := List(tt.set.Reader(), tt.set.Vols, "")
			if err == nil || archive.FaultOf(err) != tt.want {
				t.Fatalf("err = %v (fault %d), want fault %d", err, archive.FaultOf(err), tt.want)
			}
		})
	}
}

func TestListBehindSelfExtractingStub(t *testing.T) {
	t.Parallel()
	set := load(t, "zip-stored").Behind(bytes.Repeat([]byte("MZ stub "), 9000))
	entries, err := List(set.Reader(), set.Vols, "")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"small.mkv": smallHash, "movie.nfo": nfoHash}
	if got := archivetest.Contents(t, set.Data, entries); !reflect.DeepEqual(got, want) {
		t.Fatalf("entries = %v, want %v", got, want)
	}
}

func FuzzList(f *testing.F) {
	for _, dir := range []string{"zip-stored", "zip-crypt", "zip-deflate"} {
		f.Add(load(f, dir).Data)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		entries, err := List(bytes.NewReader(b), []archive.Volume{{Name: "f.zip", Size: int64(len(b))}}, "")
		if err != nil {
			return
		}
		for _, e := range entries {
			for _, r := range e.Ranges {
				if r.Offset < 0 || r.Length < 0 || r.Offset+r.Length > int64(len(b)) {
					t.Fatalf("range %+v outside %d bytes", r, len(b))
				}
			}
		}
	})
}
