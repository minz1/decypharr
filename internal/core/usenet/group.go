package usenet

import (
	"cmp"
	"path/filepath"
	"slices"
	"strings"
)

type member struct {
	*postedFile

	volume volume
}

type candidate struct {
	kind  FileKind
	base  string
	files []member
	fault string
	doubt string

	name string
	sole bool
}

func (c *candidate) order() int {
	order := c.files[0].order
	for _, file := range c.files[1:] {
		order = min(order, file.order)
	}
	return order
}

func (c *candidate) label() string { return c.files[0].name }

func (c *candidate) size() int64 {
	var total int64
	for _, file := range c.files {
		total += file.size()
	}
	return total
}

type groupKey struct {
	kind FileKind
	base string
	own  int
}

func identify(file *postedFile) (groupKey, volume) {
	key := groupKey{kind: file.kind, base: strings.ToLower(file.name)}
	vol, volumed := parseVolume(file.name)
	if volumed && (vol.style == styleNumbered || vol.kind == file.kind) &&
		(file.kind.archive() || file.kind == KindPlain && vol.style == styleNumbered) {
		if vol.style == styleNumbered {
			key.base = splitSet(file.name)
		} else {
			key.base = strings.ToLower(vol.stem)
		}
		return key, vol
	}
	if !file.kind.archive() {
		key.own = file.order + 1
	}
	return key, volume{}
}

func splitSet(name string) string {
	return strings.ToLower(strings.TrimSuffix(name, filepath.Ext(name)))
}

func adoptSplitKinds(files []*postedFile) {
	heads := map[string]FileKind{}
	for _, file := range files {
		vol, volumed := parseVolume(file.name)
		if volumed && vol.style == styleNumbered && !vol.continuation() && file.kind.archive() {
			heads[splitSet(file.name)] = file.kind
		}
	}
	for _, file := range files {
		vol, volumed := parseVolume(file.name)
		if !volumed || vol.style != styleNumbered || !vol.continuation() {
			continue
		}
		if kind, found := heads[splitSet(file.name)]; found {
			file.kind = kind
		}
	}
}

func group(files []*postedFile) []*candidate {
	adoptSplitKinds(files)
	byKey := map[groupKey]*candidate{}
	plainNames := map[string][]*candidate{}
	var out []*candidate
	for _, file := range files {
		key, vol := identify(file)
		found, exists := byKey[key]
		if !exists {
			found = &candidate{kind: key.kind, base: key.base}
			byKey[key] = found
			out = append(out, found)
			if key.kind == KindPlain {
				plainNames[key.base] = append(plainNames[key.base], found)
			}
		}
		found.files = append(found.files, member{postedFile: file, volume: vol})
	}
	for _, same := range plainNames {
		for _, c := range same {
			if len(same) > 1 {
				c.doubt = "two posted files share the name"
			}
		}
	}
	out = claimSevenZipVolumes(mergeObfuscatedRAR(out))
	for _, c := range out {
		c.arrange()
	}
	slices.SortFunc(out, func(a, b *candidate) int { return cmp.Compare(a.order(), b.order()) })
	return out
}

func (c *candidate) arrange() {
	slices.SortStableFunc(c.files, func(a, b member) int {
		return cmp.Or(cmp.Compare(a.volume.order, b.volume.order), cmp.Compare(a.order, b.order))
	})
	c.fault = c.layoutFault()
}

func (c *candidate) layoutFault() string {
	for _, file := range c.files {
		if file.fault != "" {
			return file.fault
		}
	}
	if c.kind != KindPlain && !c.kind.archive() {
		return ""
	}
	for i, file := range c.files[1:] {
		if previous := c.files[i].volume; previous.style != 0 && previous == file.volume {
			return "two posted files claim the same volume"
		}
	}
	first, last := c.files[0].volume, c.files[len(c.files)-1].volume
	switch {
	case c.kind == KindPlain && first.style == styleNumbered:
		for i, file := range c.files {
			if file.volume.order != first.order+i || first.order > 1 {
				return "a split file is missing a part"
			}
		}
	case c.kind == KindZIP && first.style == styleSpanned && last.style != styleClosing:
		return "the split ZIP has no closing volume"
	}
	return ""
}
