package rar

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"io"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/sirrobot01/decypharr/internal/crypto"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive/archivetest"
)

const (
	movieHash    = "27837fdd58b4822b55580af0f50d7f291847bb5d32bd820426beef666c3035e0"
	smallHash    = "aecd15affacb304fc748f7d51af648bde5e429778b7a3a5e9a63680d1f6ef213"
	nfoHash      = "7cc72d7ea57d4d9f9512071a8cfb742f27eccfff12a6fe2666d90a0a9a0b05c9"
	longPassword = "0123456789abcdefghijklmnopqrstuvwxyz"
)

func load(tb testing.TB, dir string) archivetest.Set {
	tb.Helper()
	return archivetest.Load(tb, filepath.Join("..", "testdata", dir))
}

type volumeReader struct {
	io.ReaderAt

	starts  []int64
	mu      sync.Mutex
	touched map[int]bool
}

func (r *volumeReader) ReadAt(p []byte, off int64) (int, error) {
	i, found := slices.BinarySearch(r.starts, off)
	if !found {
		i--
	}
	r.mu.Lock()
	r.touched[i] = true
	r.mu.Unlock()
	return r.ReaderAt.ReadAt(p, off)
}

func newVolumeReader(tb testing.TB, set archivetest.Set) *volumeReader {
	tb.Helper()
	starts, _, err := archive.Starts(set.Vols)
	if err != nil {
		tb.Fatal(err)
	}
	return &volumeReader{ReaderAt: set.Reader(), starts: starts, touched: map[int]bool{}}
}

func TestList(t *testing.T) {
	t.Parallel()
	movie := map[string]string{"movie.mkv": movieHash}
	for _, tt := range []struct {
		dir, password string
		want          map[string]string
		read          int
	}{
		{dir: "rar5-multi", want: movie, read: 5},
		{dir: "rar5-files", want: map[string]string{"small.mkv": smallHash, "movie.nfo": nfoHash}, read: 1},
		{dir: "rar5-aes", password: "secret", want: movie, read: 5},
		{dir: "rar5-aes", want: map[string]string{"movie.mkv": ""}, read: 5},
		{dir: "rar5-hp", password: "secret", want: movie, read: 5},
		{dir: "rar5-compressed", want: map[string]string{"text.mkv": ""}, read: 1},
		{dir: "rar4-multi", want: movie, read: 5},
		{dir: "rar4-aes", password: "secret", want: movie, read: 5},
		{dir: "rar4-aes", want: map[string]string{"movie.mkv": ""}, read: 5},
		{dir: "rar4-hp", password: "secret", want: movie, read: 5},
		{dir: "rar4-hp-long", password: longPassword, want: map[string]string{"movie.nfo": nfoHash}, read: 1},
	} {
		t.Run(tt.dir+"/"+tt.password, func(t *testing.T) {
			t.Parallel()
			set := load(t, tt.dir)
			r := newVolumeReader(t, set)
			entries, err := List(r, set.Vols, tt.password)
			if err != nil {
				t.Fatal(err)
			}
			if len(r.touched) != tt.read {
				t.Errorf("read %d of %d volumes, want %d", len(r.touched), len(set.Vols), tt.read)
			}
			if got := archivetest.Contents(t, set.Data, entries); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("entries = %v, want %v", got, tt.want)
			}
			for _, e := range entries {
				if e.Encrypted != archivetest.IsEncryptedDir(tt.dir) || e.Stored != (tt.dir != "rar5-compressed") {
					t.Errorf("%s: Encrypted = %v, Stored = %v", e.Path, e.Encrypted, e.Stored)
				}
			}
			checkFullParse(t, set, tt.password, entries)
		})
	}
}

func checkFullParse(t *testing.T, set archivetest.Set, password string, inferred []archive.Entry) {
	t.Helper()
	starts, _, err := archive.Starts(set.Vols)
	if err != nil {
		t.Fatal(err)
	}
	l := &lister{r: set.Reader(), vols: set.Vols, starts: starts, password: password}
	vs := make([]*volume, len(set.Vols))
	if err = l.parse(vs, unparsed(vs)); err != nil {
		t.Fatal(err)
	}
	full, err := merge(vs)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(inferred, full) {
		t.Errorf("inferred entries differ from a full parse:\n%+v\n%+v", inferred, full)
	}
}

func TestListShuffledVolumes(t *testing.T) {
	t.Parallel()
	set := load(t, "rar5-multi")
	starts, _, err := archive.Starts(set.Vols)
	if err != nil {
		t.Fatal(err)
	}
	var shuffled archivetest.Set
	for _, i := range rand.New(rand.NewPCG(1, 2)).Perm(len(set.Vols)) {
		v := set.Vols[i]
		shuffled = shuffled.With(v.Name, set.Data[starts[i]:starts[i]+v.Size])
	}
	entries, err := List(shuffled.Reader(), shuffled.Vols, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || archivetest.Content(t, shuffled.Data, entries[0]) != movieHash {
		t.Fatalf("entries = %+v, want the movie in volume-number order", entries)
	}
}

func TestListFaults(t *testing.T) {
	t.Parallel()
	rar5, rar4 := load(t, "rar5-files"), load(t, "rar4-multi")
	commented := slices.Concat([]byte(sig4), block4Bytes(head4Main, main4Comment, make([]byte, 6)))
	commented[len(sig4)] ^= 0xff
	trailing := archivetest.Single("a.rar", slices.Concat([]byte(sig4),
		block4Bytes(head4Main, 0, make([]byte, 6)),
		block4Bytes(head4File, flag4LongBlock, file4Bytes("movie.mkv", 4)), []byte("data"),
		bytes.Repeat([]byte{head4File}, 0x7474)))
	for _, tt := range []struct {
		name, password string
		set            archivetest.Set
		want           archive.Fault
	}{
		{"rar5 header checksum", "", rar5.Patched(len(sig5)+5, 0xff), archive.FaultBroken},
		{"rar4 header checksum", "", rar4.Patched(len(sig4)+8, 0xff), archive.FaultBroken},
		{"rar 2.x comment outside the checksum", "", archivetest.Single("a.rar", commented), archive.FaultFormat},
		{"garbage after the archive", "", trailing, archive.FaultFormat},
		{"not a rar", "", load(t, "7z-single"), archive.FaultFormat},
		{"truncated header", "", archivetest.Single("a.rar", rar5.Data[:len(sig5)+8]), archive.FaultFormat},
		{"no volumes", "", archivetest.Set{}, archive.FaultFormat},
		{"rar5 headers, no password", "", load(t, "rar5-hp"), archive.FaultPassword},
		{"rar5 headers, wrong password", "wrong", load(t, "rar5-hp"), archive.FaultPassword},
		{"rar4 headers, no password", "", load(t, "rar4-hp"), archive.FaultPassword},
		{"rar4 headers, wrong password", "wrong", load(t, "rar4-hp"), archive.FaultPassword},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := List(tt.set.Reader(), tt.set.Vols, tt.password)
			if err == nil || archive.FaultOf(err) != tt.want {
				t.Fatalf("err = %v (fault %d), want fault %d", err, archive.FaultOf(err), tt.want)
			}
			if len(tt.set.Vols) > 0 {
				archivetest.CheckFailedReadsStayRaw(t, List, tt.set, tt.password)
			}
		})
	}
}

func TestListFailedReadStaysRaw(t *testing.T) {
	t.Parallel()
	for _, dir := range []string{"rar5-multi", "rar5-aes", "rar5-hp", "rar4-multi", "rar4-hp"} {
		t.Run(dir, func(t *testing.T) {
			t.Parallel()
			set := load(t, dir)
			set.Vols = set.Vols[:4]
			archivetest.CheckFailedReadsStayRaw(t, List, set, "secret")
		})
	}
}

func TestListBehindSelfExtractingStub(t *testing.T) {
	t.Parallel()
	stub := bytes.Repeat([]byte("MZ stub Rar!\x1a\x07 "), 9000)
	for dir, damage := range map[string]int{
		"rar5-files": len(sig5) + 5, "rar4-multi": len(sig4) + 8, "rar5-multi": len(sig5) + 5,
	} {
		t.Run(dir, func(t *testing.T) {
			t.Parallel()
			plain, set := load(t, dir), load(t, dir).Behind(stub)
			want, err := List(plain.Reader(), plain.Vols, "")
			if err != nil {
				t.Fatal(err)
			}
			got, err := List(set.Reader(), set.Vols, "")
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(archivetest.Contents(t, set.Data, got), archivetest.Contents(t, plain.Data, want)) {
				t.Fatalf("entries = %+v, want the archive's own files", got)
			}
			broken := set.Patched(len(stub)+damage, 0xff)
			if _, err = List(broken.Reader(), broken.Vols, ""); archive.FaultOf(err) != archive.FaultBroken {
				t.Fatalf("err = %v, want damage behind the stub to be reported", err)
			}
		})
	}
}

func block4Bytes(kind byte, flags uint16, body []byte) []byte {
	b := make([]byte, head4Size, head4Size+len(body))
	b[type4At] = kind
	binary.LittleEndian.PutUint16(b[flags4At:], flags)
	binary.LittleEndian.PutUint16(b[size4At:], uint16(head4Size+len(body)))
	b = append(b, body...)
	binary.LittleEndian.PutUint16(b, uint16(crc32.ChecksumIEEE(b[type4At:])))
	return b
}

func file4Bytes(name string, size uint32) []byte {
	const fixed = name4At - head4Size
	body := make([]byte, fixed, fixed+len(name))
	binary.LittleEndian.PutUint32(body[data4At-head4Size:], size)
	binary.LittleEndian.PutUint32(body[unpacked4At-head4Size:], size)
	body[version4At-head4Size] = version4AES
	body[method4At-head4Size] = method4Store
	binary.LittleEndian.PutUint16(body[nameLen4At-head4Size:], uint16(len(name)))
	return append(body, name...)
}

func TestRAR4SkipsServiceHeaderData(t *testing.T) {
	t.Parallel()
	const service = 0x7a
	set := archivetest.Single("a.rar", slices.Concat([]byte(sig4),
		block4Bytes(head4Main, 0, make([]byte, 6)),
		block4Bytes(service, flag4LongBlock, file4Bytes("CMT", 16)), []byte("release comment!"),
		block4Bytes(head4File, flag4LongBlock, file4Bytes("movie.mkv", 5)), []byte("video"),
		block4Bytes(head4End, 0, nil)))
	entries, err := List(set.Reader(), set.Vols, "")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"movie.mkv": archivetest.Sum([]byte("video"))}
	if got := archivetest.Contents(t, set.Data, entries); !reflect.DeepEqual(got, want) {
		t.Fatalf("entries = %+v, want movie.mkv after the comment block", entries)
	}
}

func TestRAR4UnicodeFileHeaderName(t *testing.T) {
	t.Parallel()
	field := append([]byte("Caf?.mkv\x00"),
		0x00, 0xAA, 'C', 0, 'a', 0, 'f', 0, 0xE9, 0x00,
		0xAA, '.', 0, 'm', 0, 'k', 0, 'v', 0)
	set := archivetest.Single("a.rar", slices.Concat([]byte(sig4),
		block4Bytes(head4File, flag4LongBlock|file4Unicode, file4Bytes(string(field), 4)), []byte("data")))
	entries, err := List(set.Reader(), set.Vols, "")
	if err != nil || len(entries) != 1 || entries[0].Path != "Café.mkv" {
		t.Fatalf("entries = %+v, err = %v, want Café.mkv", entries, err)
	}
}

func file5Bytes(flags, size uint64, name string, extra []byte) []byte {
	var body []byte
	for _, v := range []uint64{head5File, flag5Extra | flag5Data, uint64(len(extra)), size, flags, size, 0, 0, 1} {
		body = binary.AppendUvarint(body, v)
	}
	body = binary.AppendUvarint(body, uint64(len(name)))
	body = slices.Concat(body, []byte(name), extra)
	sized := append(binary.AppendUvarint(nil, uint64(len(body))), body...)
	return append(binary.LittleEndian.AppendUint32(nil, crc32.ChecksumIEEE(sized)), sized...)
}

func TestRAR5DirectoryFlagNeedsAnEmptyEntry(t *testing.T) {
	t.Parallel()
	for i, tt := range []struct {
		name string
		size uint64
		want bool
	}{{"season", 0, false}, {"movie.mkv", 0, true}, {"season", 4, true}} {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			set := archivetest.Single("a.rar",
				slices.Concat([]byte(sig5), file5Bytes(file5Dir, tt.size, tt.name, nil), make([]byte, tt.size)))
			entries, err := List(set.Reader(), set.Vols, "")
			if err != nil || (len(entries) == 1) != tt.want {
				t.Fatalf("entries = %+v, err = %v, want listed = %v", entries, err, tt.want)
			}
		})
	}
}

func TestRAR5ExtraRecordBoundaries(t *testing.T) {
	t.Parallel()
	iv := bytes.Repeat([]byte{7}, 16)
	record := slices.Concat([]byte{36, extra5Crypt, 0, 0, 1}, make([]byte, 16), iv)
	withCheck := append(bytes.Clone(record), make([]byte, 12)...)
	withCheck[0], withCheck[3] = 48, 1
	badVersion, badKDF := bytes.Clone(record), bytes.Clone(record)
	badVersion[2], badKDF[4] = 1, 255
	for _, tt := range []struct {
		name             string
		extra            []byte
		encrypted, valid bool
	}{
		{"empty", nil, false, true},
		{"type only", []byte{1, 7}, false, true},
		{"multibyte unknown then encryption", append([]byte{2, 0x80, 1}, record...), true, true},
		{"encryption", record, true, true},
		{"password check", withCheck, true, true},
		{"truncated size", []byte{0x80}, false, false},
		{"oversized record", []byte{100, 1}, false, false},
		{"zero record", []byte{0}, false, false},
		{"truncated type", []byte{1, 0x80}, false, false},
		{"truncated IV", record[:len(record)-1], false, false},
		{"truncated check", withCheck[:len(withCheck)-1], false, false},
		{"unsupported version", badVersion, false, false},
		{"unbounded KDF", badKDF, false, false},
		{"duplicate encryption", append(bytes.Clone(record), record...), false, false},
		{"short record followed by data", append([]byte{4, 1, 0, 0, 1, 33, 7}, make([]byte, 32)...), false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			set := archivetest.Single("a.rar",
				slices.Concat([]byte(sig5), file5Bytes(0, 4, "movie.mkv", tt.extra), []byte("data")))
			entries, err := List(set.Reader(), set.Vols, "")
			if (err == nil) != tt.valid {
				t.Fatalf("entries = %+v, err = %v", entries, err)
			}
			if tt.valid && entries[0].Encrypted != tt.encrypted {
				t.Fatalf("encrypted = %v, want %v", entries[0].Encrypted, tt.encrypted)
			}
		})
	}
}

func FuzzList(f *testing.F) {
	for _, dir := range []string{"rar5-files", "rar5-compressed"} {
		set := load(f, dir)
		f.Add(set.Data[:min(len(set.Data), 4096)], uint8(0))
	}
	f.Fuzz(func(_ *testing.T, data []byte, split uint8) {
		n := int(split%8) + 1
		vols := make([]archive.Volume, n)
		for i := range vols {
			vols[i].Size = int64(len(data)*(i+1)/n - len(data)*i/n)
		}
		_, _ = List(bytes.NewReader(data), vols, "")
	})
}

func cryptRecord5(password string, salt []byte) []byte {
	const kdf = 4
	keys := crypto.DeriveKeys([]byte(password), salt, kdf)
	record := slices.Concat(
		[]byte{extra5Crypt, 0, crypt5PswCheck, kdf},
		salt,
		make([]byte, crypto.BlockSize),
		keys.PwCheck,
	)
	return append([]byte{byte(len(record))}, record...)
}

func TestRAR5WrongMemberPasswordKeepsTheOtherMembers(t *testing.T) {
	t.Parallel()
	record := cryptRecord5("right", bytes.Repeat([]byte{3}, salt5Size))
	set := archivetest.Single("a.rar", slices.Concat([]byte(sig5),
		file5Bytes(0, 4, "movie.mkv", nil), []byte("data"),
		file5Bytes(0, 16, "notes.txt", record), make([]byte, 16)))
	for password, want := range map[string]archive.Entry{
		"":      {Encrypted: true},
		"wrong": {Encrypted: true, Refused: true},
		"right": {Encrypted: true, Verified: true},
	} {
		entries, err := List(set.Reader(), set.Vols, password)
		if err != nil || len(entries) != 2 {
			t.Fatalf("password %q: entries = %+v, err = %v, want both members", password, entries, err)
		}
		movie, notes := entries[0], entries[1]
		if movie.Encrypted || !movie.Streamable() {
			t.Errorf("password %q: movie = %+v, want it streamable", password, movie)
		}
		if notes.Encrypted != want.Encrypted || notes.Refused != want.Refused || notes.Verified != want.Verified ||
			notes.Streamable() != want.Verified {
			t.Errorf("password %q: notes = %+v, want %+v", password, notes, want)
		}
	}
}

func TestVolumeFileCountIsBounded(t *testing.T) {
	t.Parallel()
	v := &volume{parts: make([]part, maxParts-1)}
	if err := v.add(part{}); err != nil {
		t.Fatal(err)
	}
	if err := v.add(part{}); archive.FaultOf(err) != archive.FaultFormat {
		t.Fatalf("err = %v, want the volume refused", err)
	}
}
