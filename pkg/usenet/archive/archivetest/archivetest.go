package archivetest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sirrobot01/decypharr/internal/crypto"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

var ErrRead = errors.New("connection reset")

type Lister func(r io.ReaderAt, vols []archive.Volume, password string) ([]archive.Entry, error)

type Set struct {
	Data []byte
	Vols []archive.Volume
}

func Load(tb testing.TB, dir string) Set {
	tb.Helper()
	files, err := os.ReadDir(dir)
	if err != nil {
		tb.Fatal(err)
	}
	names := make([]string, 0, len(files))
	for _, file := range files {
		names = append(names, file.Name())
	}
	if i := slices.IndexFunc(names, func(n string) bool { return filepath.Ext(n) == ".rar" }); i > 0 {
		names = slices.Concat(names[i:i+1], names[:i], names[i+1:])
	}
	var set Set
	for _, name := range names {
		set = set.With(name, ReadFile(tb, filepath.Join(dir, name)))
	}
	return set
}

func ReadFile(tb testing.TB, path string) []byte {
	tb.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		tb.Fatal(err)
	}
	return data
}

func Single(name string, data []byte) Set {
	return Set{}.With(name, data)
}

func (s Set) With(name string, data []byte) Set {
	return Set{
		Data: slices.Concat(s.Data, data),
		Vols: append(slices.Clip(s.Vols), archive.Volume{Name: name, Size: int64(len(data))}),
	}
}

func (s Set) Reader() *bytes.Reader { return bytes.NewReader(s.Data) }

func (s Set) Patched(at int, b ...byte) Set {
	data := bytes.Clone(s.Data)
	copy(data[at:], b)
	return Set{Data: data, Vols: s.Vols}
}

func (s Set) Behind(stub []byte) Set {
	vols := slices.Clone(s.Vols)
	vols[0].Size += int64(len(stub))
	return Set{Data: slices.Concat(stub, s.Data), Vols: vols}
}

func Content(tb testing.TB, data []byte, e archive.Entry) string {
	tb.Helper()
	if !e.Streamable() {
		return ""
	}
	var b []byte
	for _, r := range e.Ranges {
		b = append(b, data[r.Offset:r.Offset+r.Length]...)
	}
	if e.AES != nil {
		if err := crypto.DecryptBlock(b, e.AES.Key, e.AES.IV); err != nil {
			tb.Fatalf("%s: decrypt %d bytes: %v", e.Path, len(b), err)
		}
	}
	if int64(len(b)) < e.Size {
		tb.Fatalf("%s: ranges hold %d bytes, size is %d", e.Path, len(b), e.Size)
	}
	return Sum(b[:e.Size])
}

func Contents(tb testing.TB, data []byte, entries []archive.Entry) map[string]string {
	tb.Helper()
	out := map[string]string{}
	for _, e := range entries {
		out[e.Path] = Content(tb, data, e)
	}
	return out
}

func Sum(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

type failingReader struct {
	r     io.ReaderAt
	reads atomic.Int64
	fail  int64
	err   error
}

func (f *failingReader) ReadAt(p []byte, off int64) (int, error) {
	if f.reads.Add(1) == f.fail {
		return 0, f.err
	}
	return f.r.ReadAt(p, off)
}

func CheckFailedReadsStayRaw(t *testing.T, list Lister, set Set, password string) {
	t.Helper()
	counter := &failingReader{r: set.Reader()}
	_, _ = list(counter, set.Vols, password)
	total := counter.reads.Load()
	if total == 0 {
		t.Fatal("the archive was never read")
	}
	for fail := range total {
		for _, cause := range []error{ErrRead, io.EOF} {
			checkFailedRead(t, list, set, password, &failingReader{r: set.Reader(), fail: fail + 1, err: cause})
		}
	}
}

func checkFailedRead(t *testing.T, list Lister, set Set, password string, r *failingReader) {
	t.Helper()
	entries, err := list(r, set.Vols, password)
	want := r.err
	if errors.Is(want, io.EOF) {
		want = io.ErrUnexpectedEOF
	}
	if !errors.Is(err, want) || archive.FaultOf(err) != archive.FaultNone {
		t.Errorf("read %d fails with %v: entries = %d, err = %v (fault %d), want the raw read error",
			r.fail, r.err, len(entries), err, archive.FaultOf(err))
	}
}

func IsEncryptedDir(dir string) bool {
	return strings.HasSuffix(dir, "-aes") || strings.Contains(dir, "-hp") || strings.HasSuffix(dir, "-crypt")
}
