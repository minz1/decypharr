package parser

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
)

func bare430() error {
	return &nntp.Error{Type: nntp.ErrorTypeArticleNotFound, Code: 430, Message: "no such article"}
}

func proven430() error {
	return answering(nntp.AnswerMissing, fmt.Errorf("%w: %w", nntp.ErrAllProvidersFailed, bare430()))
}

type scriptSource struct {
	headerSource

	tb     testing.TB
	header func(id string) (*nntp.YencMetadata, error)
	stat   func(id string) error
}

func (s scriptSource) Header(_ context.Context, id string, _ int) (*nntp.YencMetadata, nntp.Answer, error) {
	metadata, err := s.header(id)
	return metadata, answerFromError(s.tb, err), err
}

func (s scriptSource) Stat(_ context.Context, id string) (nntp.Answer, error) {
	if s.stat == nil {
		return nntp.Found(), nil
	}
	err := s.stat(id)
	return answerFromError(s.tb, err), err
}

func provenHeaders(_ string) (*nntp.YencMetadata, error) { return nil, proven430() }

func provenStat(string) error { return proven430() }

func segs(ids ...string) []manifest.Segment {
	out := make([]manifest.Segment, len(ids))
	for i, id := range ids {
		out[i] = manifest.Segment{Number: i + 1, MessageID: id}
	}
	return out
}

const fileOpen = `<file poster="p" date="1" subject="%s"><groups><group>alt.test</group></groups><segments>`

func fileXML(index, total int, name string, segments ...string) string {
	var b strings.Builder
	subject := fmt.Sprintf(`[%d/%d] - &quot;%s&quot; yEnc (1/%d)`, index, total, name, len(segments))
	fmt.Fprintf(&b, fileOpen, subject)
	for _, segment := range segments {
		number, id, _ := strings.Cut(segment, ":")
		fmt.Fprintf(&b, `<segment bytes="768000" number="%s">%s</segment>`, number, id)
	}
	b.WriteString(`</segments></file>`)
	return b.String()
}

func nzbOf(files ...string) string {
	return `<?xml version="1.0"?><nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">` + strings.Join(files, "") + `</nzb>`
}

func parseVerdict(t *testing.T, p *NZBParser, nzb string) (Verdict, error) {
	t.Helper()
	parsed, err := p.Parse(t.Context(), "release.nzb", []byte(nzb))
	return parsed.Outcome.Verdict, err
}

func TestHeaderPrefixAllProvenIsContentMissing(t *testing.T) {
	t.Parallel()
	file := manifest.File{Segments: segs("a@x", "b@x", "c@x")}
	source := scriptSource{tb: t, header: provenHeaders}
	walk, err := fetchFileHeaderPrefix(t.Context(), source, file, metadataOnly)
	if walk.proof.verdict != VerdictArticlesMissing || !nntp.IsArticleNotFoundError(err) {
		t.Fatalf("error = %v, want an articles proof beside a not-found error", err)
	}
}

func TestHeaderPrefixOneUnprovenIsNot(t *testing.T) {
	t.Parallel()
	file := manifest.File{Segments: segs("a@x", "b@x", "c@x")}
	source := scriptSource{tb: t, header: func(id string) (*nntp.YencMetadata, error) {
		if id == "b@x" {
			return nil, bare430()
		}
		return nil, proven430()
	}}
	walk, err := fetchFileHeaderPrefix(t.Context(), source, file, metadataOnly)
	if err == nil || walk.proof.verdict != VerdictNone || !nntp.IsArticleNotFoundError(err) {
		t.Fatalf("error = %v, want a plain not-found error", err)
	}
}

func TestHeaderPrefixYencThenProvenIsNot(t *testing.T) {
	t.Parallel()
	file := manifest.File{Segments: segs("a@x", "b@x", "c@x")}
	source := scriptSource{tb: t, header: func(id string) (*nntp.YencMetadata, error) {
		if id == "a@x" {
			return nil, &nntp.Error{Type: nntp.ErrorTypeYencDecode, Message: "bad crc"}
		}
		return nil, proven430()
	}}
	walk, err := fetchFileHeaderPrefix(t.Context(), source, file, metadataOnly)
	if err == nil || walk.proof.verdict != VerdictNone {
		t.Fatalf("error = %v, want no proof after a corrupt probe", err)
	}
}

func TestHeaderPrefixEmptyIDIsNot(t *testing.T) {
	t.Parallel()
	file := manifest.File{Segments: segs("a@x", "", "c@x")}
	source := scriptSource{tb: t, header: provenHeaders}
	walk, err := fetchFileHeaderPrefix(t.Context(), source, file, metadataOnly)
	if err == nil || walk.proof.verdict != VerdictNone {
		t.Fatalf("error = %v, want no proof with an unaskable segment", err)
	}
}

func TestHeaderPrefixCtxErrorIsNot(t *testing.T) {
	t.Parallel()
	file := manifest.File{Segments: segs("a@x", "b@x")}
	source := scriptSource{tb: t, header: func(id string) (*nntp.YencMetadata, error) {
		if id == "a@x" {
			return nil, proven430()
		}
		return nil, context.Canceled
	}}
	walk, err := fetchFileHeaderPrefix(t.Context(), source, file, metadataOnly)
	if !errors.Is(err, context.Canceled) || walk.proof.verdict != VerdictNone {
		t.Fatalf("error = %v, want the context error without proof", err)
	}
}

func TestHeaderPrefixDuplicateNumberIsNot(t *testing.T) {
	t.Parallel()
	file := manifest.File{Segments: []manifest.Segment{
		{Number: 1, MessageID: "a@x"}, {Number: 1, MessageID: "b@x"}, {Number: 2, MessageID: "c@x"},
	}}
	source := scriptSource{tb: t, header: provenHeaders}
	walk, err := fetchFileHeaderPrefix(t.Context(), source, file, metadataOnly)
	if err == nil || walk.proof.verdict != VerdictNone {
		t.Fatalf("error = %v, want no proof when a probed number has an alternative", err)
	}
}

func mediaProbeGroups(files ...string) map[string]*FileGroup {
	groups := make(map[string]*FileGroup, len(files))
	for _, name := range files {
		groups[name] = &FileGroup{
			BaseName: name,
			Type:     storage.NZBFileTypeMedia,
			Files:    []manifest.File{{Filename: name + ".mkv", Segments: segs(name + "@x")}},
		}
	}
	return groups
}

func TestProbeAllProvenIsContentMissing(t *testing.T) {
	t.Parallel()
	p := NewParserWithSource(scriptSource{tb: t}, 1, zerolog.Nop())
	verdict, err := p.probeContentAvailability(t.Context(), mediaProbeGroups("a", "b"),
		statWith(t, func(context.Context, string) error { return proven430() }), "")
	if !errors.Is(err, customerror.ErrUsenetSegmentMissing) || verdict.verdict != VerdictArticlesMissing {
		t.Fatalf("error = %v verdict %v, want missing with articles verdict", err, verdict.verdict)
	}
}

func TestProbeOneUnprovenIsNot(t *testing.T) {
	t.Parallel()
	p := NewParserWithSource(scriptSource{tb: t}, 1, zerolog.Nop())
	verdict, err := p.probeContentAvailability(t.Context(), mediaProbeGroups("a", "b"),
		statWith(t, func(_ context.Context, id string) error {
			if id == "b@x" {
				return bare430()
			}
			return proven430()
		}), "")
	if !errors.Is(err, customerror.ErrUsenetSegmentMissing) || verdict.verdict != VerdictNone {
		t.Fatalf("error = %v verdict %v, want missing without a verdict", err, verdict.verdict)
	}
}

func TestProbeWithDetectionDoubtIsNot(t *testing.T) {
	t.Parallel()
	p := NewParserWithSource(scriptSource{tb: t}, 1, zerolog.Nop())
	verdict, err := p.probeContentAvailability(t.Context(), mediaProbeGroups("a"),
		statWith(t, func(context.Context, string) error { return proven430() }), "doubt")
	if !errors.Is(err, customerror.ErrUsenetSegmentMissing) || verdict.verdict != VerdictNone {
		t.Fatalf("error = %v verdict %v, want missing without a verdict", err, verdict.verdict)
	}
}

func TestParseDuplicateNumberAlternativeIsNotProof(t *testing.T) {
	t.Parallel()
	source := scriptSource{tb: t, header: provenHeaders, stat: func(id string) error {
		if id == "a@x" {
			return proven430()
		}
		return nil
	}}
	p := NewParserWithSource(source, 2, zerolog.Nop())
	verdict, err := parseVerdict(t, p, nzbOf(fileXML(1, 1, "movie.mkv", "1:a@x", "1:b@x", "2:c@x")))
	if !errors.Is(err, customerror.ErrUsenetSegmentMissing) || verdict != VerdictNone {
		t.Fatalf("error = %v verdict %v, want missing without a verdict", err, verdict)
	}
}

func TestParseDroppedAlternateIsNotProof(t *testing.T) {
	t.Parallel()
	source := scriptSource{tb: t, header: provenHeaders, stat: func(id string) error {
		if id == "a@x" {
			return proven430()
		}
		return nil
	}}
	p := NewParserWithSource(source, 2, zerolog.Nop())
	verdict, err := parseVerdict(t, p, nzbOf(fileXML(1, 1, "movie.mkv", "1:a@x", "2:b@x", "1:b@x", "3:c@x")))
	if !errors.Is(err, customerror.ErrUsenetSegmentMissing) || verdict != VerdictNone {
		t.Fatalf("error = %v verdict %v, want missing without a verdict", err, verdict)
	}
}

func TestParseJoinedProofIsNotProof(t *testing.T) {
	t.Parallel()
	joined := func() error { return errors.Join(proven430(), context.DeadlineExceeded) }
	rows := []struct {
		name   string
		source scriptSource
		file   string
	}{
		{
			name:   "probe",
			source: scriptSource{tb: t, header: provenHeaders, stat: func(string) error { return joined() }},
			file:   "movie.mkv",
		},
		{
			name: "header walk",
			source: scriptSource{tb: t, stat: provenStat, header: func(string) (*nntp.YencMetadata, error) {
				return nil, joined()
			}},
			file: deadOne,
		},
		{
			name: "header walk wrapping the join",
			source: scriptSource{tb: t, stat: provenStat, header: func(string) (*nntp.YencMetadata, error) {
				return nil, fmt.Errorf("read: %w", joined())
			}},
			file: deadOne,
		},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			p := NewParserWithSource(row.source, 2, zerolog.Nop())
			verdict, err := parseVerdict(t, p, nzbOf(fileXML(1, 1, row.file, "1:a@x", "2:b@x")))
			if err == nil || verdict != VerdictNone {
				t.Fatalf("error = %v verdict %v, want no verdict", err, verdict)
			}
		})
	}
}

func TestParseDuplicateNumberUniqueControlIsProof(t *testing.T) {
	t.Parallel()
	source := scriptSource{tb: t, header: provenHeaders, stat: provenStat}
	p := NewParserWithSource(source, 2, zerolog.Nop())
	verdict, err := parseVerdict(t, p, nzbOf(fileXML(1, 1, "movie.mkv", "1:a@x", "2:b@x", "3:c@x")))
	if !errors.Is(err, customerror.ErrUsenetSegmentMissing) || verdict != VerdictArticlesMissing {
		t.Fatalf("error = %v verdict %v, want an articles verdict", err, verdict)
	}
}

const (
	knownMedia = "release.mkv"
	deadOne    = "a8f3k2q9z7"
	deadTwo    = "q7z9w2e4r6"
)

func twoUnknownsNZB() string {
	return nzbOf(
		fileXML(1, 3, knownMedia, "1:media@x"),
		fileXML(2, 3, deadOne, "1:one@x"),
		fileXML(3, 3, deadTwo, "1:two@x"),
	)
}

func TestParseDetectionTimeoutBlocksProof(t *testing.T) {
	t.Parallel()
	source := scriptSource{tb: t, stat: provenStat, header: func(id string) (*nntp.YencMetadata, error) {
		if id == "two@x" {
			return nil, context.DeadlineExceeded
		}
		return nil, proven430()
	}}
	p := NewParserWithSource(source, 2, zerolog.Nop())
	verdict, err := parseVerdict(t, p, twoUnknownsNZB())
	if !errors.Is(err, customerror.ErrUsenetSegmentMissing) || verdict != VerdictNone {
		t.Fatalf("error = %v verdict %v, want missing without a verdict", err, verdict)
	}
}

func TestParseObservedUnknownBlocksProof(t *testing.T) {
	t.Parallel()
	source := scriptSource{tb: t, stat: provenStat, header: func(id string) (*nntp.YencMetadata, error) {
		if id == "two@x" {
			return &nntp.YencMetadata{Size: 10, PartSize: 10, Snippet: []byte("plain text")}, nil
		}
		return nil, proven430()
	}}
	p := NewParserWithSource(source, 2, zerolog.Nop())
	verdict, err := parseVerdict(t, p, twoUnknownsNZB())
	if !errors.Is(err, customerror.ErrUsenetSegmentMissing) || verdict != VerdictNone {
		t.Fatalf("error = %v verdict %v, want missing without a verdict", err, verdict)
	}
}

func TestParseAllProvenMissingIsArticles(t *testing.T) {
	t.Parallel()
	source := scriptSource{tb: t, stat: provenStat, header: provenHeaders}
	p := NewParserWithSource(source, 2, zerolog.Nop())
	verdict, err := parseVerdict(t, p, twoUnknownsNZB())
	if !errors.Is(err, customerror.ErrUsenetSegmentMissing) || verdict != VerdictArticlesMissing {
		t.Fatalf("error = %v verdict %v, want an articles verdict", err, verdict)
	}
}

func TestParseOutcomeMatchesTheError(t *testing.T) {
	t.Parallel()
	source := scriptSource{tb: t, stat: provenStat, header: provenHeaders}
	p := NewParserWithSource(source, 2, zerolog.Nop())
	parsed, err := p.Parse(t.Context(), "release.nzb", []byte(twoUnknownsNZB()))
	if !errors.Is(err, customerror.ErrUsenetSegmentMissing) ||
		!strings.Contains(err.Error(), "failed to stat segment") {
		t.Fatalf("Parse error = %v, want missing segments from the STAT probe", err)
	}
	if parsed.Outcome.Verdict != VerdictArticlesMissing || parsed.Outcome.Rule != ruleAllMissing {
		t.Fatalf("Parse Outcome = %+v, want articles missing by %q", parsed.Outcome, ruleAllMissing)
	}
}

func TestAllMissingSiteProof(t *testing.T) {
	t.Parallel()
	nzb := nzbOf(fileXML(1, 2, deadOne, "1:one@x"), fileXML(2, 2, deadTwo, "1:two@x"))
	p := NewParserWithSource(scriptSource{tb: t, header: provenHeaders}, 2, zerolog.Nop())
	verdict, err := parseVerdict(t, p, nzb)
	if !errors.Is(err, customerror.ErrUsenetSegmentMissing) || verdict != VerdictArticlesMissing {
		t.Fatalf("all proven: error = %v verdict %v, want an articles verdict", err, verdict)
	}

	mixed := scriptSource{tb: t, header: func(id string) (*nntp.YencMetadata, error) {
		if id == "two@x" {
			return nil, bare430()
		}
		return nil, proven430()
	}}
	p = NewParserWithSource(mixed, 2, zerolog.Nop())
	verdict, err = parseVerdict(t, p, nzb)
	if !errors.Is(err, customerror.ErrUsenetSegmentMissing) || verdict != VerdictNone {
		t.Fatalf("one bare 430: error = %v verdict %v, want missing without a verdict", err, verdict)
	}
}

func TestDoubtCarriesIntoProcess(t *testing.T) {
	t.Parallel()
	named := fileXML(1, 2, "movie.part1.rar", "1:rar@x")
	for _, tc := range []struct {
		name string
		nzb  string
		want Verdict
		rule string
	}{
		{"timeout beside the set", nzbOf(named, fileXML(2, 2, deadOne, "1:one@x")), VerdictNone, `unidentified file "a8f3k2q9z7": the header fetch failed`},
		{"no doubt", nzbOf(named), VerdictArticlesMissing, "every failed file group is proven"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			source := scriptSource{tb: t, header: func(id string) (*nntp.YencMetadata, error) {
				switch id {
				case "one@x":
					return nil, context.DeadlineExceeded
				default:
					return nil, proven430()
				}
			}}
			p := NewParserWithSource(source, 2, zerolog.Nop())
			parsed, err := p.Parse(t.Context(), "release.nzb", []byte(tc.nzb))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			_, outcome, err := p.Process(t.Context(), parsed)
			if err == nil || outcome.Verdict != tc.want {
				t.Fatalf("Process error = %v verdict %v, want verdict %v", err, outcome.Verdict, tc.want)
			}
			if outcome.Rule != tc.rule {
				t.Fatalf("Process rule = %q, want %q", outcome.Rule, tc.rule)
			}
		})
	}
}

func refuseSamples(name string, _ int64) error {
	if strings.Contains(strings.ToLower(name), "sample") {
		return errors.New("sample refused")
	}
	return nil
}

func onlyMKV(name string, _ int64) error {
	if strings.HasSuffix(strings.ToLower(name), ".mkv") {
		return nil
	}
	return errors.New("extension refused")
}

func TestRefusedExtensionAllMissingWithholdsProof(t *testing.T) {
	t.Parallel()
	source := scriptSource{tb: t, stat: provenStat, header: provenHeaders}
	samples := (&config.Config{AllowedExt: []string{"mkv"}}).ValidateFileAllowed
	rows := []struct {
		name   string
		file   string
		filter func(string, int64) error
		want   Verdict
	}{
		{name: "refused extension", file: "book.epub", filter: onlyMKV, want: VerdictNone},
		{name: "obfuscated name without an extension", file: deadOne, filter: onlyMKV, want: VerdictArticlesMissing},
		{name: "numeric extension", file: deadOne + ".001", filter: onlyMKV, want: VerdictArticlesMissing},
		{
			name:   "numeric extension on an allowed name",
			file:   "release.mkv.001",
			filter: onlyMKV,
			want:   VerdictArticlesMissing,
		},
		{name: "numeric extension on a refused name", file: "book.epub.001", filter: onlyMKV, want: VerdictNone},
		{name: "numeric extension on a sample", file: "sample-clip.001", filter: samples, want: VerdictNone},
		{name: "trailing dot", file: "release.", filter: onlyMKV, want: VerdictNone},
		{name: "numeric split of an archive", file: "movie.zip.001", filter: onlyMKV, want: VerdictArticlesMissing},
		{name: "numeric split of a rar", file: "movie.rar.001", filter: onlyMKV, want: VerdictArticlesMissing},
		{name: "numeric split of a 7z", file: "movie.7z.001", filter: onlyMKV, want: VerdictArticlesMissing},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			p := NewParserWithSource(source, 2, zerolog.Nop()).WithFileFilter(row.filter)
			verdict, err := parseVerdict(t, p, nzbOf(fileXML(1, 1, row.file, "1:a@x")))
			if !errors.Is(err, customerror.ErrUsenetSegmentMissing) || verdict != row.want {
				t.Fatalf("error = %v verdict %v, want %v", err, verdict, row.want)
			}
		})
	}
}

func TestRefusedNamesWithholdProof(t *testing.T) {
	t.Parallel()
	source := scriptSource{tb: t, stat: provenStat, header: provenHeaders}
	newParser := func() *NZBParser {
		return NewParserWithSource(source, 2, zerolog.Nop()).WithFileFilter(refuseSamples)
	}

	t.Run("refused media name at Parse", func(t *testing.T) {
		t.Parallel()
		verdict, err := parseVerdict(t, newParser(), nzbOf(fileXML(1, 1, "x.sample.mkv", "1:a@x")))
		if !errors.Is(err, customerror.ErrUsenetSegmentMissing) || verdict != VerdictNone {
			t.Fatalf("error = %v verdict %v, want missing without a verdict", err, verdict)
		}
	})

	t.Run("allowed media name at Parse", func(t *testing.T) {
		t.Parallel()
		verdict, err := parseVerdict(t, newParser(), nzbOf(fileXML(1, 1, "x.mkv", "1:a@x")))
		if !errors.Is(err, customerror.ErrUsenetSegmentMissing) || verdict != VerdictArticlesMissing {
			t.Fatalf("error = %v verdict %v, want an articles verdict", err, verdict)
		}
	})

	process := func(t *testing.T, nzbName string) Verdict {
		t.Helper()
		passing := scriptSource{tb: t, header: provenHeaders}
		p := NewParserWithSource(passing, 2, zerolog.Nop()).WithFileFilter(refuseSamples)
		parsed, err := p.Parse(t.Context(), nzbName, []byte(nzbOf(fileXML(1, 1, "movie.mkv", "1:a@x", "2:b@x"))))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		_, outcome, err := p.Process(t.Context(), parsed)
		if err == nil {
			t.Fatal("Process succeeded over missing headers")
		}
		return outcome.Verdict
	}

	t.Run("refused nzb name at Process", func(t *testing.T) {
		t.Parallel()
		if got := process(t, "release.sample.nzb"); got != VerdictNone {
			t.Fatalf("verdict = %v, want none", got)
		}
	})

	t.Run("allowed nzb name at Process", func(t *testing.T) {
		t.Parallel()
		if got := process(t, "release.nzb"); got != VerdictArticlesMissing {
			t.Fatalf("verdict = %v, want an articles verdict", got)
		}
	})
}

func joinGroup(name, id string) *FileGroup {
	return &FileGroup{
		BaseName: name,
		Type:     storage.NZBFileTypeMedia,
		fileMeta: map[string]filePartMeta{},
		key:      name,
		Files:    []manifest.File{{Filename: name + ".mkv", Number: 1, Segments: segs(id)}},
	}
}

func TestProcessFileGroupsJoin(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	source := scriptSource{tb: t, header: func(id string) (*nntp.YencMetadata, error) {
		if id == "bad@x" {
			return nil, boom
		}
		return nil, proven430()
	}}
	p := NewParserWithSource(source, 2, zerolog.Nop())
	for _, tc := range []struct {
		name   string
		groups map[string]*FileGroup
		want   Verdict
	}{
		{"both proven", map[string]*FileGroup{"a": joinGroup("a", "p1@x"), "b": joinGroup("b", "p2@x")}, VerdictArticlesMissing},
		{"proven first", map[string]*FileGroup{"a": joinGroup("a", "p1@x"), "b": joinGroup("b", "bad@x")}, VerdictNone},
		{"proven last", map[string]*FileGroup{"a": joinGroup("a", "bad@x"), "b": joinGroup("b", "p1@x")}, VerdictNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, verdict, err := p.processFileGroups(t.Context(), tc.groups, nil)
			if err == nil || verdict.verdict != tc.want {
				t.Fatalf("error = %v verdict %v, want verdict %v", err, verdict.verdict, tc.want)
			}
		})
	}
}

func holeGroup() *FileGroup {
	return &FileGroup{
		BaseName: "movie",
		Type:     storage.NZBFileTypeMedia,
		metadata: &fileAnalysisResult{fileSize: 15, lastFileSize: 15, segmentSize: 5},
	}
}

func numbered(numbers ...int) []manifest.Segment {
	out := make([]manifest.Segment, len(numbers))
	for i, number := range numbers {
		out[i] = manifest.Segment{Number: number, MessageID: fmt.Sprintf("m%d-%d@x", i, number), Bytes: 5}
	}
	return out
}

func TestSegmentNumbersHoles(t *testing.T) {
	t.Parallel()
	const shape = `file "movie.mkv" segment numbers are not contiguous: %d of %d numbers present, %d repeated`
	for _, tc := range []struct {
		name      string
		numbers   []int
		rewritten bool
		holes     bool
		counts    [3]int
	}{
		{name: "gap", numbers: []int{1, 3}, holes: true, counts: [3]int{2, 3, 0}},
		{name: "repeat then gap", numbers: []int{1, 2, 2, 4}, counts: [3]int{3, 4, 1}},
		{name: "repeat of the first", numbers: []int{1, 1, 3}, counts: [3]int{2, 3, 1}},
		{name: "triple repeat", numbers: []int{1, 1, 1, 4}, counts: [3]int{2, 4, 2}},
		{name: "zero based gap", numbers: []int{0, 1, 3}, counts: [3]int{3, 4, 0}},
		{name: "zero based gap at the start", numbers: []int{0, 2, 3}, counts: [3]int{3, 4, 0}},
		{name: "gap numbered from two", numbers: []int{2, 4}, counts: [3]int{2, 3, 0}},
		{name: "duplicates only", numbers: []int{1, 2, 2, 3}, counts: [3]int{3, 3, 1}},
		{name: "rewritten gap", numbers: []int{1, 3}, rewritten: true, counts: [3]int{2, 3, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			file := manifest.File{Filename: "movie.mkv", Segments: numbered(tc.numbers...), Rewritten: tc.rewritten}
			_, _, holes, err := getNZBSegments(0, file, holeGroup())
			if err == nil {
				t.Fatal("getNZBSegments accepted the numbers")
			}
			want := fmt.Sprintf(shape, tc.counts[0], tc.counts[1], tc.counts[2])
			if holes != tc.holes || err.Error() != want {
				t.Fatalf("holes = %v, error = %v, want %v and %q", holes, err, tc.holes, want)
			}
		})
	}
}

func TestMediaGroupHolesBesideARepeat(t *testing.T) {
	t.Parallel()
	gap := manifest.File{Filename: "movie.mkv", Number: 1, Segments: numbered(1, 3)}
	repeat := manifest.File{Filename: "movie.mkv", Number: 2, Segments: numbered(1, 1, 3)}
	rewritten := manifest.File{Filename: "movie.mkv", Number: 2, Segments: numbered(1, 2, 3), Rewritten: true}
	clean := manifest.File{Filename: "movie.mkv", Number: 2, Segments: numbered(1, 2, 3)}
	for _, tc := range []struct {
		name  string
		files []manifest.File
		want  Verdict
	}{
		{name: "gap then repeat", files: []manifest.File{gap, repeat}},
		{name: "gap then rewritten", files: []manifest.File{gap, rewritten}},
		{name: "gap then clean", files: []manifest.File{gap, clean}, want: VerdictSegmentsMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			group := holeGroup()
			group.Files = tc.files
			_, verdict, err := (&NZBParser{logger: zerolog.Nop()}).processMediaFile(group, "")
			if err == nil {
				t.Fatal("processMediaFile accepted the numbers")
			}
			if verdict.verdict != tc.want {
				t.Fatalf("error = %v verdict %v, want %v", err, verdict.verdict, tc.want)
			}
		})
	}
}

func TestHolesFromXML(t *testing.T) {
	t.Parallel()
	merged := nzbOf(
		fileXML(1, 1, "movie.mkv", "1:a@x", "2:b@x"),
		fileXML(1, 1, "movie.mkv", "4:d@x", "5:e@x"),
	)
	unnumbered := nzbOf(
		`<file poster="p" date="1" subject="[1/1] - &quot;movie.mkv&quot; yEnc (1/3)"><groups><group>alt.test</group></groups><segments>` +
			`<segment bytes="768000">a@x</segment><segment bytes="768000" number="2">b@x</segment>` +
			`<segment bytes="768000" number="3">c@x</segment></segments></file>`,
	)
	raw := nzbOf(fileXML(1, 1, "movie.mkv", "1:a@x", "3:c@x"))
	sameArticle := nzbOf(fileXML(1, 1, "movie.mkv", "1:a@x", "1:a@x", "3:c@x"))
	alternate := nzbOf(fileXML(1, 1, "movie.mkv", "1:a@x", "1:b@x", "3:c@x"))
	renumbered := nzbOf(fileXML(1, 1, "movie.mkv", "1:a@x", "2:a@x", "3:c@x"))
	for _, tc := range []struct {
		name string
		nzb  string
		want bool
	}{
		{"merged ranges", merged, false},
		{"unnumbered first segment", unnumbered, false},
		{"raw file with a gap", raw, true},
		{"repeated entry beside a gap", sameArticle, true},
		{"repeated number beside a gap", alternate, true},
		{"one id under two numbers", renumbered, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			decoded, err := manifest.Decode(strings.NewReader(tc.nzb))
			if err != nil {
				t.Fatal(err)
			}
			_, _, holes, err := getNZBSegments(0, decoded.Files[0], holeGroup())
			if err == nil || !strings.Contains(err.Error(), "not contiguous") {
				t.Fatalf("error = %v, want a contiguity failure", err)
			}
			if holes != tc.want {
				t.Fatalf("holes = %v, want %v", holes, tc.want)
			}
		})
	}
}

func TestArchiveHolesAreUntyped(t *testing.T) {
	t.Parallel()
	group := &FileGroup{
		BaseName: "movie",
		Type:     storage.NZBFileTypeRar,
		metadata: &fileAnalysisResult{fileSize: 15, lastFileSize: 15, segmentSize: 5},
		Files:    []manifest.File{{Filename: "movie.rar", Segments: numbered(1, 3)}},
	}
	p := NewParserWithSource(headerSource{}, 1, zerolog.Nop())
	_, _, err := p.processArchive(t.Context(), group, nil)
	if err == nil || !strings.Contains(err.Error(), "not contiguous") {
		t.Fatalf("error = %v, want a contiguity failure", err)
	}
}

func TestHolesInRefusedSampleAreWithheld(t *testing.T) {
	t.Parallel()
	source := scriptSource{tb: t, header: func(string) (*nntp.YencMetadata, error) {
		return &nntp.YencMetadata{Size: 15, PartSize: 5, Part: 1, Begin: 1, End: 5}, nil
	}}
	for _, tc := range []struct {
		file string
		want Verdict
	}{
		{"x.sample.mkv", VerdictNone},
		{"x.mkv", VerdictSegmentsMissing},
	} {
		t.Run(tc.file, func(t *testing.T) {
			t.Parallel()
			p := NewParserWithSource(source, 2, zerolog.Nop()).WithFileFilter(refuseSamples)
			body := nzbOf(fileXML(1, 1, tc.file, "1:a@x", "3:c@x"))
			parsed, err := p.Parse(t.Context(), "release.nzb", []byte(body))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			_, outcome, err := p.Process(t.Context(), parsed)
			if err == nil || !strings.Contains(err.Error(), "not contiguous") || outcome.Verdict != tc.want {
				t.Fatalf("Process error = %v verdict %v, want a hole with verdict %v", err, outcome.Verdict, tc.want)
			}
		})
	}
}

func TestSegmentNumbersContiguousPass(t *testing.T) {
	t.Parallel()
	for _, numbers := range [][]int{{0, 1, 2}, {1, 2, 3}} {
		file := manifest.File{Filename: "movie.mkv", Segments: numbered(numbers...)}
		if _, _, _, err := getNZBSegments(0, file, holeGroup()); err != nil {
			t.Fatalf("numbers %v: %v", numbers, err)
		}
	}
}

func TestHeaderWalkSourceVerdictIsNotProof(t *testing.T) {
	t.Parallel()
	source := scriptSource{tb: t, stat: provenStat, header: func(id string) (*nntp.YencMetadata, error) {
		if id == "a@x" {
			return nil, answering(nntp.AnswerFailed, proven430())
		}
		return nil, proven430()
	}}
	p := NewParserWithSource(source, 2, zerolog.Nop())
	verdict, err := parseVerdict(t, p, nzbOf(fileXML(1, 1, deadOne, "1:a@x", "2:b@x")))
	if err == nil || verdict != VerdictNone {
		t.Fatalf("error = %v verdict %v, want no verdict", err, verdict)
	}
}

func TestSampleNZBNameWithholdsProof(t *testing.T) {
	t.Parallel()
	source := scriptSource{tb: t, stat: provenStat, header: provenHeaders}
	filter := (&config.Config{AllowedExt: []string{"mkv", "zip"}}).ValidateFileAllowed
	rows := []struct {
		name, nzbName string
		files         []string
		want          Verdict
	}{
		{name: "sample name", nzbName: "sample-clip.nzb", files: []string{"movie.mkv.001"}, want: VerdictNone},
		{
			name:    "sample once renamed",
			nzbName: "release.sample.nzb",
			files:   []string{"movie.mkv.001"},
			want:    VerdictNone,
		},
		{
			name:    "sample once renamed, obfuscated",
			nzbName: "release.sample.nzb",
			files:   []string{deadOne},
			want:    VerdictNone,
		},
		{
			name:    "renamed to the bare sample name, media",
			nzbName: "release.sample.mkv.nzb",
			files:   []string{"movie.mkv"},
			want:    VerdictNone,
		},
		{
			name:    "renamed to the bare sample name, split",
			nzbName: "release.sample.mkv.nzb",
			files:   []string{"movie.mkv.001"},
			want:    VerdictNone,
		},
		{
			name:    "renamed to the bare sample name, obfuscated",
			nzbName: "release.sample.mkv.nzb",
			files:   []string{deadOne},
			want:    VerdictNone,
		},
		{name: "plain name", nzbName: "release.nzb", files: []string{"movie.mkv.001"}, want: VerdictArticlesMissing},
		{
			name:    "plain media name",
			nzbName: "release.mkv.nzb",
			files:   []string{"movie.mkv"},
			want:    VerdictArticlesMissing,
		},
		{
			name: "sample name over named archives", nzbName: "sample-clip.nzb",
			files: []string{"movie-one.zip", "movie-two.zip"}, want: VerdictArticlesMissing,
		},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			var xml []string
			for i, name := range row.files {
				xml = append(xml, fileXML(i+1, len(row.files), name, fmt.Sprintf("1:f%d@x", i)))
			}
			p := NewParserWithSource(source, 2, zerolog.Nop()).WithFileFilter(filter)
			parsed, err := p.Parse(t.Context(), row.nzbName, []byte(nzbOf(xml...)))
			if !errors.Is(err, customerror.ErrUsenetSegmentMissing) || parsed.Outcome.Verdict != row.want {
				t.Fatalf("error = %v verdict %v, want %v", err, parsed.Outcome.Verdict, row.want)
			}
		})
	}
}

func TestProbeSourceVerdictIsNotProof(t *testing.T) {
	t.Parallel()
	source := scriptSource{tb: t, header: provenHeaders, stat: func(string) error {
		return answering(nntp.AnswerFailed, proven430())
	}}
	p := NewParserWithSource(source, 2, zerolog.Nop())
	verdict, err := parseVerdict(t, p, nzbOf(fileXML(1, 1, "movie.mkv", "1:a@x", "2:b@x")))
	if err == nil || verdict != VerdictNone {
		t.Fatalf("error = %v verdict %v, want no verdict", err, verdict)
	}
}

func TestHeaderPrefixPassesNoSourceVerdict(t *testing.T) {
	t.Parallel()
	file := manifest.File{Segments: segs("a@x", "b@x")}
	source := scriptSource{tb: t, header: func(string) (*nntp.YencMetadata, error) {
		return nil, answering(nntp.AnswerNone, proven430())
	}}
	walk, err := fetchFileHeaderPrefix(t.Context(), source, file, metadataOnly)
	if err == nil || walk.proof.verdict != VerdictNone || walk.notFound {
		t.Fatalf("error = %v verdict %v, want no verdict", err, walk.proof.verdict)
	}
}

func TestSoleOutputName(t *testing.T) {
	t.Parallel()
	rows := []struct{ nzbName, ext, want string }{
		{"release", ".mkv", "release.mkv"},
		{"release", "", "release"},
		{"release.mkv", ".MKV", "release.mkv"},
		{"release.mkv", ".mp4", "release.mkv.mp4"},
		{"release.mkv", "", "release.mkv"},
	}
	for _, row := range rows {
		if got := soleOutputName(row.nzbName, row.ext); got != row.want {
			t.Errorf("soleOutputName(%q, %q) = %q, want %q", row.nzbName, row.ext, got, row.want)
		}
	}
}
