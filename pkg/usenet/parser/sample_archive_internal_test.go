package parser

import (
	"strings"
	"testing"
)

type sampleArchiveRelease struct {
	name  string
	files []postedFile
	dead  []string
}

func (r sampleArchiveRelease) post(t *testing.T) (*memBackend, []byte) {
	t.Helper()
	backend, document := post(t, r.name, "", r.files)
	for _, file := range r.files {
		for _, name := range r.dead {
			if file.name != name {
				continue
			}
			for part := range len(file.data)/articleSize + 1 {
				delete(backend.articles, articleID(r.name, name, part))
			}
		}
	}
	return backend, document
}

func sampleNamedMovie(t *testing.T) postedFile {
	t.Helper()
	movie := craftedRAR{members: []craftedMember{{name: "movie.mkv", data: movieData(30_000)}}}
	return postedFile{name: "sample-upload.rar", data: movie.bytes(t)}
}

func TestHealthyArchiveWithASampleNameIsNotSkipped(t *testing.T) {
	t.Parallel()
	other := postedFile{name: "other.mkv", data: movieData(30_000)}
	release := sampleArchiveRelease{
		name: "healthy", files: []postedFile{sampleNamedMovie(t), other}, dead: []string{other.name},
	}
	backend, document := release.post(t)
	p := backend.parser()
	parsed, err := p.Parse(t.Context(), "release.nzb", document)
	if err != nil {
		t.Fatalf("Parse: %v (outcome %+v), want the archive found", err, parsed.Outcome)
	}
	_, outcome, err := p.Process(t.Context(), parsed)
	if err == nil || !strings.Contains(err.Error(), "1 of 2 file groups failed") || outcome.Verdict != VerdictNone {
		t.Fatalf("outcome = %+v, error = %v, want the dead file reported without a verdict", outcome, err)
	}
	for name, group := range parsed.Groups {
		if !isArchive(group.Type) {
			delete(parsed.Groups, name)
		}
	}
	nzb, _, err := p.Process(t.Context(), parsed)
	if err != nil || len(nzb.Files) != 1 || nzb.Files[0].InternalPath != "movie.mkv" {
		t.Fatalf("NZB = %+v, error = %v, want movie.mkv from the archive", nzb, err)
	}
}

func TestArchiveWithASampleName(t *testing.T) {
	t.Parallel()
	movie := postedFile{name: "feature.mkv", data: movieData(30_000)}
	named := sampleNamedMovie(t)
	broken := postedFile{name: named.name, data: append([]byte(nil), named.data...)}
	broken.data[13] ^= 0xff
	for _, row := range []struct {
		release sampleArchiveRelease
		want    Verdict
		files   []string
	}{
		{
			release: sampleArchiveRelease{name: "both healthy", files: []postedFile{named, movie}},
			files:   []string{"feature.mkv", "movie.mkv"},
		},
		{
			release: sampleArchiveRelease{name: "dead", files: []postedFile{named, movie}, dead: []string{named.name}},
			files:   []string{"feature.mkv"},
		},
		{
			release: sampleArchiveRelease{name: "broken", files: []postedFile{broken, movie}},
			files:   []string{"feature.mkv"},
		},
		{
			release: sampleArchiveRelease{
				name: "all dead", files: []postedFile{named, movie}, dead: []string{named.name, movie.name},
			},
			want: VerdictArticlesMissing,
		},
		{release: sampleArchiveRelease{name: "alone and dead", files: []postedFile{named}, dead: []string{named.name}}},
	} {
		t.Run(row.release.name, func(t *testing.T) {
			t.Parallel()
			backend, document := row.release.post(t)
			nzb, outcome, err := parseAndProcess(t.Context(), backend.parser(), "release.nzb", document)
			if (err == nil) != (len(row.files) > 0) || outcome.Verdict != row.want {
				t.Fatalf("outcome = %+v, error = %v, want %v and files %v", outcome, err, row.want, row.files)
			}
			if err != nil {
				return
			}
			got := map[string]bool{}
			for _, file := range nzb.Files {
				got[file.Name] = true
			}
			for _, name := range row.files {
				if !got[name] || len(got) != len(row.files) {
					t.Fatalf("files = %v, want %v", got, row.files)
				}
			}
		})
	}
}
