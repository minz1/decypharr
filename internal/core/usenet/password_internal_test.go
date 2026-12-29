package usenet

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"hash/crc32"
	"slices"
	"testing"

	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

func sealed(tb testing.TB, plain []byte) ([]byte, *archive.AES) {
	tb.Helper()
	key, iv := bytes.Repeat([]byte{7}, 32), bytes.Repeat([]byte{9}, aes.BlockSize)
	block, err := aes.NewCipher(key)
	if err != nil {
		tb.Fatal(err)
	}
	padded := make([]byte, (len(plain)+aes.BlockSize-1)/aes.BlockSize*aes.BlockSize)
	copy(padded, plain)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(padded, padded)
	return padded, &archive.AES{Key: key, IV: iv}
}

func TestPasswordTrust(t *testing.T) {
	t.Parallel()
	text := bytes.Repeat([]byte("notes "), 100)
	movie := video(2000)
	sum := func(data []byte) *uint32 {
		out := crc32.ChecksumIEEE(data)
		return &out
	}
	for name, row := range map[string]struct {
		path  string
		plain []byte
		edit  func(e *archive.Entry)
		want  keyTrust
	}{
		"a matching checksum": {"a.mkv", text, func(e *archive.Entry) { e.CRC = sum(text) }, keySettled},
		"a wrong checksum":    {"a.mkv", movie, func(e *archive.Entry) { e.CRC = sum(text) }, keyWrong},
		"a video signature":   {"a.mkv", movie, func(*archive.Entry) {}, keySettled},
		"a video without one": {"a.mkv", text, func(*archive.Entry) {}, keyWrong},
		"text proves nothing": {"a.srt", text, func(*archive.Entry) {}, keyUnproven},
		"already verified":    {"a.mkv", text, func(e *archive.Entry) { e.Verified = true }, keySettled},
		"the archive refused": {"a.mkv", movie, func(e *archive.Entry) { e.Refused = true }, keyWrong},
		"not a wanted entry":  {"a.exe", text, func(e *archive.Entry) { e.Refused = true }, keySettled},
		"not encrypted":       {"a.mkv", text, func(e *archive.Entry) { e.Encrypted = false }, keySettled},
		"cannot be decrypted": {"a.mkv", text, func(e *archive.Entry) { e.AES = nil }, keySettled},
		"a nested volume":     {"a.rar", text, func(e *archive.Entry) { e.Refused = true }, keyWrong},
		"split over two ranges": {"a.mkv", movie, func(e *archive.Entry) {
			e.Ranges = []archive.Range{{Length: 100}, {Offset: 100, Length: e.Ranges[0].Length - 100}}
		}, keySettled},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			data, key := sealed(t, row.plain)
			entry := archive.Entry{
				Path: row.path, Size: int64(len(row.plain)), Stored: true, Encrypted: true, AES: key,
				Ranges: []archive.Range{{Length: int64(len(data))}},
			}
			row.edit(&entry)
			got, err := trustOf(bytes.NewReader(data), []archive.Entry{entry}, rules())
			if err != nil || got != row.want {
				t.Fatalf("trust = %v, %v, want %v", got, err, row.want)
			}
		})
	}
}

func TestPasswordTrustReportsReadFailures(t *testing.T) {
	t.Parallel()
	data, key := sealed(t, video(64))
	entry := archive.Entry{
		Path: "a.mkv", Size: 64, Stored: true, Encrypted: true, AES: key,
		Ranges: []archive.Range{{Length: int64(len(data))}},
	}
	for _, crc := range []*uint32{nil, new(uint32)} {
		entry.CRC = crc
		if _, err := trustOf(bytes.NewReader(data[:8]), []archive.Entry{entry}, rules()); err == nil {
			t.Error("a short read was swallowed")
		}
	}
}

func TestPasswordProbesAreBounded(t *testing.T) {
	t.Parallel()
	data, key := sealed(t, video(64))
	good := archive.Entry{
		Path: "a.srt", Size: 64, Stored: true, Encrypted: true, AES: key,
		Ranges: []archive.Range{{Length: int64(len(data))}},
	}
	beyond := good
	beyond.Ranges = []archive.Range{{Offset: 1 << 20, Length: 64}}
	entries := append(slices.Repeat([]archive.Entry{good}, maxKeyProbes), beyond)
	if _, err := trustOf(bytes.NewReader(data), entries, rules()); err != nil {
		t.Fatalf("probed more than %d entries: %v", maxKeyProbes, err)
	}
}

func TestPasswordCandidates(t *testing.T) {
	t.Parallel()
	got := passwordCandidates("", " a ", "b", "b", "a")
	if !slices.Equal(got, []string{" a ", "b", "a"}) {
		t.Fatalf("candidates = %q", got)
	}
}

func TestPasswordTrustDoesNotExpectAHeaderFromRelatedTypes(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"a.mov", "a.m2ts", "a.m4v"} {
		data, key := sealed(t, bytes.Repeat([]byte("frames "), 100))
		entry := archive.Entry{
			Path: path, Size: 700, Stored: true, Encrypted: true, AES: key,
			Ranges: []archive.Range{{Length: int64(len(data))}},
		}
		wanted := Rules{Allowed: []string{"mov", "m2ts", "m4v"}}
		got, err := trustOf(bytes.NewReader(data), []archive.Entry{entry}, wanted)
		if err != nil || got != keyUnproven {
			t.Errorf("%s: trust = %v, %v, want unproven", path, got, err)
		}
	}
}
