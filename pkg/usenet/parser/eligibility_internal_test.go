package parser

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
)

func filterOf(cfg config.Config) func(string, int64) error { return (&cfg).ValidateFileAllowed }

func namedGroup(kind storage.NZBFileType, base string, files ...string) *FileGroup {
	group := &FileGroup{BaseName: base, Type: kind}
	for _, name := range files {
		group.Files = append(group.Files, manifest.File{Filename: name})
	}
	return group
}

func TestNameRefusalRows(t *testing.T) {
	t.Parallel()
	mkv := filterOf(config.Config{AllowedExt: []string{"mkv"}})
	small := filterOf(config.Config{AllowedExt: []string{"mkv"}, MinFileSize: "100MB"})
	large := filterOf(config.Config{AllowedExt: []string{"mkv"}, MaxFileSize: "1MB"})
	media := func(name string) *FileGroup {
		return namedGroup(storage.NZBFileTypeMedia, strings.TrimSuffix(name, ".mkv"), name)
	}
	renamed := namedGroup(storage.NZBFileTypeRar, "a1b2", "a1b2.rar")
	renamed.ActualFilename = "sample-extra.rar"
	for _, row := range []struct {
		name   string
		filter func(string, int64) error
		in     nameInput
		want   refusal
	}{
		{"unknown opaque name", mkv, unknownFileName{"a8f3k2q9z7", "release"}, refusalNone},
		{"unknown sample name", mkv, unknownFileName{"sample-clip.001", "release"}, refusalSample},
		{"unknown inside a sample NZB", mkv, unknownFileName{"a8f3k2q9z7", "sample-clip.mkv"}, refusalSample},
		{"unknown inside an NZB that renames to a sample", mkv, unknownFileName{"a8f3", "release.sample"}, refusalSample},
		{"unknown split of a refused extension", mkv, unknownFileName{"book.epub.001", "release"}, refusalExtension},
		{"unknown split of an allowed extension", mkv, unknownFileName{"movie.mkv.001", "release"}, refusalNone},
		{"unknown split under a minimum size", small, unknownFileName{"movie.mkv.001", "release"}, refusalSize},
		{"unknown split under a maximum size", large, unknownFileName{"movie.mkv.001", "release"}, refusalSize},
		{"unknown split of a RAR", mkv, unknownFileName{"movie.rar.001", "release"}, refusalNone},
		{"unknown split of a ZIP", mkv, unknownFileName{"movie.zip.001", "release"}, refusalNone},
		{"media", mkv, mediaGroupNames{media("movie.mkv"), "release"}, refusalNone},
		{"media sample", mkv, mediaGroupNames{media("movie.sample.mkv"), "release"}, refusalSample},
		{"media renamed to a sample", mkv, mediaGroupNames{media("movie.mkv"), "release.sample"}, refusalSample},
		{"media under a minimum size", small, mediaGroupNames{media("movie.mkv"), "release"}, refusalSize},
		{"media under a maximum size", large, mediaGroupNames{media("movie.mkv"), "release"}, refusalSize},
		{
			"RAR inside a sample NZB", mkv,
			groupNames(namedGroup(storage.NZBFileTypeRar, "movie", "movie.part1.rar"), "sample-clip"), refusalNone,
		},
		{
			"ZIP inside a sample NZB", mkv,
			groupNames(namedGroup(storage.NZBFileTypeZip, "movie", "movie.zip"), "sample-clip"), refusalNone,
		},
		{
			"ZIP named a sample", mkv,
			otherGroupNames{namedGroup(storage.NZBFileTypeZip, "x", "sample-x.zip")}, refusalSample,
		},
		{"joined group renamed to a sample", mkv, joinedGroupNames{renamed}, refusalSample},
		{"no filter", nil, mediaGroupNames{media("movie.sample.mkv"), "release"}, refusalNone},
	} {
		p := (&NZBParser{}).WithFileFilter(row.filter)
		if got := p.nameRefusal(row.in); got != row.want {
			t.Errorf("%s: refusal = %v, want %v", row.name, got, row.want)
		}
	}
}

func TestRefusalIsTypedNotText(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		err  error
		want refusal
	}{
		{nil, refusalNone},
		{fmt.Errorf("x: %w", config.ErrFileIsSample), refusalSample},
		{fmt.Errorf("x: %w", config.ErrFileExtNotAllowed), refusalExtension},
		{errors.New(config.ErrFileIsSample.Error()), refusalSize},
	} {
		p := (&NZBParser{}).WithFileFilter(func(string, int64) error { return row.err })
		if got, err := p.refusalOf("movie.mkv", 1); got != row.want || !errors.Is(err, row.err) {
			t.Errorf("refusalOf(%v) = (%v, %v), want %v with the raw error", row.err, got, err, row.want)
		}
	}
}

func twoMedia(t *testing.T, filter func(string, int64) error) (*storage.NZB, error) {
	t.Helper()
	p := NewParserWithSource(scriptSource{tb: t, header: healthyHeader}, 2, zerolog.Nop()).WithFileFilter(filter)
	nzb, _, err := parseAndProcess(t.Context(), p, "release.nzb", []byte(nzbOf(
		fileXML(1, 2, "movie.mkv", "1:a@x", "2:b@x", "3:c@x"),
		fileXML(2, 2, "sample.mkv", "1:d@x", "2:e@x", "3:f@x"),
	)))
	return nzb, err
}

func TestOutputsKeepAcceptedFiles(t *testing.T) {
	t.Parallel()
	nzb, err := twoMedia(t, filterOf(config.Config{AllowedExt: []string{"mkv"}}))
	if err != nil {
		t.Fatal(err)
	}
	if len(nzb.Files) != 1 || nzb.Files[0].Name != "movie.mkv" {
		t.Fatalf("files = %+v, want only movie.mkv", nzb.Files)
	}
}

func TestAllOutputsRefusedKeepsLastError(t *testing.T) {
	t.Parallel()
	last := errors.New("refused sample.mkv")
	_, err := twoMedia(t, func(name string, size int64) error {
		switch {
		case size != 15:
			return nil
		case name == "sample.mkv":
			return last
		}
		return errors.New("refused " + name)
	})
	if !errors.Is(err, last) || !strings.Contains(err.Error(), "all files were skipped") {
		t.Fatalf("err = %v, want every file skipped with the last refusal", err)
	}
}

func TestEligibilityReadsFilterAtEachStage(t *testing.T) {
	t.Parallel()
	refuse := false
	source := scriptSource{tb: t, header: provenHeaders}
	p := NewParserWithSource(source, 1, zerolog.Nop()).WithFileFilter(func(string, int64) error {
		if refuse {
			return config.ErrFileIsSample
		}
		return nil
	})
	parsed, err := p.Parse(t.Context(), "release.nzb", []byte(nzbOf(fileXML(1, 1, "movie.part1.rar", "1:a@x"))))
	if err != nil {
		t.Fatal(err)
	}
	refuse = true
	_, outcome, err := p.Process(t.Context(), parsed)
	if err == nil || outcome.Verdict != VerdictNone {
		t.Fatalf("outcome = %+v, err = %v, want the filter read again at Process", outcome, err)
	}
	refuse = false
	_, outcome, err = p.Process(t.Context(), parsed)
	if err == nil || outcome.Verdict != VerdictArticlesMissing {
		t.Fatalf("outcome = %+v, err = %v, want an articles verdict once the name is allowed", outcome, err)
	}
}
