package rar

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"math"
	"strings"

	"github.com/sirrobot01/decypharr/internal/crypto"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

const (
	head5Main  = 1
	head5File  = 2
	head5Crypt = 4
	head5End   = 5

	flag5Extra       = 0x01
	flag5Data        = 0x02
	flag5SplitBefore = 0x08
	flag5SplitAfter  = 0x10

	main5VolNumber   = 0x02
	file5Dir         = 0x01
	file5Time        = 0x02
	file5CRC         = 0x04
	file5SizeUnknown = 0x08
	extra5Crypt      = 0x01
	crypt5PswCheck   = 0x01
	field5Size       = 4
	check5Size       = 12
	salt5Size        = 16
	method5Mask      = 0x0380

	crcSize     = 4
	size5Max    = 3
	maxHeader5  = 2 << 20
	head5Prefix = crcSize + size5Max

	unknownSize = -1
)

type parser5 struct {
	l         *lister
	c         *cursor
	v         *volume
	pos       int64
	key       []byte
	keyProven bool
}

type block5 struct {
	typ, flags uint64
	fields     fields
	extra      []byte
	data       uint64
}

func (l *lister) volume5(c *cursor, pos int64) (*volume, error) {
	p := &parser5{l: l, c: c, v: &volume{v5: true}, pos: pos}
	for p.pos < c.size {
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

func (p *parser5) step() (bool, error) {
	body, end, err := p.header()
	if err != nil {
		return false, err
	}
	b, ok := splitBlock5(body)
	if !ok {
		return false, malformed("block")
	}
	n, whole := p.c.clamp(b.data, end)
	p.pos = end + n

	switch b.typ {
	case head5End:
		return true, nil
	case head5Crypt:
		err = p.crypt(b.fields.b)
	case head5Main:
		err = p.main(b.fields)
	case head5File:
		var f part
		if f, err = p.file(b); err == nil {
			f.off, f.n = p.c.base+end, n
			err = p.v.add(f)
			whole = whole && !f.after
		}
	}
	return !whole, err
}

func splitBlock5(body []byte) (block5, bool) {
	f := fields{b: body}
	b := block5{typ: f.uvarint(), flags: f.uvarint()}
	var extra uint64
	if b.flags&flag5Extra != 0 {
		extra = f.uvarint()
	}
	if b.flags&flag5Data != 0 {
		b.data = f.uvarint()
	}
	if f.bad || extra > uint64(len(f.b)) {
		return b, false
	}
	at := uint64(len(f.b)) - extra
	b.extra = f.b[at:]
	b.fields = fields{b: f.b[:at]}
	return b, true
}

func (p *parser5) header() ([]byte, int64, error) {
	if p.key != nil {
		return p.sealedHeader()
	}
	b, err := p.c.bytes(p.pos, head5Prefix)
	if err != nil {
		return nil, 0, err
	}
	total, skip, ok := size5(b)
	if !ok {
		return nil, 0, malformed("header size")
	}
	h, err := p.c.bytes(p.pos, total)
	if err != nil {
		return nil, 0, err
	}
	if !crc5(h) {
		return nil, 0, p.v.damaged(p.pos)
	}
	return h[skip:], p.pos + int64(total), nil
}

func (p *parser5) sealedHeader() ([]byte, int64, error) {
	b, err := p.c.bytes(p.pos, crypto.BlockSize+crypto.BlockSize)
	if err != nil {
		return nil, 0, err
	}
	first, err := decrypt(b[crypto.BlockSize:], p.key, b[:crypto.BlockSize])
	if err != nil {
		return nil, 0, err
	}
	total, skip, ok := size5(first)
	if !ok {
		return nil, 0, p.sealedFault()
	}
	padded := padToBlock(total)
	if int64(crypto.BlockSize+padded) > p.c.size-p.pos && !p.keyProven {
		return nil, 0, p.sealedFault()
	}
	b, err = p.c.bytes(p.pos, crypto.BlockSize+padded)
	if err != nil {
		return nil, 0, err
	}
	h, err := decrypt(b[crypto.BlockSize:], p.key, b[:crypto.BlockSize])
	if err != nil {
		return nil, 0, err
	}
	if !crc5(h[:total]) {
		return nil, 0, p.sealedFault()
	}
	p.keyProven = true
	return h[skip:total], p.pos + int64(crypto.BlockSize+padded), nil
}

func (p *parser5) sealedFault() error {
	if p.keyProven {
		return p.v.damaged(p.pos)
	}
	return wrongPassword()
}

func size5(b []byte) (int, int, bool) {
	size, n := binary.Uvarint(b[crcSize:head5Prefix])
	if n <= 0 || size > maxHeader5 {
		return 0, 0, false
	}
	return crcSize + n + int(size), crcSize + n, true
}

func crc5(h []byte) bool {
	return crc32.ChecksumIEEE(h[crcSize:]) == binary.LittleEndian.Uint32(h)
}

func (p *parser5) crypt(data []byte) error {
	h, err := crypto.ParseEncryptionHeader(data)
	if err != nil || h.Version != 0 {
		return malformed("encryption header")
	}
	if p.l.password == "" {
		return needsPassword()
	}
	keys := p.l.derive5(h.Salt, h.KdfCount)
	if h.HasPwCheck {
		if !crypto.VerifyPassword(keys, h.PwCheck) {
			return wrongPassword()
		}
		p.keyProven = true
	}
	p.key = keys.Key
	return nil
}

func (p *parser5) main(f fields) error {
	if f.uvarint()&main5VolNumber != 0 {
		num := f.uvarint()
		if num > math.MaxInt32 {
			return malformed("volume number")
		}
		p.v.num = int(num)
	}
	if f.bad {
		return malformed("main header")
	}
	return nil
}

func (p *parser5) file(b block5) (part, error) {
	f := b.fields
	flags, size := f.uvarint(), f.uvarint()
	f.uvarint()
	if flags&file5Time != 0 {
		f.next(field5Size)
	}
	if flags&file5CRC != 0 {
		f.next(field5Size)
	}
	method := f.uvarint() & method5Mask
	f.uvarint()
	name := f.next(f.uvarint())
	if f.bad {
		return part{}, malformed("file header")
	}
	unpacked, fits := archive.Int64(size)
	if !fits || flags&file5SizeUnknown != 0 {
		unpacked = unknownSize
	}
	path := strings.ToValidUTF8(string(name), "")
	out := part{
		path:   path,
		size:   unpacked,
		before: b.flags&flag5SplitBefore != 0,
		after:  b.flags&flag5SplitAfter != 0,
		dir:    flags&file5Dir != 0 && size == 0 && !utils.IsMediaFile(path),
		stored: method == 0,
	}
	if err := p.fileCrypt(b.extra, &out); err != nil {
		return part{}, err
	}
	return out, nil
}

func (p *parser5) fileCrypt(extra []byte, f *part) error {
	for e := (fields{b: extra}); len(e.b) > 0; {
		record := fields{b: e.next(e.uvarint())}
		typ := record.uvarint()
		if e.bad || record.bad || (typ == extra5Crypt && f.encrypted) {
			return malformed("extra area")
		}
		if typ != extra5Crypt {
			continue
		}
		f.encrypted = true
		if err := p.cryptRecord(record, f); err != nil {
			return err
		}
	}
	return nil
}

func (p *parser5) cryptRecord(record fields, f *part) error {
	version, flags := record.uvarint(), record.uvarint()
	kdf, salt, iv := record.next(1), record.next(salt5Size), record.next(crypto.BlockSize)
	var check []byte
	if flags&crypt5PswCheck != 0 {
		check = record.next(check5Size)
	}
	if record.bad || version != 0 || kdf[0] > crypto.MaxKdfCount {
		return malformed("encryption record")
	}
	if p.l.password == "" {
		return nil
	}
	keys := p.l.derive5(salt, int(kdf[0]))
	if check != nil {
		if f.verified = crypto.VerifyPassword(keys, check); !f.verified {
			f.refused = true
			return nil
		}
	}
	f.aes = &archive.AES{Key: keys.Key, IV: bytes.Clone(iv)}
	return nil
}

func (v *volume) damaged(pos int64) error {
	fault := archive.FaultBroken
	if len(v.parts) > 0 {
		fault = archive.FaultFormat
	}
	return archive.Fail(fault, "header checksum mismatch at %d", pos)
}

func malformed(what string) error {
	return archive.Fail(archive.FaultFormat, "malformed RAR %s", what)
}

func needsPassword() error {
	return archive.Fail(archive.FaultPassword, "headers are encrypted: password required")
}

func wrongPassword() error {
	return archive.Fail(archive.FaultPassword, "password is incorrect")
}

func decrypt(data, key, iv []byte) ([]byte, error) {
	plain := bytes.Clone(data)
	if err := crypto.DecryptBlock(plain, key, iv); err != nil {
		return nil, err
	}
	return plain, nil
}
