package sevenzip

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"hash/crc32"
	"io"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"unicode/utf16"

	"github.com/ulikunitz/xz/lzma"

	"github.com/sirrobot01/decypharr/internal/crypto"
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

func loadFile(tb testing.TB, name string) archivetest.Set {
	tb.Helper()
	return archivetest.Single(name, archivetest.ReadFile(tb, filepath.Join("..", "testdata", name)))
}

func num(h []byte, v int) []byte {
	switch {
	case v < 0x80:
		return append(h, byte(v))
	case v < 0x4000:
		return append(h, 0x80|byte(v>>8), byte(v))
	}
	return append(h, 0xc0|byte(v>>16), byte(v), byte(v>>8))
}

func sealed(pack, header []byte) []byte {
	start := append([]byte(magic), make([]byte, startHeaderSize-len(magic))...)
	binary.LittleEndian.PutUint64(start[headerPosAt:], uint64(len(pack)))
	binary.LittleEndian.PutUint64(start[headerSizeAt:], uint64(len(header)))
	binary.LittleEndian.PutUint32(start[headerCRCAt:], crc32.ChecksumIEEE(header))
	binary.LittleEndian.PutUint32(start[startCRCAt:], crc32.ChecksumIEEE(start[headerPosAt:]))
	return slices.Concat(start, pack, header)
}

func solidFiles() ([]string, []int, map[string][]byte, []byte) {
	rng := rand.New(rand.NewChaCha8([32]byte{1}))
	names, sizes := []string{"a.bin", "b.bin", "c.bin"}, []int{4096, 1000, 777}
	files := map[string][]byte{}
	var plain []byte
	for i, name := range names {
		b := make([]byte, sizes[i])
		for j := range b {
			b[j] = byte(rng.Uint32())
		}
		files[name] = b
		plain = append(plain, b...)
	}
	return names, sizes, files, plain
}

func encryptFolder(tb testing.TB, password string, plain []byte) ([]byte, []byte) {
	tb.Helper()
	const cycles = 4
	iv := bytes.Repeat([]byte{7}, aes.BlockSize)
	props := append([]byte{0x40 | cycles, 0x0f}, iv...)
	pack := make([]byte, (len(plain)+aes.BlockSize-1)/aes.BlockSize*aes.BlockSize)
	copy(pack, plain)
	block, err := aes.NewCipher(crypto.SevenZipKey(password, nil, 1<<cycles))
	if err != nil {
		tb.Fatal(err)
	}
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(pack, pack)
	folder := append([]byte{2, 1, methodCopy, 0x24, 0x06, 0xf1, 0x07, 0x01, byte(len(props))}, props...)
	return pack, append(folder, 0, 1)
}

func solid(tb testing.TB, password string, lzma2 bool) (archivetest.Set, map[string]string) {
	tb.Helper()
	names, sizes, files, plain := solidFiles()
	pack, folder := plain, []byte{1, 1, methodCopy}
	unpackSizes := num(nil, len(plain))
	if password != "" {
		pack, folder = encryptFolder(tb, password, plain)
		unpackSizes = num(unpackSizes, len(plain))
	}
	h := num([]byte{idHeader, idMainStreamsInfo, idPackInfo, 0, 1, idSize}, len(pack))
	h = slices.Concat(h, []byte{idEnd, idUnpackInfo, idFolder, 1, 0}, folder, []byte{idCodersUnpackSize}, unpackSizes)
	h = append(h, idEnd, idSubStreamsInfo, idNumUnpackStream, 3, idSize)
	h = num(num(h, sizes[0]), sizes[1])
	h = append(h, idEnd, idEnd, idFilesInfo, 3, idName)
	nameData := []byte{0}
	for _, name := range names {
		for _, c := range utf16.Encode([]rune(name)) {
			nameData = binary.LittleEndian.AppendUint16(nameData, c)
		}
		nameData = append(nameData, 0, 0)
	}
	h = append(num(h, len(nameData)), nameData...)
	h = append(h, idEnd, idEnd)
	if lzma2 {
		pack, h = encodeHeader(tb, pack, h)
	}
	want := map[string]string{}
	for name, b := range files {
		want[name] = archivetest.Sum(b)
	}
	return archivetest.Single("solid.7z", sealed(pack, h)), want
}

func encodeHeader(tb testing.TB, pack, h []byte) ([]byte, []byte) {
	tb.Helper()
	var packed bytes.Buffer
	w, err := lzma.Writer2Config{DictCap: lzma.MinDictCap}.NewWriter2(&packed)
	if err != nil {
		tb.Fatal(err)
	}
	if _, err = w.Write(h); err != nil {
		tb.Fatal(err)
	}
	if err = w.Close(); err != nil {
		tb.Fatal(err)
	}
	enc := num([]byte{idEncodedHeader, idPackInfo}, len(pack))
	enc = num(append(enc, 1, idSize), packed.Len())
	enc = append(enc, idEnd, idUnpackInfo, idFolder, 1, 0, 1, 0x21, methodLZMA2, 1, 0, idCodersUnpackSize)
	enc = num(enc, len(h))
	enc = binary.LittleEndian.AppendUint32(append(enc, idCRC, 1), crc32.ChecksumIEEE(h))
	return slices.Concat(pack, packed.Bytes()), append(enc, idEnd, idEnd)
}

type counter struct {
	io.ReaderAt

	mu     sync.Mutex
	blocks map[int64]bool
}

func (c *counter) ReadAt(p []byte, off int64) (int, error) {
	c.mu.Lock()
	for b := off >> 16; b <= (off+int64(len(p))-1)>>16; b++ {
		c.blocks[b] = true
	}
	c.mu.Unlock()
	return c.ReaderAt.ReadAt(p, off)
}

type listCase struct {
	name, password string
	set            archivetest.Set
	want           map[string]string
}

func listCases(t *testing.T) []listCase {
	t.Helper()
	rarWant := map[string]string{}
	volumes := load(t, "rar5-multi")
	starts, _, err := archive.Starts(volumes.Vols)
	if err != nil {
		t.Fatal(err)
	}
	for i, v := range volumes.Vols {
		rarWant[v.Name] = archivetest.Sum(volumes.Data[starts[i] : starts[i]+v.Size])
	}
	copied := loadFile(t, "copy.7z")
	copiedEntries, err := List(copied.Reader(), copied.Vols, "")
	if err != nil {
		t.Fatal(err)
	}
	solidSet, solidWant := solid(t, "", false)
	packedSet, packedWant := solid(t, "", true)
	lockedSet, lockedWant := solid(t, "pw", false)
	lockedWant["c.bin"] = ""
	movie := map[string]string{"movie.mkv": movieHash}
	return []listCase{
		{"single", "", load(t, "7z-single"), map[string]string{"small.mkv": smallHash}},
		{"multi", "", load(t, "7z-multi"), movie},
		{"aes", "secret", load(t, "7z-aes"), map[string]string{"movie.mkv": movieHash, "movie.nfo": nfoHash}},
		{"solid", "", load(t, "7z-solid"), map[string]string{"small.mkv": smallHash, "movie.nfo": nfoHash}},
		{"compressed", "", load(t, "7z-compressed"), map[string]string{"text.mkv": ""}},
		{"rar volumes", "", load(t, "7z-rar"), rarWant},
		{"aes folders", "password", loadFile(t, "aes7z.7z"), archivetest.Contents(t, copied.Data, copiedEntries)},
		{"crafted solid", "", solidSet, solidWant},
		{"crafted lzma2 header", "", packedSet, packedWant},
		{"crafted solid aes", "pw", lockedSet, lockedWant},
	}
}

func TestList(t *testing.T) {
	t.Parallel()
	for _, tt := range listCases(t) {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := &counter{ReaderAt: tt.set.Reader(), blocks: map[int64]bool{}}
			entries, err := List(c, tt.set.Vols, tt.password)
			if err != nil {
				t.Fatal(err)
			}
			if len(c.blocks) > 3 {
				t.Errorf("read %d blocks, want at most 3", len(c.blocks))
			}
			if got := archivetest.Contents(t, tt.set.Data, entries); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("entries = %v, want %v", got, tt.want)
			}
			for _, e := range entries {
				if e.Encrypted != (tt.password != "") || e.Stored != (tt.name != "compressed") {
					t.Errorf("%s: Encrypted = %v, Stored = %v", e.Path, e.Encrypted, e.Stored)
				}
			}
		})
	}
}

func TestListFailedReadStaysRaw(t *testing.T) {
	t.Parallel()
	for _, tt := range listCases(t) {
		if tt.name == "aes folders" {
			continue
		}
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			archivetest.CheckFailedReadsStayRaw(t, List, tt.set, tt.password)
		})
	}
}

func TestListFaults(t *testing.T) {
	t.Parallel()
	single, encoded := load(t, "7z-single"), load(t, "7z-aes")
	size := len(single.Data)
	packed, _ := solid(t, "", true)
	packedHeader := int(binary.LittleEndian.Uint64(packed.Data[headerPosAt:])) + startHeaderSize
	trailing := archivetest.Single("a.7z", append(single.Patched(size-1, 0xff).Data, "trailing"...))
	for _, tt := range []struct {
		name, password string
		set            archivetest.Set
		want           archive.Fault
	}{
		{"start header checksum", "", single.Patched(startCRCAt, 0xff, 0xff), archive.FaultBroken},
		{"header checksum", "", single.Patched(size-1, 0xff), archive.FaultBroken},
		{"packed header", "", packed.Patched(packedHeader-9, 0xff, 0xff), archive.FaultBroken},
		{"header checksum, size unproven", "", trailing, archive.FaultFormat},
		{"missing end", "", archivetest.Single("a.7z", single.Data[:size-9]), archive.FaultFormat},
		{"malformed header", "", archivetest.Single("a.7z", sealed(nil, []byte{idHeader, 9})), archive.FaultFormat},
		{"no password", "", encoded, archive.FaultPassword},
		{"wrong password", "wrong", encoded, archive.FaultPassword},
		{"not a 7z", "", load(t, "zip-stored"), archive.FaultFormat},
		{"too short", "", archivetest.Single("a.7z", []byte(magic)), archive.FaultFormat},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := List(tt.set.Reader(), tt.set.Vols, tt.password)
			if err == nil || archive.FaultOf(err) != tt.want {
				t.Fatalf("err = %v (fault %d), want fault %d", err, archive.FaultOf(err), tt.want)
			}
		})
	}
}

func TestListBehindSelfExtractingStub(t *testing.T) {
	t.Parallel()
	stub := bytes.Repeat([]byte("MZ stub "+magic+" "), 5000)
	set := load(t, "7z-aes").Behind(stub)
	entries, err := List(set.Reader(), set.Vols, "secret")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"movie.mkv": movieHash, "movie.nfo": nfoHash}
	if got := archivetest.Contents(t, set.Data, entries); !reflect.DeepEqual(got, want) {
		t.Fatalf("entries = %v, want %v", got, want)
	}
	archivetest.CheckFailedReadsStayRaw(t, List, load(t, "7z-single").Behind([]byte("MZ stub")), "")
}

func TestListTruncatedOuterArchiveHidesInnerOne(t *testing.T) {
	t.Parallel()
	inner := load(t, "7z-single").Data
	outer := sealed(inner, make([]byte, 64))
	set := archivetest.Single("outer.7z", outer[:len(outer)-64])
	if entries, err := List(set.Reader(), set.Vols, ""); archive.FaultOf(err) != archive.FaultFormat {
		t.Fatalf("entries = %+v, err = %v, want the truncated outer archive refused", entries, err)
	}
}

func FuzzList(f *testing.F) {
	for _, password := range []string{"", "pw"} {
		set, _ := solid(f, password, password == "")
		f.Add(set.Data[startHeaderSize:], binary.LittleEndian.Uint16(set.Data[headerSizeAt:]))
	}
	f.Fuzz(func(_ *testing.T, body []byte, n uint16) {
		at := len(body) - min(int(n), len(body))
		set := archivetest.Single("f.7z", sealed(body[:at], body[at:]))
		_, _ = List(set.Reader(), set.Vols, "")
	})
}
