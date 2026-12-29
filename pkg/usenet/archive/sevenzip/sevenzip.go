package sevenzip

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"

	"github.com/sirrobot01/decypharr/internal/crypto"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

const (
	magic           = "7z\xbc\xaf\x27\x1c"
	startHeaderSize = 32
	maxHeaderSize   = 64 << 20
	maxStub         = 1 << 20

	startCRCAt   = 8
	headerPosAt  = 12
	headerSizeAt = 20
	headerCRCAt  = 28

	maxEncodings = 4
)

type lister struct {
	r      io.ReaderAt
	base   int64
	total  int64
	exact  bool
	keys   keyring
	sealed bool
	proven bool
}

type startHeader struct {
	pos, size int64
	crc       uint32
}

func List(r io.ReaderAt, vols []archive.Volume, password string) ([]archive.Entry, error) {
	_, total, err := archive.Starts(vols)
	if err != nil {
		return nil, fmt.Errorf("7z: %w", err)
	}
	l := &lister{keys: keyring{password: password}}
	start, err := l.open(r, total)
	if err != nil {
		return nil, fmt.Errorf("7z: start header: %w", err)
	}
	if start.size == 0 {
		return nil, nil
	}
	header, err := l.header(start)
	if err != nil {
		return nil, fmt.Errorf("7z: header: %w", err)
	}
	s, files, ok, capped := parseHeader(header)
	if !ok {
		return nil, fmt.Errorf("7z: header: %w", l.headerFailure(capped))
	}
	entries, err := l.entries(s, files)
	if err != nil {
		return nil, fmt.Errorf("7z: entries: %w", err)
	}
	return entries, nil
}

func (l *lister) open(r io.ReaderAt, total int64) (startHeader, error) {
	signed, err := hasMagic(r, total)
	if err != nil {
		return startHeader{}, err
	}
	if signed {
		return l.openAt(r, 0, total)
	}
	var start startHeader
	at, scanErr := archive.Scan(r, min(maxStub, total), []byte(magic), func(off int64) (bool, error) {
		var openErr error
		start, openErr = l.openAt(r, off, total)
		if archive.FaultOf(openErr) != archive.FaultNone {
			return false, nil
		}
		return openErr == nil, openErr
	})
	if scanErr != nil {
		return startHeader{}, scanErr
	}
	if at < 0 {
		return startHeader{}, archive.Fail(archive.FaultFormat, "no 7z signature")
	}
	return start, nil
}

func hasMagic(r io.ReaderAt, total int64) (bool, error) {
	if total < startHeaderSize {
		return false, nil
	}
	b := make([]byte, len(magic))
	if err := archive.ReadFull(r, b, 0); err != nil {
		return false, err
	}
	return string(b) == magic, nil
}

func (l *lister) openAt(r io.ReaderAt, base, total int64) (startHeader, error) {
	room := total - base - startHeaderSize
	if room < 0 {
		return startHeader{}, archive.Fail(archive.FaultFormat, "archive is too short")
	}
	b := make([]byte, startHeaderSize)
	if err := archive.ReadFull(r, b, base); err != nil {
		return startHeader{}, err
	}
	if crc32.ChecksumIEEE(b[headerPosAt:]) != binary.LittleEndian.Uint32(b[startCRCAt:]) {
		return startHeader{}, archive.Fail(archive.FaultBroken, "checksum mismatch")
	}
	pos, posFits := archive.Int64(binary.LittleEndian.Uint64(b[headerPosAt:]))
	size, sizeFits := archive.Int64(binary.LittleEndian.Uint64(b[headerSizeAt:]))
	if !posFits || !sizeFits || pos > room || size > room-pos || size > maxHeaderSize {
		return startHeader{}, archive.Fail(archive.FaultFormat, "header at %d+%d is past the end", pos, size)
	}
	l.r, l.base, l.total = r, base, total-base
	l.exact = pos+size == room
	return startHeader{pos: startHeaderSize + pos, size: size, crc: binary.LittleEndian.Uint32(b[headerCRCAt:])}, nil
}

func (l *lister) header(start startHeader) ([]byte, error) {
	header := make([]byte, start.size)
	if err := archive.ReadFull(l.r, header, l.base+start.pos); err != nil {
		return nil, err
	}
	if crc32.ChecksumIEEE(header) != start.crc {
		return nil, l.broken("checksum mismatch")
	}
	for range maxEncodings {
		if header[0] != idEncodedHeader {
			break
		}
		b := buffer{b: header[1:]}
		s := b.readStreams()
		if b.bad {
			return nil, l.headerFailure(b.capped)
		}
		var err error
		if header, err = l.decodeHeader(&s); err != nil {
			return nil, err
		}
		if len(header) == 0 {
			return nil, l.unreadable()
		}
	}
	return header, nil
}

func (l *lister) broken(what string) error {
	if !l.exact {
		return archive.Fail(archive.FaultFormat, "%s", what)
	}
	return archive.Fail(archive.FaultBroken, "%s", what)
}

func (l *lister) headerFailure(capped bool) error {
	if capped {
		return archive.Fail(archive.FaultFormat, "header exceeds item limit")
	}
	return l.unreadable()
}

func (l *lister) unreadable() error {
	if l.sealed {
		return archive.Fail(archive.FaultPassword, "password is incorrect")
	}
	return archive.Fail(archive.FaultFormat, "malformed header")
}

func parseHeader(header []byte) (streams, []fileInfo, bool, bool) {
	var s streams
	var files []fileInfo
	b := buffer{b: header}
	if b.u8() != idHeader {
		return s, nil, false, false
	}
	id := b.u8()
	if id == idArchiveProperties {
		for b.u8() != 0 {
			b.take(b.number())
		}
		id = b.u8()
	}
	if id == idAdditionalStreamInfo {
		b.readStreams()
		id = b.u8()
	}
	if id == idMainStreamsInfo {
		s = b.readStreams()
		id = b.u8()
	}
	if id == idFilesInfo {
		files = b.readFiles()
		id = b.u8()
	}
	return s, files, id == idEnd && !b.bad, b.capped
}

type packedFolder struct {
	*folder

	start, size int64
	stored      bool
	encrypted   bool
	key, iv     []byte
}

func (l *lister) entries(s streams, files []fileInfo) ([]archive.Entry, error) {
	entries := make([]archive.Entry, 0, min(len(files), len(s.subSizes)))
	position, fits := archive.Int64(s.packPos)
	if !fits || position > l.total-startHeaderSize {
		return nil, archive.Fail(archive.FaultFormat, "packed data is past the end")
	}
	position += startHeaderSize
	packSizes, subSizes, digests := s.packSizes, s.subSizes, s.digests
	for i := range s.folders {
		f := &s.folders[i]
		if len(f.packed) > len(packSizes) {
			return nil, l.unreadable()
		}
		packed, err := l.packedFolder(f, position, packSizes[:len(f.packed)])
		if err != nil {
			return nil, err
		}
		packSizes = packSizes[len(f.packed):]
		position += packed.size

		var found []archive.Entry
		if found, files, err = l.folderEntries(
			packed, subSizes[:s.numSub[i]], digests[:s.numSub[i]], files,
		); err != nil {
			return nil, err
		}
		subSizes, digests = subSizes[s.numSub[i]:], digests[s.numSub[i]:]
		entries = append(entries, found...)
	}
	for _, f := range files {
		if !f.empty {
			return nil, l.unreadable()
		}
	}
	return entries, nil
}

func (l *lister) packedFolder(f *folder, start int64, sizes []uint64) (packedFolder, error) {
	out := packedFolder{folder: f, start: start, stored: len(f.packed) == 1}
	for _, n := range sizes {
		size, ok := archive.Int64(n)
		if !ok || size > l.total-start-out.size {
			return out, archive.Fail(archive.FaultFormat, "packed data is past the end")
		}
		out.size += size
	}
	var props []byte
	for _, c := range f.coders {
		switch {
		case c.numIn != 1 || c.numOut != 1:
			out.stored = false
		case c.method == methodAES:
			out.stored = out.stored && !out.encrypted
			out.encrypted = true
			props = c.props
		case c.method != methodCopy:
			out.stored = false
		}
	}
	if out.stored && out.encrypted && l.keys.password != "" {
		if key, iv, ok := l.keys.derive(props); ok {
			out.key, out.iv = key, iv
		}
	}
	return out, nil
}

func (l *lister) folderEntries(
	f packedFolder,
	sizes []uint64,
	digests []digest,
	files []fileInfo,
) ([]archive.Entry, []fileInfo, error) {
	var entries []archive.Entry
	var off int64
	for i, n := range sizes {
		for len(files) > 0 && files[0].empty {
			files = files[1:]
		}
		size, ok := archive.Int64(n)
		if len(files) == 0 || !ok || (f.stored && size > f.size-off) {
			return nil, nil, l.unreadable()
		}
		e := archive.Entry{Path: files[0].name, Size: size, Stored: f.stored, Encrypted: f.encrypted}
		e.Verified = f.encrypted && l.proven
		if digests[i].known {
			e.CRC = &digests[i].crc
		}
		files = files[1:]
		if f.stored {
			if err := l.place(&e, f, off); err != nil {
				return nil, nil, err
			}
			off += size
		}
		if size > 0 {
			entries = append(entries, e)
		}
	}
	return entries, files, nil
}

func (l *lister) place(e *archive.Entry, f packedFolder, off int64) error {
	length := e.Size
	if f.encrypted {
		length = min((e.Size+crypto.BlockSize-1)/crypto.BlockSize*crypto.BlockSize, f.size-off)
	}
	e.Ranges = []archive.Range{{Offset: l.base + f.start + off, Length: length}}
	if f.key == nil || off%crypto.BlockSize != 0 {
		return nil
	}
	iv := f.iv
	if off > 0 {
		iv = make([]byte, crypto.BlockSize)
		if err := archive.ReadFull(l.r, iv, l.base+f.start+off-crypto.BlockSize); err != nil {
			return err
		}
	}
	e.AES = &archive.AES{Key: f.key, IV: iv}
	return nil
}
