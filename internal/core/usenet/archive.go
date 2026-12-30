package usenet

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/usenet/gate"
	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive/rar"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive/sevenzip"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive/zip"
)

const (
	maxArchiveDepth = 4

	lockedRelease     = "password-protected without a usable password"
	compressedRelease = "the archive stores the release compressed"
	unreadableArchive = "unreadable archive"
	unscreenedRelease = "articles are missing and the archive content could not be checked"
)

type archiveLevel struct {
	kind    FileKind
	spans   []archive.Range
	volumes []archive.Volume
	depth   int
}

type contents struct {
	files      []meta.File
	locked     bool
	compressed bool
}

type nested struct {
	kind  FileKind
	stem  string
	parts []nestedPart
}

type nestedPart struct {
	volume volume
	name   string
	spans  []archive.Range
}

type listing struct {
	base      *articleReader
	rules     Rules
	passwords []string
	contents  contents
	partial   bool
}

func (r *run) probeArchive(ctx context.Context, c *candidate) finding {
	ev := &evidence{}
	set, ok := r.volumes(ctx, ev, c)
	if !ok {
		result, answer, _ := ev.failure()
		return c.blocked(result, answer)
	}
	base := &articleReader{
		ctx: ctx, session: r.session, evidence: ev, layout: set.layout, label: c.label(), cut: set.layout.size(),
	}
	list := &listing{base: base, rules: r.rules, passwords: r.passwords}
	var err error
	if !set.truncated {
		err = list.open(c, set)
	}
	if result, answer, failed := ev.failure(); failed {
		if result.Status() != gate.StatusArticlesMissing {
			return c.blocked(result, answer)
		}
		if set.truncated || err != nil {
			return r.screenPrefix(c, set, base, err)
		}
	}
	switch {
	case archive.FaultOf(err) == archive.FaultPassword:
		return c.rejected(lockedRelease)
	case err != nil:
		return c.rejected(unreadableArchive + ": " + err.Error())
	}
	found := r.outputs(c, list.contents)
	if found.excluded || found.gate.Status() != gate.StatusPass {
		return found
	}
	r.statLast(ctx, ev, c.files[len(c.files)-1].postedFile)
	if result, answer, failed := ev.failure(); failed {
		return c.blocked(result, answer)
	}
	return found
}

func (r *run) screenPrefix(c *candidate, set volumeSet, base *articleReader, err error) finding {
	if c.kind == KindRAR {
		volumes := set.before(base.cut)
		list := &listing{base: base, rules: r.rules, passwords: r.passwords, partial: true}
		var size int64
		for _, volume := range volumes {
			size += volume.Size
		}
		err = list.list(archiveLevel{kind: c.kind, spans: []archive.Range{{Length: size}}, volumes: volumes})
		result, answer, _ := base.evidence.failure()
		if result.Status() != gate.StatusArticlesMissing {
			return c.blocked(result, answer)
		}
		if err == nil {
			switch found := r.outputs(c, list.contents); {
			case found.gate.Status() == gate.StatusRejected:
				return c.faulted(found.gate.Reason())
			case !found.excluded:
				return c.blocked(result, answer)
			}
		}
	}
	if archive.FaultOf(err) == archive.FaultPassword {
		return c.rejected(lockedRelease)
	}
	return c.faulted(unscreenedRelease)
}

func (l *listing) open(c *candidate, set volumeSet) error {
	size := set.layout.size()
	if c.kind == KindZIP && len(set.volumes) > 1 {
		spanned := c.files[0].volume.style == styleSpanned
		problem, err := splitZIPProblem(l.base, set, spanned)
		if err != nil {
			return err
		}
		if problem != "" {
			return errors.New(problem)
		}
	}
	return l.list(archiveLevel{kind: c.kind, spans: []archive.Range{{Length: size}}, volumes: set.volumes})
}

func listEntries(kind FileKind, reader io.ReaderAt, volumes []archive.Volume, password string) (
	[]archive.Entry, error,
) {
	switch kind {
	case KindRAR:
		return rar.List(reader, volumes, password)
	case KindSevenZip:
		return sevenzip.List(reader, volumes, password)
	case KindZIP:
		return zip.List(reader, volumes, password)
	case KindUnknown, KindPlain, KindPAR2, KindNFO:
	}
	return nil, fmt.Errorf("unsupported archive kind %s", kind)
}

type opened struct {
	entries  []archive.Entry
	password string
	trust    keyTrust
	err      error
}

func (l *listing) openWith(level archiveLevel, reader io.ReaderAt, password string) opened {
	out := opened{password: password, trust: keySettled}
	out.entries, out.err = listEntries(level.kind, reader, level.volumes, password)
	if out.err != nil {
		if archive.FaultOf(out.err) == archive.FaultPassword {
			out.trust = keyRejected
		}
		return out
	}
	out.trust, out.err = trustOf(reader, out.entries, l.rules)
	return out
}

func (l *listing) unlock(level archiveLevel, reader io.ReaderAt) opened {
	candidates := l.passwords
	if len(candidates) == 0 {
		candidates = []string{""}
	}
	best := l.openWith(level, reader, candidates[0])
	for _, password := range candidates[1:] {
		if best.trust == keySettled {
			break
		}
		if next := l.openWith(level, reader, password); next.trust > best.trust {
			best = next
		}
	}
	return best
}

func (l *listing) list(level archiveLevel) error {
	reader := spanReader{base: l.base, spans: level.spans}
	found := l.unlock(level, reader)
	if found.trust == keyWrong || found.trust == keyUnproven {
		return archive.Fail(archive.FaultPassword, "the password does not open the archive")
	}
	if found.err != nil {
		return found.err
	}
	var inner []*nested
	for _, entry := range found.entries {
		var err error
		if inner, err = l.take(level, entry, found.password, inner); err != nil {
			return err
		}
	}
	for _, set := range inner {
		if level.depth+1 >= maxArchiveDepth {
			return errors.New("the archives are nested too deeply")
		}
		if err := l.list(set.level(level.depth + 1)); err != nil {
			return err
		}
	}
	return nil
}

func entryPath(name string) string {
	name = strings.TrimLeft(strings.TrimSpace(name), "./")
	if name == "" {
		return ""
	}
	return strings.Trim(path.Clean(strings.ReplaceAll(name, `\`, "/")), "/")
}

func entryName(name string) string { return path.Base(entryPath(name)) }

func (r Rules) wantsEntry(name string, size int64) bool {
	if vol, volumed := parseVolume(name); volumed && vol.kind.archive() {
		return true
	}
	return r.refusal(name, size) == ""
}

func (l *listing) take(level archiveLevel, entry archive.Entry, password string, inner []*nested) (
	[]*nested, error,
) {
	internal := entryPath(entry.Path)
	if internal == "" || entry.Size <= 0 {
		return inner, nil
	}
	name := path.Base(internal)
	switch {
	case !entry.Stored:
		l.contents.compressed = l.contents.compressed || l.rules.wantsEntry(name, entry.Size)
		return inner, nil
	case !entry.Streamable():
		l.contents.locked = l.contents.locked || l.rules.wantsEntry(name, entry.Size)
		return inner, nil
	}
	spans, ok := compose(level.spans, entry.Ranges)
	if !ok || total(spans) == 0 {
		return inner, errors.New("an entry cannot be mapped to articles")
	}
	if l.partial {
		if vol, volumed := parseVolume(name); !volumed || !vol.kind.archive() || entry.Encrypted {
			l.contents.files = append(l.contents.files, meta.File{Name: name, Size: entry.Size})
		}
		return inner, nil
	}
	if vol, volumed := parseVolume(name); volumed && vol.kind.archive() && !entry.Encrypted {
		return nest(inner, vol, nestedPart{volume: vol, name: name, spans: spans}), nil
	}
	segments, located, ok := l.base.layout.slice(spans)
	if !ok {
		return inner, errors.New("an entry cannot be mapped to articles")
	}
	if located < entry.Size {
		if l.rules.wantsEntry(name, entry.Size) {
			return inner, errors.New("the archive is cut short")
		}
		return inner, nil
	}
	file := meta.File{
		Name:         utils.PathElement(utils.RemoveInvalidChars(name), "file"),
		InternalPath: internal,
		Size:         entry.Size,
		Type:         fileType(level.kind),
		Password:     password,
		Stored:       true,
		Encrypted:    entry.Encrypted,
		Segments:     segments,
	}
	if entry.AES != nil {
		file.EncryptionKey, file.EncryptionIV = entry.AES.Key, entry.AES.IV
	}
	l.contents.files = append(l.contents.files, file)
	return inner, nil
}

func nest(inner []*nested, vol volume, part nestedPart) []*nested {
	stem := strings.ToLower(vol.stem)
	at := slices.IndexFunc(inner, func(n *nested) bool { return n.kind == vol.kind && n.stem == stem })
	if at < 0 {
		at = len(inner)
		inner = append(inner, &nested{kind: vol.kind, stem: stem})
	}
	inner[at].parts = append(inner[at].parts, part)
	return inner
}

func (n *nested) level(depth int) archiveLevel {
	slices.SortStableFunc(n.parts, func(a, b nestedPart) int { return a.volume.order - b.volume.order })
	level := archiveLevel{kind: n.kind, depth: depth}
	for _, part := range n.parts {
		level.spans = append(level.spans, part.spans...)
		level.volumes = append(level.volumes, archive.Volume{Name: part.name, Size: total(part.spans)})
	}
	return level
}

func fileType(kind FileKind) meta.FileType {
	switch kind {
	case KindRAR:
		return meta.TypeRAR
	case KindSevenZip:
		return meta.TypeSevenZip
	case KindZIP:
		return meta.TypeZIP
	case KindUnknown, KindPlain, KindPAR2, KindNFO:
	}
	return meta.TypeMedia
}

func (r *run) outputs(c *candidate, found contents) finding {
	sole := c.sole && len(found.files) == 1
	files := slices.DeleteFunc(found.files, func(f meta.File) bool { return r.rules.refusal(f.Name, f.Size) != "" })
	if sole && len(files) == 1 {
		files[0].Name = soleOutputName(c.name, path.Ext(files[0].Name))
		if r.rules.refusal(files[0].Name, files[0].Size) != "" {
			files = nil
		}
	}
	switch {
	case len(files) > 0:
		groups := c.groups()
		for i := range files {
			files[i].Groups = groups
		}
		return c.passed(files...)
	case found.locked:
		return c.rejected(lockedRelease)
	case found.compressed:
		return c.rejected(compressedRelease)
	}
	return finding{candidate: c.label(), gate: gate.Pass(), excluded: true}
}
