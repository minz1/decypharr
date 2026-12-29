package parser

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"hash/crc32"
	"slices"
	"testing"
	"unicode/utf16"

	"github.com/sirrobot01/decypharr/internal/crypto"
)

const craftedKDF = 4

func movieData(size int) []byte {
	data := append([]byte("\x1a\x45\xdf\xa3"), bytes.Repeat([]byte("crafted movie "), size/14+1)...)
	return data[:size]
}

func seal(tb testing.TB, key, iv, plain []byte) []byte {
	tb.Helper()
	out := make([]byte, (len(plain)+aes.BlockSize-1)/aes.BlockSize*aes.BlockSize)
	copy(out, plain)
	block, err := aes.NewCipher(key)
	if err != nil {
		tb.Fatal(err)
	}
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, out)
	return out
}

func rar5Head(values ...any) []byte {
	var body []byte
	for _, value := range values {
		switch v := value.(type) {
		case int:
			body = binary.AppendUvarint(body, uint64(v))
		case string:
			body = append(binary.AppendUvarint(body, uint64(len(v))), v...)
		case []byte:
			body = append(body, v...)
		}
	}
	sized := append(binary.AppendUvarint(nil, uint64(len(body))), body...)
	return append(binary.LittleEndian.AppendUint32(nil, crc32.ChecksumIEEE(sized)), sized...)
}

type craftedMember struct {
	name     string
	data     []byte
	password string
}

type craftedRAR struct {
	headers string
	members []craftedMember
}

func (c craftedRAR) bytes(tb testing.TB) []byte {
	tb.Helper()
	const (
		mainHead, fileHead, cryptHead, endHead = 1, 2, 4, 5
		extraAndData                           = 3
	)
	salt, iv := bytes.Repeat([]byte{5}, 16), bytes.Repeat([]byte{6}, aes.BlockSize)
	out := []byte("Rar!\x1a\x07\x01\x00")
	head := func(h []byte) { out = append(out, h...) }
	if c.headers != "" {
		keys := crypto.DeriveKeys([]byte(c.headers), salt, craftedKDF)
		head(rar5Head(cryptHead, 0, 0, 1, craftedKDF, salt, keys.PwCheck))
		head = func(h []byte) { out = slices.Concat(out, iv, seal(tb, keys.Key, iv, h)) }
	}
	head(rar5Head(mainHead, 0, 0))
	for _, member := range c.members {
		data := member.data
		var record []byte
		if member.password != "" {
			keys := crypto.DeriveKeys([]byte(member.password), salt, craftedKDF)
			record = slices.Concat([]byte{0, 1, 0, 1, craftedKDF}, salt, iv, keys.PwCheck)
			record[0] = byte(len(record) - 1)
			data = seal(tb, keys.Key, iv, data)
		}
		head(
			rar5Head(fileHead, extraAndData, len(record), len(data), 0, len(member.data), 0, 0, 1, member.name, record),
		)
		out = append(out, data...)
	}
	head(rar5Head(endHead, 0, 0))
	return out
}

func sevenZipNumber(v int) []byte { return binary.LittleEndian.AppendUint64([]byte{0xff}, uint64(v)) }

func sealedDataSevenZip(tb testing.TB, name, password string, data []byte, summed bool) []byte {
	tb.Helper()
	iv := bytes.Repeat([]byte{7}, aes.BlockSize)
	pack := seal(tb, crypto.SevenZipKey(password, nil, 1<<craftedKDF), iv, data)
	size := sevenZipNumber(len(data))
	header := slices.Concat(
		[]byte{0x01, 0x04, 0x06, 0, 1, 0x09}, sevenZipNumber(len(pack)), []byte{0},
		[]byte{0x07, 0x0b, 1, 0, 2, 1, 0x00, 0x24, 0x06, 0xf1, 0x07, 0x01, 18, 0x40 | craftedKDF, 0x0f}, iv,
		[]byte{0, 1, 0x0c}, size, size,
	)
	if summed {
		header = binary.LittleEndian.AppendUint32(append(header, 0x0a, 1), crc32.ChecksumIEEE(data))
	}
	names := []byte{0}
	for _, unit := range append(utf16.Encode([]rune(name)), 0) {
		names = binary.LittleEndian.AppendUint16(names, unit)
	}
	header = slices.Concat(header, []byte{0, 0, 0x05, 1, 0x11, byte(len(names))}, names, []byte{0, 0})
	start := binary.LittleEndian.AppendUint64(nil, uint64(len(pack)))
	start = binary.LittleEndian.AppendUint64(start, uint64(len(header)))
	start = binary.LittleEndian.AppendUint32(start, crc32.ChecksumIEEE(header))
	sum := binary.LittleEndian.AppendUint32([]byte("7z\xbc\xaf\x27\x1c\x00\x04"), crc32.ChecksumIEEE(start))
	return slices.Concat(sum, start, pack, header)
}
