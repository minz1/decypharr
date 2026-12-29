package parser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/testutil/nntpd"
)

type scriptedReply struct {
	header, stat error
}

type replay struct {
	name    string
	nzbName string
	filter  func(string, int64) error
	files   []string
	replies map[string]scriptedReply
	want    Verdict
	text    []string
	missing bool
}

func (r replay) source(tb testing.TB) scriptSource {
	tb.Helper()
	return scriptSource{
		tb: tb,
		header: func(id string) (*nntp.YencMetadata, error) {
			if err := r.replies[id].header; err != nil {
				return nil, err
			}
			return healthyHeader(id)
		},
		stat: func(id string) error { return r.replies[id].stat },
	}
}

func (r replay) run(t *testing.T) (Outcome, error) {
	t.Helper()
	p := NewParserWithSource(r.source(t), 2, zerolog.Nop()).WithFileFilter(r.filter)
	name := r.nzbName
	if name == "" {
		name = "release.nzb"
	}
	_, outcome, err := parseAndProcess(t.Context(), p, name, []byte(nzbOf(r.files...)))
	return outcome, err
}

func (r replay) check(t *testing.T) {
	t.Helper()
	outcome, err := r.run(t)
	if err == nil {
		t.Fatal("the release parsed, want a failure")
	}
	if outcome.Verdict != r.want {
		t.Errorf("outcome = %+v, want %v (error %v)", outcome, r.want, err)
	}
	if outcome.Rule == "" {
		t.Error("the outcome names no rule")
	}
	if got := errors.Is(err, customerror.ErrUsenetSegmentMissing); got != r.missing {
		t.Errorf("missing-segment error = %v, want %v (error %v)", got, r.missing, err)
	}
	for _, text := range r.text {
		if !strings.Contains(err.Error(), text) {
			t.Errorf("error = %v, want it to contain %q", err, text)
		}
	}
}

func gone() scriptedReply { return scriptedReply{header: proven430(), stat: proven430()} }

func unclear() scriptedReply { return scriptedReply{header: bare430(), stat: bare430()} }

func corrupt() scriptedReply {
	return scriptedReply{header: &nntp.Error{Type: nntp.ErrorTypeYencDecode, Message: "bad crc"}}
}

func detectionReplays() []replay {
	const sentinel = "no sampled content article is available"
	return []replay{
		{
			name: "every slot missing", files: []string{fileXML(1, 1, deadOne, "1:a@x", "2:b@x")},
			replies: map[string]scriptedReply{"a@x": gone(), "b@x": gone()},
			want:    VerdictArticlesMissing, text: []string{sentinel}, missing: true,
		},
		{
			name: "last slot answers 423", files: []string{fileXML(1, 1, deadOne, "1:a@x", "2:b@x")},
			replies: map[string]scriptedReply{"a@x": gone(), "b@x": unclear()},
			text:    []string{sentinel}, missing: true,
		},
		{
			name: "corrupt slot before a missing one", files: []string{fileXML(1, 1, deadOne, "1:a@x", "2:b@x")},
			replies: map[string]scriptedReply{"a@x": corrupt(), "b@x": gone()},
			text:    []string{sentinel}, missing: true,
		},
		{
			name: "missing slot before one without an id", files: []string{fileXML(1, 1, deadOne, "1:a@x", "2:")},
			replies: map[string]scriptedReply{"a@x": gone()},
			text:    []string{"no valid file groups found in NZB"},
		},
		{
			name: "repeated number", files: []string{fileXML(1, 1, deadOne, "1:a@x", "1:b@x", "2:c@x")},
			replies: map[string]scriptedReply{"a@x": gone(), "b@x": gone(), "c@x": gone()},
			text:    []string{sentinel}, missing: true,
		},
		{
			name: "served but unrecognised beside a dead file",
			files: []string{
				fileXML(1, 2, knownMedia, "1:a@x"),
				fileXML(2, 2, deadOne, "1:served@x"),
			},
			replies: map[string]scriptedReply{"a@x": gone()},
			text:    []string{sentinel}, missing: true,
		},
		{
			name: "sample NZB name over an unidentified file", nzbName: "sample-clip.nzb",
			filter:  filterOf(config.Config{AllowedExt: []string{"mkv"}}),
			files:   []string{fileXML(1, 1, deadOne, "1:a@x")},
			replies: map[string]scriptedReply{"a@x": gone()},
			text:    []string{sentinel}, missing: true,
		},
	}
}

func probeReplays() []replay {
	return []replay{
		{
			name: "both ZIP ends missing", files: []string{fileXML(1, 1, "movie.zip", "1:a@x", "2:b@x")},
			replies: map[string]scriptedReply{"a@x": gone(), "b@x": gone()},
			want:    VerdictArticlesMissing, missing: true,
			text: []string{
				"no sampled content article is available: failed to stat segment movie.zip <a@x>",
				"\nfailed to stat segment movie.zip <b@x>",
			},
		},
		{
			name: "a probe that fails", files: []string{fileXML(1, 1, knownMedia, "1:a@x")},
			replies: map[string]scriptedReply{"a@x": {stat: errors.New("connection reset")}},
			text:    []string{"failed to stat segment release.mkv <a@x>: connection reset"},
		},
		{
			name: "one group missing, one unclear",
			files: []string{
				fileXML(1, 2, "one.mkv", "1:a@x"),
				fileXML(2, 2, "two.mkv", "1:b@x"),
			},
			replies: map[string]scriptedReply{"a@x": gone(), "b@x": unclear()}, missing: true,
		},
		{
			name: "refused media extension", filter: onlyMKV, files: []string{fileXML(1, 1, "movie.mp4", "1:a@x")},
			replies: map[string]scriptedReply{"a@x": gone()}, missing: true,
		},
	}
}

func processReplays() []replay {
	dead := scriptedReply{header: proven430()}
	return []replay{
		{
			name: "every header missing", files: []string{fileXML(1, 1, knownMedia, "1:a@x", "2:b@x")},
			replies: map[string]scriptedReply{"a@x": dead, "b@x": dead},
			want:    VerdictArticlesMissing, text: []string{"1 of 1 file groups failed: fetch header of"},
		},
		{
			name: "one header unclear", files: []string{fileXML(1, 1, knownMedia, "1:a@x", "2:b@x")},
			replies: map[string]scriptedReply{"a@x": dead, "b@x": {header: bare430()}},
		},
		{
			name: "holes", files: []string{fileXML(1, 1, knownMedia, "1:a@x", "3:c@x")},
			want: VerdictSegmentsMissing, text: []string{"2 of 3 numbers present, 0 repeated"},
		},
		{
			name: "holes numbered from two", files: []string{fileXML(1, 1, knownMedia, "2:a@x", "4:c@x")},
			text: []string{"2 of 3 numbers present, 0 repeated"},
		},
		{
			name: "holes beside missing headers",
			files: []string{
				fileXML(1, 2, "one.mkv", "1:a@x", "3:c@x"),
				fileXML(2, 2, "two.mkv", "1:d@x"),
			},
			replies: map[string]scriptedReply{"d@x": dead}, text: []string{"2 of 2 file groups failed"},
		},
		{
			name: "holes in an archive volume", files: []string{fileXML(1, 1, "movie.rar", "1:a@x", "3:c@x")},
			text: []string{"archive volume: file"},
		},
		{
			name: "archive bodies fail", files: []string{fileXML(1, 1, "movie.rar", "1:a@x", "2:b@x", "3:c@x")},
			text: []string{"list rar archive: "},
		},
		{
			name: "every output refused",
			filter: func(_ string, size int64) error {
				if size == 15 {
					return proven430()
				}
				return nil
			},
			files: []string{fileXML(1, 1, knownMedia, "1:a@x", "2:b@x", "3:c@x")},
			text:  []string{"all files were skipped"},
		},
	}
}

func TestReplayItem3(t *testing.T) {
	t.Parallel()
	for _, rows := range [][]replay{detectionReplays(), probeReplays(), processReplays()} {
		for _, row := range rows {
			t.Run(row.name, func(t *testing.T) {
				t.Parallel()
				row.check(t)
			})
		}
	}
}

func errorShapes() map[string]error {
	return map[string]error{
		"bare 430":               bare430(),
		"wrapped 430":            fmt.Errorf("read: %w", bare430()),
		"every provider failed":  fmt.Errorf("%w: %w", nntp.ErrAllProvidersFailed, bare430()),
		"430 joined to deadline": errors.Join(bare430(), context.DeadlineExceeded),
		"timeout around a 430":   nntp.NewTimeoutError(bare430()),
		"missing segment":        fmt.Errorf("%w: %w", customerror.ErrUsenetSegmentMissing, bare430()),
		"yenc error":             &nntp.Error{Type: nntp.ErrorTypeYencDecode, Message: "bad crc"},
		"plain text":             errors.New("430 no such article"),
	}
}

func TestVerdictIgnoresErrorShape(t *testing.T) {
	t.Parallel()
	for shape, err := range errorShapes() {
		for kind, want := range map[nntp.AnswerKind]Verdict{
			nntp.AnswerNone:     VerdictNone,
			nntp.AnswerFound:    VerdictNone,
			nntp.AnswerFailed:   VerdictNone,
			nntp.AnswerNotFound: VerdictNone,
			nntp.AnswerCorrupt:  VerdictNone,
			nntp.AnswerMissing:  VerdictArticlesMissing,
		} {
			t.Run(fmt.Sprintf("%s answered %v", shape, answerOf(t, kind)), func(t *testing.T) {
				t.Parallel()
				scripted := answering(kind, err)
				for _, row := range []replay{
					{
						files:   []string{fileXML(1, 1, deadOne, "1:a@x")},
						replies: map[string]scriptedReply{"a@x": {header: scripted}},
					},
					{
						files:   []string{fileXML(1, 1, knownMedia, "1:a@x")},
						replies: map[string]scriptedReply{"a@x": {stat: scripted}},
					},
					{
						files:   []string{fileXML(1, 1, knownMedia, "1:a@x")},
						replies: map[string]scriptedReply{"a@x": {header: scripted}},
					},
				} {
					outcome, gotErr := row.run(t)
					if gotErr == nil || outcome.Verdict != want {
						t.Errorf("outcome = %+v, error = %v, want a failure with %v", outcome, gotErr, want)
					}
				}
			})
		}
	}
}

func TestFoldRules(t *testing.T) {
	t.Parallel()
	articles := proven(VerdictArticlesMissing, "a", "one")
	segments := proven(VerdictSegmentsMissing, "s", "two")
	none := withheld("no", "three")
	for _, row := range []struct {
		name    string
		proofs  []proof
		verdict Verdict
		rule    string
	}{
		{"empty", nil, VerdictNone, "no failed unit"},
		{"one", []proof{articles}, VerdictArticlesMissing, "all"},
		{"agree", []proof{segments, segments}, VerdictSegmentsMissing, "all"},
		{"mixed", []proof{articles, segments}, VerdictNone, "mixed"},
		{"none first", []proof{none, articles}, VerdictNone, "no"},
		{"none last", []proof{articles, none}, VerdictNone, "no"},
		{"none after mixed", []proof{articles, segments, none}, VerdictNone, "no"},
	} {
		got := fold("all", row.proofs...)
		if got.verdict != row.verdict || got.rule != row.rule || len(got.units) != len(row.proofs) {
			t.Errorf(
				"%s: fold = %+v, want %v by %q over %d units",
				row.name,
				got,
				row.verdict,
				row.rule,
				len(row.proofs),
			)
		}
	}
	if got := articles.unless(""); got.verdict != VerdictArticlesMissing {
		t.Errorf("unless without a reason = %+v, want the proof kept", got)
	}
	if got := articles.unless("why"); got.verdict != VerdictNone || got.rule != "why" {
		t.Errorf("unless = %+v, want no verdict by why", got)
	}
}

func TestOutcomeLogsEachUnit(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	folded := fold("all", proven(VerdictArticlesMissing, "a", "one"), withheld("no", "two"))
	logger := zerolog.New(&out)
	logger.Info().Object("outcome", outcomeOf(folded)).Send()
	type logged struct {
		Unit    string `json:"unit"`
		Verdict string `json:"verdict"`
		Rule    string `json:"rule"`
	}
	var got struct {
		Outcome struct {
			logged

			Units []logged `json:"units"`
		} `json:"outcome"`
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Outcome.Verdict != "none" || got.Outcome.Rule != "no" || len(got.Outcome.Units) != 2 ||
		got.Outcome.Units[0].Unit != "one" || got.Outcome.Units[1].Rule != "no" {
		t.Fatalf("logged %s", out.String())
	}
}

func TestBrokerStatOfADeadReleaseIsArticlesMissing(t *testing.T) {
	t.Parallel()
	client := wireServing(t, nntpd.Config{}, nil)
	p := NewParserWithSource(NewArticleBroker(client, 2, 1<<20), 2, zerolog.Nop())
	parsed, err := p.Parse(t.Context(), "release.nzb", []byte(nzbOf(fileXML(1, 1, knownMedia, "1:absent@x"))))
	if !errors.Is(err, customerror.ErrUsenetSegmentMissing) ||
		!strings.Contains(err.Error(), "failed to stat segment release.mkv <absent@x>") {
		t.Fatalf("Parse error = %v, want the STAT probe's missing article", err)
	}
	if parsed.Outcome.Verdict != VerdictArticlesMissing {
		t.Fatalf("outcome = %+v, want articles missing", parsed.Outcome)
	}
}

type panickingSource struct{ scriptSource }

func (panickingSource) Header(context.Context, string, int) (*nntp.YencMetadata, nntp.Answer, error) {
	panic("boom")
}

func TestPanicCarriesNoVerdict(t *testing.T) {
	t.Parallel()
	p := NewParserWithSource(panickingSource{}, 2, zerolog.Nop())
	parsed, err := p.Parse(t.Context(), "release.nzb", []byte(nzbOf(fileXML(1, 1, deadOne, "1:a@x"))))
	if err == nil || parsed.Outcome.Verdict != VerdictNone || parsed.Outcome.Rule != rulePanic {
		t.Fatalf("outcome = %+v, error = %v, want a panic without a verdict", parsed.Outcome, err)
	}
}
