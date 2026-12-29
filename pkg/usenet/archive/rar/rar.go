package rar

import (
	"cmp"
	"fmt"
	"io"
	"slices"

	"github.com/sourcegraph/conc/iter"

	"github.com/sirrobot01/decypharr/internal/crypto"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

const (
	magic = "Rar!\x1a\x07"
	sig4  = magic + "\x00"
	sig5  = magic + "\x01\x00"

	maxStub  = 2 << 20
	parallel = 16
	maxParts = 1 << 18

	smallSet        = 5
	thirds          = 3
	twoByteVolume   = 128
	threeByteVolume = 16384
)

type volume struct {
	v5    bool
	num   int
	parts []part
}

type part struct {
	path      string
	off, n    int64
	size      int64
	before    bool
	after     bool
	dir       bool
	stored    bool
	encrypted bool
	refused   bool
	verified  bool
	crc       uint32
	summed    bool
	aes       *archive.AES
}

func (v *volume) add(p part) error {
	if len(v.parts) >= maxParts {
		return malformed("file count")
	}
	v.parts = append(v.parts, p)
	return nil
}

type lister struct {
	r        io.ReaderAt
	vols     []archive.Volume
	starts   []int64
	password string

	keys5 memo[key5, *crypto.DerivedKeys]
	keys4 memo[[salt4Size]byte, archive.AES]
}

func List(r io.ReaderAt, vols []archive.Volume, password string) ([]archive.Entry, error) {
	if len(vols) == 0 {
		return nil, archive.Fail(archive.FaultFormat, "rar: no volumes")
	}
	starts, _, err := archive.Starts(vols)
	if err != nil {
		return nil, fmt.Errorf("rar: %w", err)
	}
	l := &lister{r: r, vols: vols, starts: starts, password: password}
	vs := make([]*volume, len(vols))
	if err = l.parse(vs, samples(len(vols))); err != nil {
		return nil, err
	}
	if !l.infer(vs) {
		if err = l.parse(vs, unparsed(vs)); err != nil {
			return nil, err
		}
	}
	return merge(vs)
}

func samples(n int) []int {
	if n <= smallSet {
		return unparsed(make([]*volume, n))
	}
	middle := n - thirds
	picks := []int{0, 1, 2 + middle/thirds, 2 + 2*middle/thirds, n - 1}
	for _, boundary := range []int{twoByteVolume, threeByteVolume} {
		if boundary < n-1 {
			picks = append(picks, boundary)
		}
	}
	slices.Sort(picks)
	return slices.Compact(picks)
}

func unparsed(vs []*volume) []int {
	rest := make([]int, 0, len(vs))
	for i, v := range vs {
		if v == nil {
			rest = append(rest, i)
		}
	}
	return rest
}

func (l *lister) parse(vs []*volume, idx []int) error {
	mapper := iter.Mapper[int, error]{MaxGoroutines: parallel}
	return archive.First(mapper.Map(idx, func(i *int) error {
		if vs[*i] != nil {
			return nil
		}
		v, err := l.volume(*i)
		if err != nil {
			return fmt.Errorf("rar: volume %q: %w", l.vols[*i].Name, err)
		}
		vs[*i] = v
		return nil
	}))
}

func (l *lister) volume(i int) (*volume, error) {
	c := &cursor{r: l.r, base: l.starts[i], size: l.vols[i].Size}
	v5, pos, err := signature(c, i == 0)
	if err != nil {
		return nil, err
	}
	if v5 {
		return l.volume5(c, pos)
	}
	v, err := l.volume4(c, pos)
	if err != nil {
		return nil, err
	}
	v.num = i
	return v, nil
}

func signature(c *cursor, stub bool) (bool, int64, error) {
	v5, n, err := signatureAt(c, 0)
	if err != nil || n > 0 {
		return v5, n, err
	}
	if !stub {
		return false, 0, archive.Fail(archive.FaultFormat, "no RAR signature")
	}
	section := io.NewSectionReader(c.r, c.base, c.size)
	limit := min(maxStub, c.size)
	at, err := archive.Scan(section, limit, []byte(magic), func(off int64) (bool, error) {
		var matchErr error
		v5, n, matchErr = signatureAt(c, off)
		return n > 0, matchErr
	})
	if err != nil {
		return false, 0, err
	}
	if at < 0 {
		return false, 0, archive.Fail(archive.FaultFormat, "no RAR signature")
	}
	return v5, at + n, nil
}

func signatureAt(c *cursor, off int64) (bool, int64, error) {
	if c.size-off < int64(len(sig5)) {
		return false, 0, nil
	}
	b, err := c.bytes(off, len(sig5))
	switch {
	case err != nil:
		return false, 0, err
	case string(b) == sig5:
		return true, int64(len(sig5)), nil
	case string(b[:len(sig4)]) == sig4:
		return false, int64(len(sig4)), nil
	}
	return false, 0, nil
}

func (l *lister) infer(vs []*volume) bool {
	if !slices.Contains(vs, nil) {
		return true
	}
	if !oneFileThrough(vs) {
		return false
	}
	inferred, ok := l.predict(vs)
	if !ok {
		return false
	}
	for i, v := range vs {
		if v == nil {
			vs[i] = &volume{v5: vs[0].v5, num: i, parts: []part{inferred[i]}}
		}
	}
	return true
}

func oneFileThrough(vs []*volume) bool {
	first, second, last := vs[0], vs[1], vs[len(vs)-1]
	if len(first.parts) == 0 || len(second.parts) != 1 || len(last.parts) == 0 {
		return false
	}
	head, ref, tail := first.parts[len(first.parts)-1], second.parts[0], last.parts[0]
	if !head.after || !ref.before || !ref.after || !tail.before {
		return false
	}
	if head.path != ref.path || tail.path != ref.path {
		return false
	}
	for i, v := range vs {
		if v != nil && (v.v5 != first.v5 || v.num != i) {
			return false
		}
	}
	return true
}

func (l *lister) predict(vs []*volume) ([]part, bool) {
	inferred := make([]part, len(vs))
	ref, refStart := vs[1].parts[0], l.starts[1]
	for i := 2; i < len(vs)-1; i++ {
		if l.vols[i].Size != l.vols[1].Size {
			return nil, false
		}
		want := ref
		want.off += l.starts[i] - refStart
		if vs[i] == nil {
			inferred[i] = want
			continue
		}
		if len(vs[i].parts) != 1 {
			return nil, false
		}
		got := vs[i].parts[0]
		got.aes, got.crc, got.summed = want.aes, want.crc, want.summed
		if (i == twoByteVolume || i == threeByteVolume) && got.off+got.n == want.off+want.n {
			want.off, want.n = got.off, got.n
			ref, refStart = got, l.starts[i]
		}
		if got != want {
			return nil, false
		}
	}
	return inferred, true
}

func merge(vs []*volume) ([]archive.Entry, error) {
	ordered := slices.Clone(vs)
	slices.SortStableFunc(ordered, func(a, b *volume) int { return cmp.Compare(a.num, b.num) })

	var entries []archive.Entry
	open := map[string]int{}
	for _, v := range ordered {
		if v.v5 != vs[0].v5 {
			return nil, archive.Fail(archive.FaultFormat, "rar: volumes mix RAR4 and RAR5")
		}
		for _, p := range v.parts {
			entries = addPart(entries, open, p)
		}
	}
	for i := range entries {
		if entries[i].Size < 0 {
			entries[i].Size = packedSize(entries[i].Ranges)
		}
	}
	return entries, nil
}

func addPart(entries []archive.Entry, open map[string]int, p part) []archive.Entry {
	if p.dir {
		return entries
	}
	data := archive.Range{Offset: p.off, Length: p.n}
	if p.before {
		if i, ok := open[p.path]; ok {
			entries[i].Ranges = append(entries[i].Ranges, data)
		}
		return entries
	}
	open[p.path] = len(entries)
	entry := archive.Entry{
		Path:      p.path,
		Size:      p.size,
		Ranges:    []archive.Range{data},
		Stored:    p.stored,
		Encrypted: p.encrypted,
		AES:       p.aes,
		Refused:   p.refused,
		Verified:  p.verified,
	}
	if p.summed && !p.after {
		entry.CRC = &p.crc
	}
	return append(entries, entry)
}

func packedSize(ranges []archive.Range) int64 {
	var size int64
	for _, r := range ranges {
		size += r.Length
	}
	return size
}
