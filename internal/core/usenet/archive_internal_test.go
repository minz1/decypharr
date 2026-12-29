package usenet

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
	"github.com/sirrobot01/decypharr/internal/core/usenet/verdict"
)

const fixtures = "../../../pkg/usenet/archive/testdata"

const (
	movieSize = 512 << 10
	smallSize = 96 << 10

	releaseVideo = "Release.mkv"
)

type fixture struct {
	name string
	data []byte
}

func load(tb testing.TB, dir string) []fixture {
	tb.Helper()
	entries, err := os.ReadDir(filepath.Join(fixtures, dir))
	if err != nil {
		tb.Fatal(err)
	}
	out := make([]fixture, len(entries))
	for i, entry := range entries {
		data, readErr := os.ReadFile(filepath.Join(fixtures, dir, entry.Name()))
		if readErr != nil {
			tb.Fatal(readErr)
		}
		out[i] = fixture{entry.Name(), data}
	}
	return out
}

func (s *site) postSet(files []fixture) map[string]*upload {
	out := map[string]*upload{}
	for _, file := range files {
		out[file.name] = s.post(file.name, file.data)
	}
	return out
}

func extracted(tb testing.TB, s *site, got ran, name string, size int) [32]byte {
	tb.Helper()
	if got.FailureReason != "" || len(got.Files) != 1 {
		tb.Fatalf("result = %+v, want one file", got.PipelineResult)
	}
	if want := (ReleaseFile{name, name, int64(size)}); got.Files[0] != want {
		tb.Fatalf("file = %+v, want %+v", got.Files[0], want)
	}
	data := s.content(got.manifest.Files[0])
	if len(data) != size || !bytes.HasPrefix(data, []byte("\x1a\x45\xdf\xa3")) {
		tb.Fatalf("content is %d bytes, not the video", len(data))
	}
	return sha256.Sum256(data)
}

func TestArchivesStreamTheirContent(t *testing.T) {
	t.Parallel()
	for dir, row := range map[string]struct {
		size     int
		name     string
		password string
		kind     meta.FileType
	}{
		"rar4-multi": {movieSize, releaseVideo, "", meta.TypeRAR},
		"rar4-aes":   {movieSize, releaseVideo, "secret", meta.TypeRAR},
		"rar4-hp":    {movieSize, releaseVideo, "secret", meta.TypeRAR},
		"rar5-multi": {movieSize, releaseVideo, "", meta.TypeRAR},
		"rar5-aes":   {movieSize, releaseVideo, "secret", meta.TypeRAR},
		"rar5-hp":    {movieSize, releaseVideo, "secret", meta.TypeRAR},
		"rar5-files": {smallSize, "small.mkv", "", meta.TypeRAR},
		"7z-single":  {smallSize, releaseVideo, "", meta.TypeSevenZip},
		"7z-multi":   {movieSize, releaseVideo, "", meta.TypeSevenZip},
		"7z-aes":     {movieSize, "movie.mkv", "secret", meta.TypeSevenZip},
		"7z-rar":     {movieSize, releaseVideo, "", meta.TypeRAR},
		"zip-stored": {smallSize, "small.mkv", "", meta.TypeZIP},
		"zip-split":  {movieSize, releaseVideo, "", meta.TypeZIP},
	} {
		t.Run(dir, func(t *testing.T) {
			t.Parallel()
			s := newSite(t)
			s.postSet(load(t, dir))
			filename := "Release.nzb"
			if row.password != "" {
				filename = "Release{{" + row.password + "}}.nzb"
			}
			got := s.run(filename)
			extracted(t, s, got, row.name, row.size)
			file := got.manifest.Files[0]
			if file.Type != row.kind || !file.Stored || file.Password != row.password ||
				file.Encrypted != (row.password != "") || got.manifest.Password != row.password {
				t.Fatalf("file = %+v", file)
			}
		})
	}
}

func TestPasswordSources(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(s *site, r *Request){
		"the request": func(_ *site, r *Request) { r.Password = "secret" },
		"the NZB head after a wrong one": func(s *site, r *Request) {
			s.head = []string{"wrong", "secret"}
			r.Content = s.document()
		},
		"a padded one": func(_ *site, r *Request) { r.Password = " secret " },
		"a wrong one before the right name": func(_ *site, r *Request) {
			r.Password = "nope"
			r.Filename = "Release{{secret}}.nzb"
		},
	} {
		for dir, output := range map[string]string{
			"rar5-aes": releaseVideo, "rar5-hp": releaseVideo, "7z-aes": "movie.mkv", "rar4-aes": releaseVideo,
		} {
			t.Run(dir+" from "+name, func(t *testing.T) {
				t.Parallel()
				s := newSite(t)
				s.postSet(load(t, dir))
				got := s.run("Release.nzb", func(r *Request, _ *Config) { set(s, r) })
				extracted(t, s, got, output, movieSize)
			})
		}
	}
}

func TestUnusableArchivesAreRejectedWithoutAVerdict(t *testing.T) {
	t.Parallel()
	for name, row := range map[string]struct{ dir, password, reason string }{
		"rar data, no password":    {"rar5-aes", "", lockedRelease},
		"rar header, no password":  {"rar5-hp", "", lockedRelease},
		"rar header, bad password": {"rar5-hp", "wrong", lockedRelease},
		"7z, no password":          {"7z-aes", "", lockedRelease},
		"zipcrypto":                {"zip-crypt", "secret", lockedRelease},
		"compressed rar":           {"rar5-compressed", "", compressedRelease},
		"compressed 7z":            {"7z-compressed", "", compressedRelease},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSite(t)
			s.postSet(load(t, row.dir))
			got := s.run("Release.nzb", func(r *Request, _ *Config) { r.Password = row.password })
			refused(t, got, row.reason)
			if got.Retryable {
				t.Fatal("a rejected release is not retryable")
			}
		})
	}
}

func TestACorruptContainerIsRejected(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.post("movie.rar", blob("Rar!\x1a\x07\x01\x00", 3*testPart))
	refused(t, s.run("Release.nzb"), unreadableArchive)
}

func TestArchiveEntriesAreFiltered(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.postSet(load(t, "rar5-files"))
	got := s.run("Release.nzb", func(r *Request, _ *Config) { r.Rules.Allowed = []string{"nfo", "mkv"} })
	names := []string{}
	for _, file := range got.Files {
		names = append(names, file.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"movie.nfo", "small.mkv"}) {
		t.Fatalf("files = %v (%s)", names, got.FailureReason)
	}
}

func TestAnArchiveWithNothingWantedIsNoRelease(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.postSet(load(t, "rar5-files"))
	got := s.run("Release.nzb", func(r *Request, _ *Config) { r.Rules.Allowed = []string{"epub"} })
	refused(t, got, "no eligible release files")
}

func TestObfuscatedRARVolumesJoin(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	for i, file := range load(t, "rar5-multi") {
		s.post("Qw8rT2yU9iOp4aSd"+string(rune('A'+i))+".rar", file.data)
	}
	extracted(t, s, s.run("Release.nzb"), releaseVideo, movieSize)
}

func TestObfuscatedSevenZipVolumesAreClaimed(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	for i, file := range load(t, "7z-multi") {
		s.post("Qw8rT2yU9iOp4aSd"+string(rune('A'+i)), file.data)
	}
	extracted(t, s, s.run("Release.nzb"), releaseVideo, movieSize)
}

func TestSplitZIPNeedsBothEnds(t *testing.T) {
	t.Parallel()
	whole := newSite(t)
	whole.postSet(load(t, "zip-split"))
	intact := extracted(t, whole, whole.run("Release.nzb"), releaseVideo, movieSize)

	stored := newSite(t)
	stored.postSet(load(t, "rar5-multi"))
	if intact != extracted(t, stored, stored.run("Release.nzb"), releaseVideo, movieSize) {
		t.Fatal("the split ZIP does not hold the movie")
	}

	for name, row := range map[string]struct {
		change func(files []fixture) []fixture
		reason string
	}{
		"no last volume": {
			func(f []fixture) []fixture {
				return slices.DeleteFunc(f, func(x fixture) bool { return x.name == "movie.zip" })
			},
			"the split ZIP has no closing volume",
		},
		"no first volume": {
			func(f []fixture) []fixture {
				return slices.DeleteFunc(f, func(x fixture) bool { return x.name == "movie.z01" })
			},
			"the first volume is not the start of the ZIP",
		},
		"no middle volume": {
			func(f []fixture) []fixture {
				return slices.DeleteFunc(f, func(x fixture) bool { return x.name == "movie.z04" })
			},
			"do not match its end of central directory",
		},
		"last volume without a central directory": {
			func(f []fixture) []fixture {
				for i := range f {
					if f[i].name == "movie.zip" {
						f[i].data = blob("", len(f[i].data))
					}
				}
				return f
			},
			"no end of central directory",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSite(t)
			s.postSet(row.change(load(t, "zip-split")))
			refused(t, s.run("Release.nzb"), row.reason)
		})
	}
}

func TestMissingArchiveArticlesAreReported(t *testing.T) {
	t.Parallel()
	for name, row := range map[string]struct {
		dir, volume string
		check       func(tb testing.TB, got ran)
	}{
		"first volume": {"rar5-multi", "movie.part01.rar", articlesMissing},
		"last volume":  {"rar5-multi", "movie.part17.rar", articlesMissing},
		"a locked last volume": {"rar5-aes", "movie.part09.rar", func(tb testing.TB, got ran) {
			refused(tb, got, lockedRelease)
		}},
		"a 7z end header":     {"7z-multi", "movie.7z.009", unscreened},
		"a ZIP last volume":   {"zip-split", "movie.zip", unscreened},
		"an inner first part": {"7z-single", "movie.7z", articlesMissing},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSite(t)
			files := s.postSet(load(t, row.dir))
			s.source.drop(files[row.volume].ids...)
			row.check(t, s.run("Release.nzb"))
		})
	}
}

func TestAMissingLastArticleIsFoundBySTAT(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	data := video(4 * testPart)
	file := s.post("Movie.mkv", data)
	s.source.drop(file.ids[3])
	articlesMissing(t, s.run("Release.nzb"))
}

func TestAnUnpostedLastVolumeIsNotPublished(t *testing.T) {
	t.Parallel()
	for dir, reason := range map[string]string{
		"rar4-multi": verdict.ReasonNothingLeft, "rar5-multi": "cut short", "rar5-aes": "cut short", "7z-multi": unreadableArchive,
	} {
		t.Run(dir, func(t *testing.T) {
			t.Parallel()
			s := newSite(t)
			files := load(t, dir)
			s.postSet(files[:len(files)-1])
			got := s.run("Release{{secret}}.nzb")
			refused(t, got, reason)
			if got.Retryable {
				t.Fatal("a cut archive is not retryable")
			}
		})
	}
}

func TestAZIPCommentHoldingAnEndSignatureIsAccepted(t *testing.T) {
	t.Parallel()
	for name, comment := range map[string]string{
		"at its end":         "notes PK\x05\x06",
		"with a record":      "PK\x05\x06" + strings.Repeat("\x00", 18) + "tail",
		"fake record at end": "PK\x05\x06" + strings.Repeat("\x00", 18),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files := load(t, "zip-split")
			for i := range files {
				if files[i].name == "movie.zip" {
					data := slices.Clone(files[i].data)
					binary.LittleEndian.PutUint16(data[len(data)-2:], uint16(len(comment)))
					files[i].data = append(bytes.Clone(data), comment...)
				}
			}
			s := newSite(t)
			s.postSet(files)
			extracted(t, s, s.run("Release.nzb"), releaseVideo, movieSize)
		})
	}
}

func TestASingleWrongPasswordPublishesNothing(t *testing.T) {
	t.Parallel()
	for _, dir := range []string{"rar4-aes", "rar5-aes", "7z-aes"} {
		t.Run(dir, func(t *testing.T) {
			t.Parallel()
			s := newSite(t)
			s.postSet(load(t, dir))
			got := s.run("Release.nzb", func(r *Request, _ *Config) { r.Password = "wrong" })
			refused(t, got, lockedRelease)
			if got.Retryable {
				t.Fatal("a wrong password is not retryable")
			}
		})
	}
}

func rar4EncryptedStored(name string, size int) []byte {
	main := make([]byte, 13)
	main[2] = 0x73
	binary.LittleEndian.PutUint16(main[5:], uint16(len(main)))
	binary.LittleEndian.PutUint16(main[0:], uint16(crc32.ChecksumIEEE(main[2:])))

	head := make([]byte, 32+len(name)+8)
	head[2] = 0x74
	binary.LittleEndian.PutUint16(head[3:], 0x8000|0x0004|0x0400)
	binary.LittleEndian.PutUint16(head[5:], uint16(len(head)))
	binary.LittleEndian.PutUint32(head[7:], uint32(size))
	binary.LittleEndian.PutUint32(head[11:], uint32(size))
	head[24] = 29
	head[25] = 0x30
	binary.LittleEndian.PutUint16(head[26:], uint16(len(name)))
	copy(head[32:], name)
	binary.LittleEndian.PutUint16(head[0:], uint16(crc32.ChecksumIEEE(head[2:])))

	out := make([]byte, 0, 7+len(main)+len(head)+size)
	out = append(out, "Rar!\x1a\x07\x00"...)
	out = append(out, main...)
	out = append(out, head...)
	return append(out, make([]byte, size)...)
}

func TestAnUnprovenEncryptedRAR4EntryIsRejected(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.post("release.rar", rar4EncryptedStored("track.mp3", maxSummedFile+16))
	got := s.run("Release.nzb", func(r *Request, _ *Config) {
		r.Password = "wrong"
		r.Rules.Allowed = []string{"mp3"}
	})
	refused(t, got, lockedRelease)
	if got.Retryable {
		t.Fatal("an unproven password is not retryable")
	}
}
