package parser

import (
	"slices"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/nntp"
)

func deadReplies(ids ...string) map[string]scriptedReply {
	replies := make(map[string]scriptedReply, len(ids))
	for _, id := range ids {
		replies[id] = scriptedReply{header: proven430(), stat: proven430()}
	}
	return replies
}

func healthyMovie(index int) string {
	return fileXML(index, 2, "movie.mkv", "1:a@x", "2:b@x", "3:c@x")
}

func TestRefusedGroupCannotFailHealthyContent(t *testing.T) {
	t.Parallel()
	filter := filterOf(config.Config{AllowedExt: []string{"mkv"}})
	for _, row := range []struct {
		name  string
		extra string
	}{
		{"dead sample", fileXML(2, 2, "movie.sample.mkv", "1:d@x")},
		{"sample with a gap", fileXML(2, 2, "movie.sample.mkv", "1:e@x", "3:f@x")},
		{"dead sample archive", fileXML(2, 2, "sample-movie.rar", "1:d@x")},
		{"dead refused extension", fileXML(2, 2, "movie.mp4", "1:d@x")},
		{"dead unidentified sample", fileXML(2, 2, "sample-movie.001", "1:d@x")},
		{"served unidentified sample", fileXML(2, 2, "sample-movie.001", "1:e@x")},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			files := replay{replies: deadReplies("d@x")}
			p := NewParserWithSource(files.source(t), 2, zerolog.Nop()).WithFileFilter(filter)
			nzb, outcome, err := parseAndProcess(
				t.Context(), p, "release.nzb", []byte(nzbOf(healthyMovie(1), row.extra)))
			if err != nil {
				t.Fatalf("the refused file failed the release: %v (outcome %+v)", err, outcome)
			}
			if len(nzb.Files) != 1 || nzb.Files[0].Size != 15 {
				t.Fatalf("files = %+v, want only the movie", nzb.Files)
			}
		})
	}
}

func TestRefusedGroupIsNeverFetched(t *testing.T) {
	t.Parallel()
	source := replay{}.source(t)
	header, stat := source.header, source.stat
	refuse := func(id string) {
		if slices.Contains([]string{"d@x", "e@x"}, id) {
			t.Errorf("article %s of the refused sample was asked for", id)
		}
	}
	source.header = func(id string) (*nntp.YencMetadata, error) { refuse(id); return header(id) }
	source.stat = func(id string) error { refuse(id); return stat(id) }
	p := NewParserWithSource(source, 2, zerolog.Nop()).
		WithFileFilter(filterOf(config.Config{AllowedExt: []string{"mkv"}}))
	nzb, _, err := parseAndProcess(t.Context(), p, "release.nzb", []byte(nzbOf(
		fileXML(1, 2, "movie.sample.mkv", "1:d@x", "2:e@x"), healthyMovie(2),
	)))
	if err != nil {
		t.Fatal(err)
	}
	if nzb.Files[0].Name != "movie.mkv" {
		t.Fatalf("name = %q, want the posted name because the NZB held two files", nzb.Files[0].Name)
	}
}

func TestVerdictOfEachAllowedGroup(t *testing.T) {
	t.Parallel()
	refuse := filterOf(config.Config{AllowedExt: []string{"mkv"}})
	allow := filterOf(config.Config{AllowedExt: []string{"mkv"}, AllowSamples: true})
	deadSample := fileXML(2, 2, "movie.sample.mkv", "1:d@x")
	headerOnly := map[string]scriptedReply{"d@x": {header: proven430()}}
	for _, row := range []replay{
		{
			name: "dead sample beside healthy content, samples allowed", filter: allow,
			files: []string{healthyMovie(1), deadSample}, replies: headerOnly,
			want: VerdictArticlesMissing, text: []string{"1 of 2 file groups failed"},
		},
		{
			name: "dead content beside a healthy sample", filter: refuse,
			files:   []string{fileXML(1, 2, "movie.mkv", "1:d@x"), fileXML(2, 2, "movie.sample.mkv", "1:a@x")},
			replies: deadReplies("d@x"), missing: true, want: VerdictArticlesMissing,
		},
		{
			name: "dead content beside an unproven sample", filter: refuse,
			files:   []string{fileXML(1, 2, "movie.mkv", "1:d@x"), fileXML(2, 2, "movie.sample.mkv", "1:a@x")},
			replies: map[string]scriptedReply{"d@x": {stat: proven430()}, "a@x": {stat: bare430()}},
			missing: true, want: VerdictArticlesMissing,
		},
		{
			name: "dead content beside a dead unidentified sample", filter: refuse,
			files:   []string{fileXML(1, 2, deadOne, "1:d@x"), fileXML(2, 2, "sample-movie.001", "1:e@x")},
			replies: deadReplies("d@x", "e@x"), missing: true, want: VerdictArticlesMissing,
		},
		{
			name: "one dead episode beside a healthy one", filter: refuse,
			files: []string{healthyMovie(1), fileXML(2, 2, "other.mkv", "1:d@x")}, replies: headerOnly,
			want: VerdictArticlesMissing, text: []string{"1 of 2 file groups failed"},
		},
		{
			name: "a gap beside a healthy episode", filter: refuse,
			files: []string{healthyMovie(1), fileXML(2, 2, "other.mkv", "1:e@x", "3:f@x")},
			want:  VerdictSegmentsMissing, text: []string{"1 of 2 file groups failed"},
		},
		{
			name: "an unproven episode beside a healthy one", filter: refuse,
			files:   []string{healthyMovie(1), fileXML(2, 2, "other.mkv", "1:d@x")},
			replies: map[string]scriptedReply{"d@x": {header: bare430()}},
		},
		{
			name: "an unknown file with a refused name and unproven articles", filter: refuse,
			files:   []string{fileXML(1, 2, "movie.mkv", "1:d@x"), fileXML(2, 2, "book.epub.001", "1:e@x")},
			replies: map[string]scriptedReply{"d@x": {stat: proven430()}, "e@x": {header: bare430()}},
			missing: true,
		},
		{
			name: "only refused files", filter: refuse,
			files:   []string{fileXML(1, 2, "one.sample.mkv", "1:d@x"), fileXML(2, 2, "two.sample.mkv", "1:e@x")},
			replies: deadReplies("d@x", "e@x"), missing: true,
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			row.check(t)
		})
	}
}

func TestScreenedGroupsStayInTheParsedNZB(t *testing.T) {
	t.Parallel()
	p := NewParserWithSource(replay{}.source(t), 2, zerolog.Nop()).
		WithFileFilter(filterOf(config.Config{AllowedExt: []string{"mkv"}}))
	parsed, err := p.Parse(t.Context(), "release.nzb", []byte(nzbOf(
		healthyMovie(1), fileXML(2, 2, "movie.sample.mkv", "1:d@x"),
	)))
	if err != nil {
		t.Fatal(err)
	}
	var refused []string
	for _, group := range parsed.Groups {
		if group.refused != refusalNone {
			refused = append(refused, group.BaseName)
		}
	}
	if len(parsed.Groups) != 2 || strings.Join(refused, ",") != "movie.sample" {
		t.Fatalf("groups = %d, refused %v, want both groups with the sample marked", len(parsed.Groups), refused)
	}
}
