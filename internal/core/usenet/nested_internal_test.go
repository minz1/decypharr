package usenet

import (
	"archive/zip"
	"bytes"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
)

type zipped struct {
	name   string
	data   []byte
	method uint16
}

func zipOf(tb testing.TB, entries ...zipped) []byte {
	tb.Helper()
	var out bytes.Buffer
	writer := zip.NewWriter(&out)
	for _, entry := range entries {
		to, err := writer.CreateHeader(&zip.FileHeader{Name: entry.name, Method: entry.method})
		if err != nil {
			tb.Fatal(err)
		}
		if _, err = to.Write(entry.data); err != nil {
			tb.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		tb.Fatal(err)
	}
	return out.Bytes()
}

func wrapped(tb testing.TB, levels int, data []byte) []byte {
	tb.Helper()
	name := "movie.mkv"
	for range levels {
		data = zipOf(tb, zipped{name: name, data: data})
		name = "inner.zip"
	}
	return data
}

func TestNestedArchivesAreOpened(t *testing.T) {
	t.Parallel()
	for _, levels := range []int{2, maxArchiveDepth} {
		s := newSite(t)
		movie := video(2 * testPart)
		s.post("Movie.zip", wrapped(t, levels, movie))
		got := s.run("Release.nzb")
		s.expect(got, map[string][]byte{"Release.mkv": movie})
		if got.manifest.Files[0].Type != meta.TypeZIP || got.manifest.Files[0].InternalPath != "movie.mkv" {
			t.Fatalf("file = %+v", got.manifest.Files[0])
		}
	}
}

func TestNestingIsBounded(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.post("Movie.zip", wrapped(t, maxArchiveDepth+1, video(testPart)))
	contentRejected(t, s.run("Release.nzb"), "nested too deeply")
}

func TestABrokenInnerArchiveIsRejected(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.post("Movie.zip", zipOf(t, zipped{name: "inner.zip", data: blob("PK\x03\x04", testPart)}))
	contentRejected(t, s.run("Release.nzb"), unreadableArchive)
}

func TestInnerVolumesAreOrdered(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	var entries []zipped
	for _, volume := range load(t, "rar5-multi") {
		entries = append([]zipped{{name: "sub/" + volume.name, data: volume.data}}, entries...)
	}
	s.post("Movie.zip", zipOf(t, entries...))
	extracted(t, s, s.run("Release.nzb"), releaseVideo, movieSize)
}

func TestArchiveEntriesKeepDistinctNames(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	first, second := video(testPart), video(testPart+1)
	s.post("Discs.zip", zipOf(t,
		zipped{name: "cd1/movie.mkv", data: first},
		zipped{name: "cd2/", data: nil},
		zipped{name: "cd2/movie.mkv", data: second},
		zipped{name: "cd2/empty.mkv", data: nil},
	))
	got := s.run("Release.nzb")
	s.expect(got, map[string][]byte{"movie.mkv": first, "movie (2).mkv": second})
	if got.manifest.Files[1].InternalPath != "cd2/movie.mkv" {
		t.Fatalf("path = %q", got.manifest.Files[1].InternalPath)
	}
}

func TestACompressedInnerVolumeIsACompressedRelease(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.post("Movie.zip", zipOf(t, zipped{name: "inner.rar", data: video(testPart), method: zip.Deflate}))
	contentRejected(t, s.run("Release.nzb"), compressedRelease)
}

func TestEntryPaths(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		`./a\b.mkv`: "a/b.mkv", " /x/y.mkv ": "x/y.mkv", "  ": "", "./": "",
	} {
		if got := entryPath(in); got != want {
			t.Errorf("entryPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAShortUnwantedEntryIsSkipped(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	files := load(t, "rar5-multi")
	s.postSet(files[:len(files)-1])
	got := s.run("Release.nzb", func(r *Request, _ *Config) { r.Rules.Allowed = []string{"nfo"} })
	contentRejected(t, got, "no eligible release files")
}
