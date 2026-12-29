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
	maxItems    = 1 << 20
)

type buffer struct {
	b      []byte
	items  int
	bad    bool
	capped bool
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

func (b *buffer) count(size int) int {
	return b.spend(b.index(len(b.b)/size + 1))
}

func (b *buffer) spend(n int) int {
	if n > maxItems-b.items {
		b.capped = true
		b.fail()
		return 0
	}
	b.items += n
	return n
}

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
	every := b.u8() != 0
	if every && n > len(b.b)/crcSize {
		b.fail()
		return nil
	}
	var known []bool
	if !every {
		if known = b.flags(n); known == nil {
			return nil
		}
	}
	out := make([]digest, n)
	for i := range out {
		out[i].known = every || known[i]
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
