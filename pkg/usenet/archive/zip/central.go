package zip

import (
	"encoding/binary"
	"math"
	"strings"

	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

const (
	centralFlagsAt    = 8
	centralMethodAt   = 10
	centralPackedAt   = 20
	centralUnpackedAt = 24
	centralNameAt     = 28
	centralExtraAt    = 30
	centralCommentAt  = 32
	centralDiskAt     = 34
	centralOffsetAt   = 42

	methodStore     = 0
	methodWinZipAES = 99
	flagEncrypted   = 1

	extraZip64  = 0x0001
	extraHead   = 4
	extraSizeAt = 2
	wideSize    = 8
	wideDisk    = 4
)

type record struct {
	name             string
	flags, method    uint16
	packed, unpacked uint64
	disk, offset     uint64
}

func (l *lister) central(b []byte, declared uint64, stub int64) ([]archive.Entry, []header, error) {
	var entries []archive.Entry
	var headers []header
	var count uint64
	for len(b) > 0 {
		if len(b) < lenCentral {
			return nil, nil, malformed("central directory")
		}
		if binary.LittleEndian.Uint32(b) != sigCentral {
			return nil, nil, l.damaged("central directory entry")
		}
		rec, size, ok := parseRecord(b)
		if !ok {
			return nil, nil, malformed("central directory entry")
		}
		b = b[size:]
		count++
		if strings.HasSuffix(rec.name, "/") {
			continue
		}
		e, h, err := l.entry(rec, stub)
		if err != nil {
			return nil, nil, err
		}
		if e.Streamable() {
			h.entry = len(entries)
			headers = append(headers, h)
		}
		entries = append(entries, e)
	}
	if count&math.MaxUint16 != declared&math.MaxUint16 {
		return nil, nil, archive.Fail(archive.FaultFormat,
			"ZIP has %d central directory entries, end record says %d", count, declared)
	}
	return entries, headers, nil
}

func parseRecord(b []byte) (record, int, bool) {
	nameEnd := lenCentral + int(binary.LittleEndian.Uint16(b[centralNameAt:]))
	extraEnd := nameEnd + int(binary.LittleEndian.Uint16(b[centralExtraAt:]))
	size := extraEnd + int(binary.LittleEndian.Uint16(b[centralCommentAt:]))
	if size > len(b) {
		return record{}, 0, false
	}
	name := strings.ToValidUTF8(string(b[lenCentral:nameEnd]), "")
	rec := record{
		name:     strings.ReplaceAll(name, `\`, "/"),
		flags:    binary.LittleEndian.Uint16(b[centralFlagsAt:]),
		method:   binary.LittleEndian.Uint16(b[centralMethodAt:]),
		packed:   uint64(binary.LittleEndian.Uint32(b[centralPackedAt:])),
		unpacked: uint64(binary.LittleEndian.Uint32(b[centralUnpackedAt:])),
		disk:     uint64(binary.LittleEndian.Uint16(b[centralDiskAt:])),
		offset:   uint64(binary.LittleEndian.Uint32(b[centralOffsetAt:])),
	}
	return rec, size, rec.widen(b[nameEnd:extraEnd])
}

func (rec *record) widen(extra []byte) bool {
	for len(extra) >= extraHead {
		id := binary.LittleEndian.Uint16(extra)
		size := int(binary.LittleEndian.Uint16(extra[extraSizeAt:]))
		extra = extra[extraHead:]
		if size > len(extra) {
			return false
		}
		if id == extraZip64 {
			rec.widenFrom(extra[:size])
		}
		extra = extra[size:]
	}
	return true
}

func (rec *record) widenFrom(field []byte) {
	for _, v := range []*uint64{&rec.unpacked, &rec.packed, &rec.offset} {
		if *v == math.MaxUint32 && len(field) >= wideSize {
			*v, field = binary.LittleEndian.Uint64(field), field[wideSize:]
		}
	}
	if rec.disk == math.MaxUint16 && len(field) >= wideDisk {
		rec.disk = uint64(binary.LittleEndian.Uint32(field))
	}
}

func (l *lister) entry(rec record, stub int64) (archive.Entry, header, error) {
	size, sizeFits := archive.Int64(rec.unpacked)
	packed, packedFits := archive.Int64(rec.packed)
	if !sizeFits || !packedFits {
		return archive.Entry{}, header{}, archive.Fail(archive.FaultFormat, "ZIP size of %q does not fit", rec.name)
	}
	e := archive.Entry{
		Path:      rec.name,
		Size:      size,
		Stored:    rec.method == methodStore,
		Encrypted: rec.flags&flagEncrypted != 0 || rec.method == methodWinZipAES,
	}
	if !e.Streamable() {
		return e, header{}, nil
	}
	at, ok := l.position(rec.disk, rec.offset, stub)
	if !ok || packed != size {
		return archive.Entry{}, header{}, archive.Fail(
			archive.FaultFormat,
			"ZIP header of %q is inconsistent",
			rec.name,
		)
	}
	return e, header{at: at, packed: packed}, nil
}
