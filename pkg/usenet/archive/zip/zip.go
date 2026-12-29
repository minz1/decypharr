package zip

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"

	"github.com/sourcegraph/conc/iter"

	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

const (
	sigLocal        = 0x04034b50
	sigCentral      = 0x02014b50
	sigEnd          = 0x06054b50
	sigEnd64        = 0x06064b50
	sigEnd64Locator = 0x07064b50

	lenLocal        = 30
	lenCentral      = 46
	lenEnd          = 22
	lenEnd64        = 56
	lenEnd64Locator = 20

	endDiskAt    = 6
	endCountAt   = 10
	endSizeAt    = 12
	endOffsetAt  = 16
	endCommentAt = 20

	locatorDiskAt   = 4
	locatorOffsetAt = 8

	end64DiskAt   = 20
	end64CountAt  = 32
	end64SizeAt   = 40
	end64OffsetAt = 48

	localNameAt  = 26
	localExtraAt = 28

	parallel   = 16
	maxCentral = 64 << 20

	tailSize = lenEnd + math.MaxUint16 + lenEnd64Locator + lenEnd64
)

type lister struct {
	r      io.ReaderAt
	starts []int64
	size   int64
	tail   []byte
	tailAt int64
	exact  bool
}

type directory struct {
	disk, offset, size, count uint64
	end                       int64
}

func List(r io.ReaderAt, vols []archive.Volume, _ string) ([]archive.Entry, error) {
	starts, size, err := archive.Starts(vols)
	if err != nil {
		return nil, fmt.Errorf("zip: %w", err)
	}
	if size < lenEnd {
		return nil, malformed("end record")
	}
	l := &lister{r: r, starts: starts, size: size, tailAt: max(size-tailSize, 0)}
	l.tail = make([]byte, size-l.tailAt)
	if err = archive.ReadFull(r, l.tail, l.tailAt); err != nil {
		return nil, fmt.Errorf("zip: %w", err)
	}
	entries, err := l.list()
	if err != nil {
		return nil, fmt.Errorf("zip: %w", err)
	}
	return entries, nil
}

func (l *lister) list() ([]archive.Entry, error) {
	candidates := l.endRecords()
	if len(candidates) == 0 {
		return nil, malformed("end record")
	}
	var firstErr error
	hasEmpty := false
	for _, cand := range candidates {
		entries, stub, err := l.listCandidate(cand)
		if err != nil {
			if archive.FaultOf(err) == 0 {
				return nil, err
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if len(entries) > 0 || stub == 0 {
			return entries, nil
		}
		hasEmpty = true
	}
	if hasEmpty {
		return nil, nil
	}
	return nil, firstErr
}

func (l *lister) listCandidate(cand endCandidate) ([]archive.Entry, int64, error) {
	l.exact = cand.exact
	dir, err := l.directoryAt(cand.at)
	if err != nil {
		return nil, 0, err
	}
	return l.entries(dir)
}

func malformed(what string) error {
	return archive.Fail(archive.FaultFormat, "malformed ZIP %s", what)
}

func (l *lister) damaged(what string) error {
	fault := archive.FaultBroken
	if !l.exact {
		fault = archive.FaultFormat
	}
	return archive.Fail(fault, "ZIP %s has no signature", what)
}

func (l *lister) holds(off, n int64) bool {
	return off >= 0 && n >= 0 && n <= l.size-off
}

func (l *lister) bytes(off, n int64) ([]byte, error) {
	if off >= l.tailAt {
		return l.tail[off-l.tailAt:][:n], nil
	}
	b := make([]byte, n)
	return b, archive.ReadFull(l.r, b, off)
}

type endCandidate struct {
	at    int64
	exact bool
}

func (l *lister) endRecords() []endCandidate {
	var exact []endCandidate
	fallback := -1
	for i := len(l.tail) - lenEnd; i >= 0; i-- {
		b := l.tail[i:]
		if binary.LittleEndian.Uint32(b) != sigEnd {
			continue
		}
		if lenEnd+int(binary.LittleEndian.Uint16(b[endCommentAt:])) == len(b) {
			exact = append(exact, endCandidate{at: int64(i), exact: true})
			continue
		}
		if fallback < 0 {
			fallback = i
		}
	}
	if len(exact) > 0 {
		return exact
	}
	if fallback >= 0 {
		return []endCandidate{{at: int64(fallback), exact: false}}
	}
	return nil
}

func (l *lister) directoryAt(at int64) (directory, error) {
	b := l.tail[at:]
	at += l.tailAt
	dir := directory{
		disk:   uint64(binary.LittleEndian.Uint16(b[endDiskAt:])),
		count:  uint64(binary.LittleEndian.Uint16(b[endCountAt:])),
		size:   uint64(binary.LittleEndian.Uint32(b[endSizeAt:])),
		offset: uint64(binary.LittleEndian.Uint32(b[endOffsetAt:])),
		end:    at,
	}
	locatorAt := at - lenEnd64Locator
	if !l.holds(locatorAt, lenEnd64Locator) {
		return dir, nil
	}
	locator, err := l.bytes(locatorAt, lenEnd64Locator)
	if err != nil {
		return directory{}, err
	}
	if binary.LittleEndian.Uint32(locator) != sigEnd64Locator {
		return dir, nil
	}
	return l.directory64(locator, locatorAt)
}

func (l *lister) directory64(locator []byte, locatorAt int64) (directory, error) {
	candidates := []int64{locatorAt - lenEnd64}
	disk := uint64(binary.LittleEndian.Uint32(locator[locatorDiskAt:]))
	if at, ok := l.position(disk, binary.LittleEndian.Uint64(locator[locatorOffsetAt:]), 0); ok {
		candidates = []int64{at, locatorAt - lenEnd64}
	}
	for _, at := range candidates {
		if !l.holds(at, lenEnd64) {
			continue
		}
		b, err := l.bytes(at, lenEnd64)
		if err != nil {
			return directory{}, err
		}
		if binary.LittleEndian.Uint32(b) == sigEnd64 {
			return directory{
				disk:   uint64(binary.LittleEndian.Uint32(b[end64DiskAt:])),
				count:  binary.LittleEndian.Uint64(b[end64CountAt:]),
				size:   binary.LittleEndian.Uint64(b[end64SizeAt:]),
				offset: binary.LittleEndian.Uint64(b[end64OffsetAt:]),
				end:    at,
			}, nil
		}
	}
	return directory{}, malformed("ZIP64 end record")
}

func (l *lister) position(disk, offset uint64, stub int64) (int64, bool) {
	off, ok := archive.Int64(offset)
	if !ok || disk >= uint64(len(l.starts)) || off > l.size-l.starts[disk]-stub {
		return 0, false
	}
	return l.starts[disk] + stub + off, true
}

type header struct {
	entry      int
	at, packed int64
}

func (l *lister) entries(dir directory) ([]archive.Entry, int64, error) {
	declared, placed := l.position(dir.disk, dir.offset, 0)
	size, fits := archive.Int64(dir.size)
	if !placed || !fits || size > dir.end || size > maxCentral {
		return nil, 0, malformed("central directory")
	}
	at := dir.end - size
	stub := at - declared
	if stub < 0 {
		return nil, 0, archive.Fail(archive.FaultFormat, "ZIP central directory is before its declared offset")
	}
	l.exact = l.exact && stub == 0
	b, err := l.bytes(at, size)
	if err != nil {
		return nil, 0, err
	}
	entries, headers, err := l.central(b, dir.count, stub)
	if err != nil {
		return nil, 0, err
	}
	return entries, stub, l.locate(entries, headers)
}

func (l *lister) locate(entries []archive.Entry, headers []header) error {
	mapper := iter.Mapper[header, error]{MaxGoroutines: parallel}
	return archive.First(mapper.Map(headers, func(h *header) error { return l.locateOne(&entries[h.entry], *h) }))
}

func (l *lister) locateOne(e *archive.Entry, h header) error {
	if !l.holds(h.at, lenLocal) {
		return malformed(fmt.Sprintf("position of %q", e.Path))
	}
	b, err := l.bytes(h.at, lenLocal)
	if err != nil {
		return err
	}
	if binary.LittleEndian.Uint32(b) != sigLocal {
		return l.damaged(fmt.Sprintf("local header of %q", e.Path))
	}
	data := h.at + lenLocal + int64(binary.LittleEndian.Uint16(b[localNameAt:])) +
		int64(binary.LittleEndian.Uint16(b[localExtraAt:]))
	if !l.holds(data, h.packed) {
		return archive.Fail(archive.FaultFormat, "ZIP data of %q is past the end", e.Path)
	}
	e.Ranges = []archive.Range{{Offset: data, Length: h.packed}}
	return nil
}
