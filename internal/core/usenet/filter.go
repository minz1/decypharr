package usenet

import (
	"cmp"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/utils"
)

type screening struct {
	kept       []*candidate
	samples    []*candidate
	unreadable []*candidate
	dead       []*candidate
	identified bool
}

func (s *screening) add(c *candidate, rules Rules) {
	switch c.kind {
	case KindPAR2, KindNFO:
	case KindRAR, KindSevenZip, KindZIP:
		s.identified = true
		if rules.skipsSample(c.base) ||
			slices.ContainsFunc(c.files, func(m member) bool { return rules.skipsSample(m.name) }) {
			s.samples = append(s.samples, c)
			return
		}
		s.kept = append(s.kept, c)
	case KindPlain:
		s.identified = true
		c.name = plainName(c, rules)
		if rules.refusal(c.name, c.size()) == "" {
			s.kept = append(s.kept, c)
		}
	case KindUnknown:
		s.addUnidentified(c, rules)
	}
}

func (s *screening) addUnidentified(c *candidate, rules Rules) {
	file := c.files[0]
	switch {
	case file.head != nil || rules.skipsSample(file.name):
	case file.answer.Kind() == nntp.AnswerMissing:
		s.dead = append(s.dead, c)
	default:
		s.unreadable = append(s.unreadable, c)
	}
}

func screen(candidates []*candidate, rules Rules, release string) []*candidate {
	var s screening
	for _, c := range candidates {
		s.add(c, rules)
	}
	kept := s.kept
	if len(kept) == 0 {
		kept = s.samples
	}
	if !s.identified {
		kept = s.dead
	}
	kept = append(kept, s.unreadable...)
	slices.SortStableFunc(kept, func(a, b *candidate) int { return cmp.Compare(a.order(), b.order()) })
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

func releaseName(filename string, metadata map[string]string) string {
	name := strings.TrimSuffix(filename, filepath.Ext(filename))
	name = cmp.Or(name, metadata["Name"], metadata["name"], metadata["title"])
	return utils.PathElement(utils.RemoveInvalidChars(name), "release")
}
