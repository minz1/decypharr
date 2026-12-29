package rar

import (
	"encoding/binary"
	"hash/crc32"
	"strings"

	"github.com/sirrobot01/decypharr/internal/crypto"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

const (
	head4Main = 0x73
	head4File = 0x74
	head4End  = 0x7b

	flag4LongBlock   = 0x8000
	main4Comment     = 0x0002
	main4Password    = 0x0080
	file4SplitBefore = 0x0001
	file4SplitAfter  = 0x0002
	file4Encrypted   = 0x0004
	file4Comment     = 0x0008
	file4DirMask     = 0x00e0
	file4HighSize    = 0x0100
	file4Unicode     = 0x0200
	file4Salt        = 0x0400
	method4Store     = 0x30
	method4Raw       = 0x81
	version4AES      = 29
	salt4Size        = 8

	head4Size        = 7
	long4Size        = 11
	type4At          = 2
	flags4At         = 3
	size4At          = 5
	data4At          = 7
	unpacked4At      = 11
	crc4At           = 16
	version4At       = 24
	method4At        = 25
	nameLen4At       = 26
	name4At          = 32
	highPacked4At    = 32
	highUnpacked4At  = 36
	longName4At      = 40
	highWord         = 32
	crc4Bits         = 0xffff
	sealedHead4Block = salt4Size + crypto.BlockSize
)

type parser4 struct {
	l         *lister
	c         *cursor
	v         *volume
	pos       int64
	sealed    bool
	keyProven bool
}

type block4 struct {
	raw   []byte
	typ   byte
	flags uint16
	data  uint64
}

func (l *lister) volume4(c *cursor, pos int64) (*volume, error) {
	p := &parser4{l: l, c: c, v: &volume{}, pos: pos}
	for p.pos+head4Size <= c.size {
		done, err := p.step()
		if err != nil {
			return nil, err
		}
		if done {
			break
		}
	}
	return p.v, nil
}

func (p *parser4) step() (bool, error) {
	b, end, err := p.header()
	if err != nil {
		return false, err
	}
	var f part
	switch b.typ {
	case head4End:
		return true, nil
	case head4Main:
		if b.flags&main4Password != 0 {
			if p.l.password == "" {
				return false, needsPassword()
			}
			p.sealed = true
		}
	case head4File:
		if f, err = p.file(&b); err != nil {
			return false, err
		}
	}
	n, whole := p.c.clamp(b.data, end)
	p.pos = end + n
	if b.typ == head4File {
		f.off, f.n = p.c.base+end, n
		err = p.v.add(f)
	}
	return !whole || f.after, err
}

func (p *parser4) header() (block4, int64, error) {
	read := p.plainHeader
	if p.sealed {
		read = p.sealedHeader
	}
	raw, end, err := read()
	if err != nil {
		return block4{}, 0, err
	}
	b := block4{raw: raw, typ: raw[type4At], flags: binary.LittleEndian.Uint16(raw[flags4At:])}
	if b.flags&flag4LongBlock != 0 {
		if len(raw) < long4Size {
			return block4{}, 0, malformed("block")
		}
		b.data = uint64(binary.LittleEndian.Uint32(raw[data4At:]))
	}
	return b, end, p.check(b)
}

func (p *parser4) check(b block4) error {
	if !p.sealed && b.typ != head4Main && b.typ != head4File {
		return nil
	}
	sum := crc32.ChecksumIEEE(b.raw[type4At:]) & crc4Bits
	switch {
	case sum == uint32(binary.LittleEndian.Uint16(b.raw)):
		p.keyProven = p.sealed
		return nil
	case p.sealed && !p.keyProven:
		return wrongPassword()
	case b.typ == head4Main && b.flags&main4Comment != 0, b.typ == head4File && b.flags&file4Comment != 0:
		return archive.Fail(archive.FaultFormat, "RAR 2.x header comment at %d", p.pos)
	}
	return p.v.damaged(p.pos)
}

func (p *parser4) plainHeader() ([]byte, int64, error) {
	b, err := p.c.bytes(p.pos, head4Size)
	if err != nil {
		return nil, 0, err
	}
	size := int(binary.LittleEndian.Uint16(b[size4At:]))
	if size < head4Size {
		return nil, 0, malformed("header size")
	}
	b, err = p.c.bytes(p.pos, size)
	return b, p.pos + int64(size), err
}

func (p *parser4) sealedHeader() ([]byte, int64, error) {
	b, err := p.c.bytes(p.pos, sealedHead4Block)
	if err != nil {
		return nil, 0, err
	}
	aes := p.l.derive4([salt4Size]byte(b))
	first, err := decrypt(b[salt4Size:], aes.Key, aes.IV)
	if err != nil {
		return nil, 0, err
	}
	size := int(binary.LittleEndian.Uint16(first[size4At:]))
	padded := padToBlock(size)
	if size < head4Size || p.pos+salt4Size+int64(padded) > p.c.size {
		if p.keyProven {
			return nil, 0, malformed("header size")
		}
		return nil, 0, wrongPassword()
	}
	if b, err = p.c.bytes(p.pos+salt4Size, padded); err != nil {
		return nil, 0, err
	}
	h, err := decrypt(b, aes.Key, aes.IV)
	if err != nil {
		return nil, 0, err
	}
	return h[:size], p.pos + salt4Size + int64(padded), nil
}

func (p *parser4) file(b *block4) (part, error) {
	h := b.raw
	nameAt := name4At
	if b.flags&file4HighSize != 0 {
		nameAt = longName4At
	}
	if len(h) < nameAt {
		return part{}, malformed("file header")
	}
	size := uint64(binary.LittleEndian.Uint32(h[unpacked4At:]))
	if b.flags&file4HighSize != 0 {
		b.data |= uint64(binary.LittleEndian.Uint32(h[highPacked4At:])) << highWord
		size |= uint64(binary.LittleEndian.Uint32(h[highUnpacked4At:])) << highWord
	}
	unpacked, fits := archive.Int64(size)
	nameEnd := nameAt + int(binary.LittleEndian.Uint16(h[nameLen4At:]))
	if !fits || nameEnd > len(h) {
		return part{}, malformed("file header")
	}
	name := string(h[nameAt:nameEnd])
	if b.flags&file4Unicode != 0 {
		name = unicodeName(h[nameAt:nameEnd])
	}
	method := h[method4At]
	f := part{
		path:      strings.ReplaceAll(strings.ToValidUTF8(name, ""), `\`, "/"),
		size:      unpacked,
		before:    b.flags&file4SplitBefore != 0,
		after:     b.flags&file4SplitAfter != 0,
		dir:       b.flags&file4DirMask == file4DirMask,
		stored:    method == method4Store || method == method4Raw,
		encrypted: b.flags&file4Encrypted != 0,
		crc:       binary.LittleEndian.Uint32(h[crc4At:]),
		summed:    true,
		verified:  p.sealed && p.keyProven,
	}
	if method == method4Raw {
		f.size = unknownSize
	}
	salted := b.flags&file4Salt != 0 && nameEnd+salt4Size <= len(h) && h[version4At] >= version4AES
	if f.encrypted && !f.before && salted && p.l.password != "" {
		aes := p.l.derive4([salt4Size]byte(h[nameEnd:]))
		f.aes = &aes
	}
	return f, nil
}
