package sevenzip

import (
	"encoding/binary"
	"math"
)

const (
	numberBytes = 8
	bitsPerByte = 8
	topBit      = 0x80
	crcSize     = 4
)

type buffer struct {
	b   []byte
	bad bool
}

func (b *buffer) fail() {
	b.b, b.bad = nil, true
}

func (b *buffer) take(n uint64) []byte {
	if n > math.MaxInt || n > uint64(len(b.b)) {
		b.fail()
		return nil
	}
	p := b.b[:n]
	b.b = b.b[n:]
	return p
}

func (b *buffer) u8() byte {
	if p := b.take(1); p != nil {
		return p[0]
	}
	return 0
}

func (b *buffer) number() uint64 {
	first := b.u8()
	var v uint64
	mask := byte(topBit)
	for i := range numberBytes {
		if first&mask == 0 {
			return v | uint64(first&(mask-1))<<(bitsPerByte*i)
		}
		v |= uint64(b.u8()) << (bitsPerByte * i)
		mask >>= 1
	}
	return v
}

func (b *buffer) count() int { return b.index(len(b.b) + 1) }

func (b *buffer) index(limit int) int {
	n := b.number()
	if n > math.MaxInt || n >= uint64(max(limit, 0)) {
		b.fail()
		return 0
	}
	return int(n)
}

func (b *buffer) flags(n int) []bool {
	p := b.take(uint64(max(n, 0)+bitsPerByte-1) / bitsPerByte)
	if p == nil {
		return nil
	}
	v := make([]bool, n)
	for i := range v {
		v[i] = p[i/bitsPerByte]&(topBit>>(i%bitsPerByte)) != 0
	}
	return v
}

type digest struct {
	known bool
	crc   uint32
}

func (b *buffer) digests(n int) []digest {
	out := make([]digest, n)
	if b.u8() == 0 {
		for i, known := range b.flags(n) {
			out[i].known = known
		}
	} else {
		for i := range out {
			out[i].known = true
		}
	}
	for i := range out {
		if !out[i].known {
			continue
		}
		if p := b.take(crcSize); p != nil {
			out[i].crc = binary.LittleEndian.Uint32(p)
		}
	}
	return out
}
