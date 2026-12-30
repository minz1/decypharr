package usenet

import (
	"context"
	"path"
	"strings"
	"sync"

	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
)

type postedFile struct {
	order    int
	name     string
	groups   []string
	segments []manifest.Segment
	encoded  int64
	fault    string

	kind   FileKind
	magic  signature
	head   *nntp.YencMetadata
	prefix []byte
	answer nntp.Answer
}

const (
	yencDecodedPercent = 97
	wholePercent       = 100
)

func (f *postedFile) size() int64 {
	if f.head != nil && f.head.Size > 0 {
		return f.head.Size
	}
	return f.encoded * yencDecodedPercent / wholePercent
}

func postedFiles(files []manifest.File) []*postedFile {
	out := make([]*postedFile, 0, len(files))
	for i, file := range files {
		posted := &postedFile{
			order:    i,
			name:     cleanName(file.Filename),
			groups:   file.Groups,
			segments: file.Segments,
			encoded:  file.Bytes,
			fault:    numberingFault(file),
		}
		out = append(out, posted)
	}
	return out
}

func numberingFault(file manifest.File) string {
	switch {
	case len(file.Segments) == 0:
		return "a posted file has no segments"
	case file.Repeated || file.Rewritten:
		return "the NZB numbers its segments ambiguously"
	case file.Segments[0].Number != 1:
		return "the NZB segment numbers do not start at the beginning"
	}
	for i, segment := range file.Segments {
		if segment.Number != i+1 {
			return "the NZB segment numbers are not contiguous"
		}
		if segment.MessageID == "" {
			return "a segment has no message ID"
		}
	}
	return ""
}

func cleanName(name string) string {
	name = strings.Trim(strings.ReplaceAll(name, `\`, "/"), `"' `)
	if name == "" {
		return ""
	}
	return utils.PathElement(strings.TrimSpace(utils.RemoveInvalidChars(path.Base(name))), "")
}

func postedName(subject, yenc string) string {
	if _, volumed := parseVolume(subject); volumed {
		return subject
	}
	switch {
	case extension(yenc) != "":
		return yenc
	case extension(subject) != "" || yenc == "":
		return subject
	}
	return yenc
}

func fetchless(file *postedFile, rules Rules) bool {
	if len(file.segments) == 0 || rules.skipsSample(file.name) {
		return true
	}
	if vol, volumed := parseVolume(file.name); volumed && vol.continuation() && vol.kind != KindUnknown {
		return true
	}
	return serviceKind(file.name) != KindUnknown
}

func serviceKind(name string) FileKind {
	switch extension(name) {
	case "par2":
		return KindPAR2
	case "nfo", "sfv":
		return KindNFO
	}
	return KindUnknown
}

func (r *run) sniff(ctx context.Context, files []manifest.File) []*postedFile {
	posted := postedFiles(files)
	var wg sync.WaitGroup
	for _, file := range posted {
		if fetchless(file, r.rules) {
			continue
		}
		wg.Go(func() { r.readHead(ctx, file) })
	}
	wg.Wait()
	for _, file := range posted {
		file.kind = classify(file)
		if unresolvedPlain(file, r.rules) {
			file.kind = KindUnknown
		}
	}
	return posted
}

// unresolvedPlain reports whether a file's header probe failed transiently and
// its subject-derived name alone would be refused by the extension filter. The
// subject may be an obfuscated fallback, so the refusal is not evidence: the
// file stays unknown and the release is retried instead of being rejected.
func unresolvedPlain(file *postedFile, rules Rules) bool {
	if file.kind != KindPlain || file.head != nil || file.answer.Kind() != nntp.AnswerFailed {
		return false
	}
	if _, volumed := parseVolume(file.name); volumed {
		return false
	}
	return rules.refusal(file.name, 0) == refusedExtension
}

func (r *run) readHead(ctx context.Context, file *postedFile) {
	file.answer = nntp.Failed()
	defer func() { _ = recover() }()
	article, answer, err := r.session.fetch(ctx, file.segments[0].MessageID)
	file.answer = answer
	if err != nil || answer.Kind() != nntp.AnswerFound {
		return
	}
	metadata := article.Meta
	metadata.Snippet = nil
	file.head = &metadata
	file.prefix = append([]byte(nil), article.Data[:min(len(article.Data), sniffBytes)]...)
	file.name = postedName(file.name, cleanName(metadata.Name))
}

func classify(file *postedFile) FileKind {
	vol, volumed := parseVolume(file.name)
	if volumed && vol.continuation() && vol.kind != KindUnknown {
		return vol.kind
	}
	if sig, found := sniffMagic(file.prefix); found {
		switch {
		case sig.ext == extEPUB:
			file.magic = sig
			return KindPlain
		case sig.kind == KindPAR2:
			return KindPAR2
		case documentContainer(extension(file.name)):
			return KindPlain
		case sig.kind.archive():
			file.magic = sig
			return sig.kind
		case !volumed:
			file.magic = sig
			return sig.kind
		}
	}
	if volumed {
		return vol.kind
	}
	if kind := serviceKind(file.name); kind != KindUnknown {
		return kind
	}
	if ext := extension(file.name); ext != "" && !digits(ext) {
		return KindPlain
	}
	return KindUnknown
}
