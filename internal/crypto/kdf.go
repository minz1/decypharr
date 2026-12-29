package crypto

import (
	"crypto/sha256"
	"encoding/binary"
	"math/bits"
	"slices"
	"unicode/utf16"
)

const (
	sevenZipCounterSize = 8

	rar3Rounds   = 0x40000
	rar3IVRounds = rar3Rounds / BlockSize
	rar3KeyWords = 4
	rar3IVWord   = 4

	sha1BlockSize  = 64
	sha1BlockWords = 16
	sha1Rounds     = 80
	sha1StageSize  = 20
	sha1LengthSize = 8
	sha1RotateA    = 5
	sha1RotateB    = 30
	wordSize       = 4
	bitsPerByte    = 8
	padMarker      = 0x80
)

func SevenZipKey(password string, salt []byte, rounds uint64) []byte {
	buf := append(slices.Clone(salt), utf16LE(password)...)
	counterAt := len(buf)
	buf = append(buf, make([]byte, sevenZipCounterSize)...)
	h := sha256.New()
	for i := range rounds {
		binary.LittleEndian.PutUint64(buf[counterAt:], i)
		h.Write(buf)
	}
	return h.Sum(nil)
}

func RAR3Key(password string, salt []byte) ([]byte, []byte) {
	raw := append(utf16LE(password), salt...)
	counter := make([]byte, wordSize)
	iv := make([]byte, 0, BlockSize)
	h := newRAR3SHA1()
	for i := range uint32(rar3Rounds) {
		h.write(raw, true)
		binary.LittleEndian.PutUint32(counter, i)
		h.write(counter[:wordSize-1], false)
		if i%rar3IVRounds == 0 {
			snapshot := h
			iv = append(iv, binary.LittleEndian.AppendUint32(nil, snapshot.sum()[rar3IVWord])[0])
		}
	}
	digest := h.sum()
	key := make([]byte, 0, rar3KeyWords*wordSize)
	for _, w := range digest[:rar3KeyWords] {
		key = binary.LittleEndian.AppendUint32(key, w)
	}
	return key, iv
}

func utf16LE(s string) []byte {
	var out []byte
	for _, unit := range utf16.Encode([]rune(s)) {
		out = binary.LittleEndian.AppendUint16(out, unit)
	}
	return out
}

type rar3SHA1 struct {
	h       [5]uint32
	buf     [sha1BlockSize]byte
	pending int
	written uint64
}

func newRAR3SHA1() rar3SHA1 {
	return rar3SHA1{h: [5]uint32{0x67452301, 0xEFCDAB89, 0x98BADCFE, 0x10325476, 0xC3D2E1F0}}
}

func (s *rar3SHA1) write(data []byte, overwrite bool) {
	s.written += uint64(len(data))
	if s.pending+len(data) >= sha1BlockSize {
		n := copy(s.buf[s.pending:], data)
		s.block(s.buf[:])
		data = data[n:]
		s.pending = 0
		for len(data) >= sha1BlockSize {
			schedule := s.block(data[:sha1BlockSize])
			if overwrite {
				for i, w := range schedule {
					binary.LittleEndian.PutUint32(data[i*wordSize:], w)
				}
			}
			data = data[sha1BlockSize:]
		}
	}
	s.pending += copy(s.buf[s.pending:], data)
}

func (s *rar3SHA1) sum() [5]uint32 {
	length := s.written * bitsPerByte
	padding := []byte{padMarker}
	for (s.pending+len(padding)+sha1LengthSize)%sha1BlockSize != 0 {
		padding = append(padding, 0)
	}
	s.write(binary.BigEndian.AppendUint64(padding, length), false)
	return s.h
}

func (s *rar3SHA1) block(p []byte) [sha1BlockWords]uint32 {
	var w [sha1Rounds]uint32
	for i := range sha1BlockWords {
		w[i] = binary.BigEndian.Uint32(p[wordSize*i:])
	}
	for i := sha1BlockWords; i < sha1Rounds; i++ {
		w[i] = bits.RotateLeft32(w[i-3]^w[i-8]^w[i-14]^w[i-16], 1)
	}
	a, b, c, d, e := s.h[0], s.h[1], s.h[2], s.h[3], s.h[4]
	for i := range w {
		f, k := sha1Stage(i/sha1StageSize, b, c, d)
		a, b, c, d, e = bits.RotateLeft32(a, sha1RotateA)+f+e+k+w[i], a, bits.RotateLeft32(b, sha1RotateB), c, d
	}
	s.h[0] += a
	s.h[1] += b
	s.h[2] += c
	s.h[3] += d
	s.h[4] += e
	return [sha1BlockWords]uint32(w[sha1Rounds-sha1BlockWords:])
}

const (
	sha1K0 = 0x5A827999
	sha1K1 = 0x6ED9EBA1
	sha1K2 = 0x8F1BBCDC
	sha1K3 = 0xCA62C1D6
)

const (
	sha1Choose = iota
	sha1FirstParity
	sha1Majority
)

func sha1Stage(stage int, b, c, d uint32) (uint32, uint32) {
	switch stage {
	case sha1Choose:
		return b&c | ^b&d, sha1K0
	case sha1FirstParity:
		return b ^ c ^ d, sha1K1
	case sha1Majority:
		return b&c | b&d | c&d, sha1K2
	}
	return b ^ c ^ d, sha1K3
}
