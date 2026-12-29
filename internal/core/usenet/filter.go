package usenet

import (
	"cmp"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/utils"
)

func admits(c *candidate, rules Rules) bool {
	switch c.kind {
	case KindRAR, KindSevenZip, KindZIP:
		return !rules.skipsSample(c.base) &&
			!slices.ContainsFunc(c.files, func(m member) bool { return rules.skipsSample(m.name) })
	case KindPlain:
		c.name = plainName(c, rules)
		return rules.refusal(c.name, c.size()) == ""
	case KindUnknown:
		file := c.files[0]
		return file.head == nil && !rules.skipsSample(file.name) && file.answer.Kind() != nntp.AnswerMissing
	case KindPAR2, KindNFO:
	}
	return false
}

func screen(candidates []*candidate, rules Rules, release string) []*candidate {
	var kept []*candidate
	for _, c := range candidates {
		if admits(c, rules) {
			kept = append(kept, c)
		}
	}
	if len(kept) != 1 {
		return kept
	}
	only := kept[0]
	only.sole = true
	if only.kind.archive() {
		only.name = release
	}
	if only.kind == KindPlain {
		only.name = soleOutputName(release, filepath.Ext(only.name))
		if rules.refusal(only.name, only.size()) != "" {
			return nil
		}
	}
	return kept
}

func plainName(c *candidate, rules Rules) string {
	file := c.files[0]
	if file.volume.style == styleNumbered {
		return file.volume.stem
	}
	current := extension(file.name)
	sig := file.magic
	if sig.ext == "" || current == sig.ext || slices.Contains(sig.family, current) || rules.knows(current) {
		return file.name
	}
	return file.name + "." + sig.ext
}

func soleOutputName(release, ext string) string {
	if strings.EqualFold(filepath.Ext(release), ext) {
		return release
	}
	return release + ext
}

const nzbExtension = ".nzb"

func releaseName(filename string, metadata map[string]string) string {
	name := filename
	if strings.EqualFold(filepath.Ext(name), nzbExtension) {
		name = name[:len(name)-len(nzbExtension)]
	}
	name = cmp.Or(name, metadata["Name"], metadata["name"], metadata["title"])
	return utils.PathElement(utils.RemoveInvalidChars(name), "release")
}
