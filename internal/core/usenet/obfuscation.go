package usenet

import (
	"cmp"
	"encoding/binary"
	"hash/crc32"
	"math"
	"slices"
	"strings"
	"unicode"
)

const obfuscatedLength = 12

func mergeObfuscatedRAR(candidates []*candidate) []*candidate {
	var singles []*candidate
	for _, c := range candidates {
		if c.kind == KindRAR && len(c.files) == 1 {
			singles = append(singles, c)
		}
	}
	if len(singles) < 2 || distinctArchives(singles) {
		return candidates
	}
	merged := singles[0]
	for _, c := range singles[1:] {
		file := c.files[0]
		file.volume = volume{}
		merged.files = append(merged.files, file)
	}
	merged.files[0].volume = volume{}
	return slices.DeleteFunc(candidates, func(c *candidate) bool {
		return c != merged && slices.Contains(singles, c)
	})
}

func distinctArchives(singles []*candidate) bool {
	families := map[string]bool{}
	readable := 0
	for _, c := range singles {
		vol, volumed := parseVolume(c.files[0].name)
		if !volumed || vol.kind != KindRAR || obfuscated(vol.stem) {
			continue
		}
		readable++
		families[strings.ToLower(vol.stem)] = true
	}
	return len(families) > 1 || readable > 0 && readable < len(singles)
}

func obfuscated(stem string) bool {
	if len(stem) < obfuscatedLength {
		return false
	}
	var digit, upper, lower bool
	for _, r := range stem {
		if r > unicode.MaxASCII || !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return false
		}
		digit = digit || unicode.IsDigit(r)
		upper = upper || unicode.IsUpper(r)
		lower = lower || unicode.IsLower(r)
	}
	return digit || upper && lower
}

const (
	sevenZipStartSize = 32
	sevenZipCRCAt     = 8
	sevenZipOffsetAt  = 12
	sevenZipSizeAt    = 20
)

func sevenZipLength(head []byte) (int64, bool) {
	if len(head) < sevenZipStartSize || crc32.ChecksumIEEE(head[sevenZipOffsetAt:sevenZipStartSize]) !=
		binary.LittleEndian.Uint32(head[sevenZipCRCAt:]) {
		return 0, false
	}
	offset := binary.LittleEndian.Uint64(head[sevenZipOffsetAt:])
	size := binary.LittleEndian.Uint64(head[sevenZipSizeAt:])
	const limit = math.MaxInt64 / 4
	if offset > limit || size > limit {
		return 0, false
	}
	return sevenZipStartSize + int64(offset) + int64(size), true
}

func claimSevenZipVolumes(candidates []*candidate) []*candidate {
	var spare []*candidate
	for _, c := range candidates {
		if c.kind == KindUnknown && c.files[0].head != nil && extension(c.files[0].name) == "" {
			spare = append(spare, c)
		}
	}
	claimed := map[*candidate]bool{}
	for _, c := range candidates {
		if c.kind != KindSevenZip {
			continue
		}
		for _, taken := range missingVolumes(c, spare, claimed) {
			claimed[taken] = true
			file := taken.files[0]
			file.volume = volume{}
			c.files = append(c.files, file)
		}
	}
	return slices.DeleteFunc(candidates, func(c *candidate) bool { return claimed[c] })
}

func missingVolumes(c *candidate, spare []*candidate, claimed map[*candidate]bool) []*candidate {
	first := slices.MinFunc(c.files, func(a, b member) int { return cmp.Compare(a.order, b.order) })
	total, readable := sevenZipLength(first.prefix)
	var covered int64
	for _, file := range c.files {
		readable = readable && file.head != nil
		if file.head != nil {
			covered += file.head.Size
		}
	}
	if !readable {
		return nil
	}
	var taken []*candidate
	for _, next := range spare {
		if covered >= total {
			break
		}
		if claimed[next] || next.order() < first.order {
			continue
		}
		taken = append(taken, next)
		covered += next.files[0].head.Size
	}
	if covered != total {
		return nil
	}
	return taken
}
