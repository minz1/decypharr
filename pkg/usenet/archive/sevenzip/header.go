package sevenzip

import (
	"encoding/binary"
	"math"
	"slices"
	"unicode/utf16"
)

const (
	idEnd                  = 0x00
	idHeader               = 0x01
	idArchiveProperties    = 0x02
	idAdditionalStreamInfo = 0x03
	idMainStreamsInfo      = 0x04
	idFilesInfo            = 0x05
	idPackInfo             = 0x06
	idUnpackInfo           = 0x07
	idSubStreamsInfo       = 0x08
	idSize                 = 0x09
	idCRC                  = 0x0a
	idFolder               = 0x0b
	idCodersUnpackSize     = 0x0c
	idNumUnpackStream      = 0x0d
	idEmptyStream          = 0x0e
	idName                 = 0x11
	idEncodedHeader        = 0x17
)

const (
	maxFolderStreams = 64
	maxMethodSize    = 8

	coderSizeMask    = 0x0f
	coderManyStreams = 0x10
	coderHasProps    = 0x20
	coderReserved    = 0x80

	utf16Size = 2

	minSize       = 1
	minCoderSize  = 1
	minFolderSize = 3
)

type coder struct {
	method        uint64
	numIn, numOut int
	props         []byte
}

type bindPair struct{ in, out int }

type folder struct {
	coders    []coder
	bindPairs []bindPair
	packed    []int
	sizes     []uint64
	mainOut   int
	size      uint64
	digest    digest
}

type streams struct {
	packPos   uint64
	packSizes []uint64
	folders   []folder
	numSub    []int
	subSizes  []uint64
	digests   []digest
}

type fileInfo struct {
	name  string
	empty bool
}

func (b *buffer) readStreams() streams {
	var s streams
	id := b.u8()
	if id == idPackInfo {
		b.readPackInfo(&s)
		id = b.u8()
	}
	if id == idUnpackInfo {
		b.readUnpackInfo(&s)
		id = b.u8()
	}
	s.numSub = slices.Repeat([]int{1}, len(s.folders))
	var written []digest
	if id == idSubStreamsInfo {
		written = b.readSubStreams(&s)
		id = b.u8()
	} else {
		for _, f := range s.folders {
			s.subSizes = append(s.subSizes, f.size)
		}
	}
	if id != idEnd {
		b.fail()
	}
	if !b.bad {
		s.nameDigests(written)
	}
	return s
}

func (s *streams) nameDigests(written []digest) {
	for i, files := range s.numSub {
		if files == 1 && s.folders[i].digest.known {
			s.digests = append(s.digests, s.folders[i].digest)
			continue
		}
		own := make([]digest, files)
		written = written[copy(own, written):]
		s.digests = append(s.digests, own...)
	}
}

func (b *buffer) readPackInfo(s *streams) {
	s.packPos = b.number()
	s.packSizes = make([]uint64, b.count(minSize))
	for id := b.u8(); id != idEnd; id = b.u8() {
		switch id {
		case idSize:
			for i := range s.packSizes {
				s.packSizes[i] = b.number()
			}
		case idCRC:
			b.digests(len(s.packSizes))
		default:
			b.fail()
		}
	}
}

func (b *buffer) readUnpackInfo(s *streams) {
	if b.u8() != idFolder {
		b.fail()
	}
	s.folders = make([]folder, b.count(minFolderSize))
	if b.u8() != 0 {
		b.fail()
	}
	for i := range s.folders {
		s.folders[i] = b.readFolder()
	}
	if b.u8() != idCodersUnpackSize || b.bad {
		b.fail()
		return
	}
	for i := range s.folders {
		b.readFolderSizes(&s.folders[i])
	}
	for id := b.u8(); id != idEnd; id = b.u8() {
		if id != idCRC {
			b.fail()
			return
		}
		for i, d := range b.digests(len(s.folders)) {
			s.folders[i].digest = d
		}
	}
}

func (b *buffer) readFolderSizes(f *folder) {
	for i := range f.sizes {
		if f.sizes[i] = b.number(); f.sizes[i] > math.MaxInt64 {
			b.fail()
		}
	}
	f.size = f.sizes[f.mainOut]
}

func (b *buffer) readSubStreams(s *streams) []digest {
	id := b.u8()
	if id == idNumUnpackStream {
		var sizes int
		for i := range s.numSub {
			s.numSub[i] = b.count(minSize)
			sizes += max(s.numSub[i]-1, 0)
		}
		if sizes > len(b.b) {
			b.fail()
			return nil
		}
		id = b.u8()
	}
	if !b.readSubSizes(s, id == idSize) {
		b.fail()
		return nil
	}
	if id == idSize {
		id = b.u8()
	}
	var written []digest
	for ; id != idEnd; id = b.u8() {
		if id != idCRC {
			b.fail()
			return nil
		}
		written = b.digests(unnamedDigests(s))
	}
	return written
}

func (b *buffer) readSubSizes(s *streams, written bool) bool {
	for i, n := range s.numSub {
		if n == 0 {
			continue
		}
		if n > 1 && !written {
			return false
		}
		left := s.folders[i].size
		for range n - 1 {
			size := b.number()
			if size > left {
				return false
			}
			s.subSizes = append(s.subSizes, size)
			left -= size
		}
		s.subSizes = append(s.subSizes, left)
	}
	return true
}

func unnamedDigests(s *streams) int {
	var n int
	for i, files := range s.numSub {
		if files != 1 || !s.folders[i].digest.known {
			n += files
		}
	}
	return n
}

func (b *buffer) readFolder() folder {
	var f folder
	var numIn, numOut int
	n := b.count(minCoderSize)
	if n == 0 || n > maxFolderStreams {
		b.fail()
		return f
	}
	f.coders = make([]coder, n)
	for i := range f.coders {
		c := b.readCoder()
		f.coders[i] = c
		numIn += c.numIn
		numOut += c.numOut
		if numIn > maxFolderStreams || numOut > maxFolderStreams {
			b.fail()
		}
		if b.bad {
			return f
		}
	}
	if numOut == 0 || numIn < numOut {
		b.fail()
		return f
	}
	b.readBindings(&f, numIn, numOut)
	f.sizes = make([]uint64, numOut)
	return f
}

func (b *buffer) readCoder() coder {
	c := coder{numIn: 1, numOut: 1}
	flags := b.u8()
	if flags&coderReserved != 0 || flags&coderSizeMask > maxMethodSize {
		b.fail()
		return c
	}
	for _, x := range b.take(uint64(flags & coderSizeMask)) {
		c.method = c.method<<bitsPerByte | uint64(x)
	}
	if flags&coderManyStreams != 0 {
		c.numIn, c.numOut = b.count(minSize), b.count(minSize)
	}
	if flags&coderHasProps != 0 {
		c.props = b.take(b.number())
	}
	return c
}

func (b *buffer) readBindings(f *folder, numIn, numOut int) {
	for range numOut - 1 {
		p := bindPair{in: b.index(numIn), out: b.index(numOut)}
		if b.bad || f.binds(p) {
			b.fail()
			return
		}
		f.bindPairs = append(f.bindPairs, p)
	}
	if numPacked := numIn - len(f.bindPairs); numPacked > 1 {
		for range numPacked {
			f.packed = append(f.packed, b.index(numIn))
		}
	} else {
		f.packed = []int{firstFree(numIn, func(in int) bool { return f.sourceOf(in) >= 0 })}
	}
	f.mainOut = firstFree(numOut, func(out int) bool {
		return slices.ContainsFunc(f.bindPairs, func(p bindPair) bool { return p.out == out })
	})
}

func (f *folder) binds(p bindPair) bool {
	return slices.ContainsFunc(f.bindPairs, func(q bindPair) bool { return q.in == p.in || q.out == p.out })
}

func (f *folder) sourceOf(in int) int {
	for _, p := range f.bindPairs {
		if p.in == in {
			return p.out
		}
	}
	return -1
}

func firstFree(n int, taken func(int) bool) int {
	for i := range n {
		if !taken(i) {
			return i
		}
	}
	return 0
}

func (b *buffer) readFiles() []fileInfo {
	files := make([]fileInfo, b.count(minSize))
	for typ := b.number(); typ != idEnd && !b.bad; typ = b.number() {
		p := buffer{b: b.take(b.number())}
		switch typ {
		case idEmptyStream:
			for i, empty := range p.flags(len(files)) {
				files[i].empty = empty
			}
		case idName:
			p.readNames(files)
		}
		if p.bad {
			b.fail()
		}
	}
	return files
}

func (b *buffer) readNames(files []fileInfo) {
	if b.u8() != 0 {
		b.fail()
		return
	}
	for i := range files {
		var units []uint16
		for {
			c := b.take(utf16Size)
			if c == nil {
				return
			}
			unit := binary.LittleEndian.Uint16(c)
			if unit == 0 {
				break
			}
			units = append(units, unit)
		}
		files[i].name = string(utf16.Decode(units))
	}
}
