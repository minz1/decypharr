package parser

import (
	stdzip "archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
)

type archiveSite struct {
	name     string
	dir      string
	password string
	damage   func(files []postedFile)
	want     Verdict
	stubbed  Verdict
	text     string
}

func flip(file, at int) func([]postedFile) {
	return func(files []postedFile) {
		data := bytes.Clone(files[file].data)
		target := at
		if target < 0 {
			target += len(data)
		}
		data[target] ^= 0xff
		files[file].data = data
	}
}

func flipMagic(magic string) func([]postedFile) {
	return func(files []postedFile) { flip(0, bytes.Index(files[0].data, []byte(magic)))(files) }
}

func flipPackedHeader(files []postedFile) {
	const startHeader, headerPos = 32, 12
	at := startHeader + int(binary.LittleEndian.Uint64(files[0].data[headerPos:]))
	flip(0, at-9)(files)
}

func archiveSites() []archiveSite {
	const (
		encrypted   = VerdictArchiveEncrypted
		unsupported = VerdictArchiveUnsupported
		broken      = VerdictArchiveBroken
	)
	return []archiveSite{
		{
			name:    "RAR5 headers, no password",
			dir:     "rar5-hp",
			want:    encrypted,
			stubbed: encrypted,
			text:    "password required",
		},
		{name: "RAR5 headers, wrong password", dir: "rar5-hp", password: "no", want: encrypted, stubbed: encrypted},
		{
			name:    "RAR5 files, no password",
			dir:     "rar5-aes",
			want:    encrypted,
			stubbed: encrypted,
			text:    "without a usable key",
		},
		{name: "RAR5 files, wrong password", dir: "rar5-aes", password: "no", want: encrypted, stubbed: encrypted},
		{name: "RAR4 headers, no password", dir: "rar4-hp", want: encrypted, stubbed: encrypted},
		{name: "RAR4 headers, wrong password", dir: "rar4-hp", password: "no", want: encrypted, stubbed: encrypted},
		{name: "RAR4 files, no password", dir: "rar4-aes", want: encrypted, stubbed: encrypted},
		{name: "7z header, no password", dir: "7z-aes", want: encrypted, stubbed: encrypted},
		{name: "7z header, wrong password", dir: "7z-aes", password: "no", want: encrypted, stubbed: encrypted},
		{name: "ZIP crypt, no password", dir: "zip-crypt", want: encrypted, stubbed: encrypted},
		{
			name:     "ZIP crypt with its password",
			dir:      "zip-crypt",
			password: "secret",
			want:     unsupported,
			stubbed:  unsupported,
		},
		{name: "compressed RAR", dir: "rar5-compressed", want: unsupported, stubbed: unsupported, text: "1 compressed"},
		{name: "compressed 7z", dir: "7z-compressed", want: unsupported, stubbed: unsupported},
		{name: "deflated ZIP", dir: "zip-deflate", want: unsupported, stubbed: unsupported},
		{name: "RAR5 header checksum", dir: "rar5-files", damage: flip(0, 13), want: broken, stubbed: broken},
		{name: "RAR4 header checksum", dir: "rar4-multi", damage: flip(16, 15), want: broken, stubbed: broken},
		{name: "7z start header checksum", dir: "7z-single", damage: flip(0, 8), want: broken},
		{name: "7z header checksum", dir: "7z-single", damage: flip(0, -1), want: broken, stubbed: broken},
		{name: "7z header checksum in a set", dir: "7z-multi", damage: flip(8, -1), want: broken, stubbed: broken},
		{
			name:    "7z packed header checksum",
			dir:     "7z-solid",
			damage:  flipPackedHeader,
			want:    broken,
			stubbed: broken,
		},
		{name: "ZIP local header", dir: "zip-stored", damage: flip(0, 0), want: broken},
		{name: "ZIP central directory", dir: "zip-stored", damage: flipMagic("PK\x01\x02"), want: broken},
	}
}

func (s archiveSite) files(tb testing.TB) []postedFile {
	tb.Helper()
	files := fixtureFiles(tb, s.dir)
	if s.damage != nil {
		s.damage(files)
	}
	return files
}

func behindStub(files []postedFile) []postedFile {
	files = slices.Clone(files)
	first := max(0, slices.IndexFunc(files, func(f postedFile) bool { return strings.HasSuffix(f.name, ".rar") }))
	files[first].data = slices.Concat(bytes.Repeat([]byte("MZ stub "), 2000), files[first].data)
	return files
}

func listed(p *NZBParser) *NZBParser {
	return p.WithFileFilter((&config.Config{AllowedExt: []string{"mkv", "nfo"}}).ValidateFileAllowed)
}

func TestArchiveSiteVerdicts(t *testing.T) {
	t.Parallel()
	for _, site := range archiveSites() {
		t.Run(site.name, func(t *testing.T) {
			t.Parallel()
			for name, row := range map[string]struct {
				files []postedFile
				want  Verdict
			}{
				"plain":       {site.files(t), site.want},
				"behind stub": {behindStub(site.files(t)), site.stubbed},
			} {
				backend, document := post(t, site.dir, site.password, row.files)
				_, outcome, err := parseAndProcess(t.Context(), listed(backend.parser()), "release.nzb", document)
				if err == nil || !strings.Contains(err.Error(), site.text) {
					t.Fatalf("%s: error = %v, want one with %q", name, err, site.text)
				}
				if outcome.Verdict != row.want || outcome.Rule == "" {
					t.Errorf("%s: outcome = %+v, want %v (error %v)", name, outcome, row.want, err)
				}
			}
		})
	}
}

func TestTransientReadAtEveryArchiveSiteStaysRaw(t *testing.T) {
	t.Parallel()
	for _, site := range archiveSites() {
		for _, cause := range []error{errors.New("connection reset by peer"), io.EOF, io.ErrUnexpectedEOF} {
			t.Run(fmt.Sprintf("%s, %v", site.name, cause), func(t *testing.T) {
				t.Parallel()
				site.checkTransientReads(t, cause)
			})
		}
	}
}

func (s archiveSite) checkTransientReads(t *testing.T, cause error) {
	t.Helper()
	backend, document := post(t, s.dir, s.password, s.files(t))
	listed := 0
	for id := range backend.articles {
		touched, outcome, err := processFailing(t, backend, document, id, cause)
		if !touched {
			continue
		}
		if outcome.Verdict != VerdictNone {
			t.Errorf("article %s fails with %v: outcome %+v, want no verdict", id, cause, outcome)
		}
		if outcome.Rule == ruleSizeUnread {
			continue
		}
		listed++
		if !errors.Is(err, cause) && (!errors.Is(cause, io.EOF) || !errors.Is(err, io.ErrUnexpectedEOF)) {
			t.Errorf("article %s fails with %v: outcome %+v, error %v, want the raw error", id, cause, outcome, err)
		}
	}
	if listed == 0 {
		t.Fatal("no article of the archive was read")
	}
}

func processFailing(
	t *testing.T,
	backend *memBackend,
	document []byte,
	id string,
	cause error,
) (bool, Outcome, error) {
	t.Helper()
	copied := &memBackend{tb: backend.tb, articles: backend.articles}
	p := listed(copied.parser())
	parsed, err := p.Parse(t.Context(), "release.nzb", document)
	if err != nil {
		t.Fatal(err)
	}
	var touched atomic.Bool
	copied.failing = func(asked string) error {
		if asked != id {
			return nil
		}
		touched.Store(true)
		return cause
	}
	_, outcome, err := p.Process(t.Context(), parsed)
	return touched.Load(), outcome, err
}

func TestArchiveVerdictNeedsConfirmedVolumeSizes(t *testing.T) {
	t.Parallel()
	site := archiveSite{dir: "rar5-multi", damage: flip(16, 13)}
	run := func(t *testing.T, tamper func(b *memBackend, middle string)) Outcome {
		t.Helper()
		files := site.files(t)
		backend, document := post(t, site.dir, "", files)
		tamper(backend, articleID(site.dir, files[7].name, 0))
		_, outcome, err := parseAndProcess(t.Context(), backend.parser(), "release.nzb", document)
		if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
			t.Fatalf("error = %v, want the damaged header", err)
		}
		return outcome
	}
	for _, row := range []struct {
		name   string
		tamper func(b *memBackend, middle string)
		want   Verdict
		rule   string
	}{
		{"every size matches", func(*memBackend, string) {}, VerdictArchiveBroken, ""},
		{"a middle volume was posted with another size", func(b *memBackend, middle string) {
			changed := b.articles[middle]
			changed.meta.Size++
			b.articles[middle] = changed
		}, VerdictNone, "a volume size differs from the posted one"},
		{"a middle volume cannot be asked", func(b *memBackend, middle string) {
			b.failing = func(id string) error {
				if id == middle {
					return io.EOF
				}
				return nil
			}
		}, VerdictNone, ruleSizeUnread},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			outcome := run(t, row.tamper)
			if outcome.Verdict != row.want || row.rule != "" && outcome.Rule != row.rule {
				t.Fatalf("outcome = %+v, want %v by %q", outcome, row.want, row.rule)
			}
		})
	}
}

func TestBrokenArchiveNeedsVolumesInProvenOrder(t *testing.T) {
	t.Parallel()
	broken := func(names func(i int) string, skip int) Outcome {
		files := archiveSite{dir: "7z-multi", damage: flip(8, -1)}.files(t)
		for i := range files {
			files[i].name = names(i)
		}
		backend, document := post(t, "order", "", slices.Delete(files, skip, skip+min(skip, 1)))
		_, outcome, err := parseAndProcess(t.Context(), backend.parser(), "release.nzb", document)
		if err == nil {
			t.Fatal("a damaged archive was listed")
		}
		return outcome
	}
	numbered := func(i int) string { return fmt.Sprintf("movie.7z.%03d", i+1) }
	if got := broken(numbered, 0); got.Verdict != VerdictArchiveBroken {
		t.Errorf("numbered volumes: outcome = %+v, want a broken archive", got)
	}
	if got := broken(numbered, 3); got.Verdict != VerdictNone {
		t.Errorf("a volume is not in the NZB: outcome = %+v, want no verdict", got)
	}
	obfuscated := func(i int) string { return fmt.Sprintf("%08x", 0xa8f3b2c1+i*7919) }
	if got := broken(obfuscated, 0); got.Verdict != VerdictNone {
		t.Errorf("obfuscated volumes: outcome = %+v, want no verdict", got)
	}
}

func TestInProvenOrder(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		names []string
		want  bool
	}{
		{[]string{"a8f3k2"}, true},
		{[]string{"x.rar", "x.r00", "x.r01"}, true},
		{[]string{"x.part1.rar", "x.part2.rar"}, true},
		{[]string{"x.7z.001", "x.7z.002"}, true},
		{[]string{"x.part2.rar", "x.part3.rar"}, false},
		{[]string{"x.rar", "x.r01"}, false},
		{[]string{"x.part1.rar", "x.part1.rar"}, false},
		{[]string{"a8f3k2", "q7z9w2"}, false},
	} {
		var volumes []archiveVolume
		for i, name := range row.names {
			volumes = append(volumes, archiveVolume{name: name, size: 1, segments: []storage.NZBSegment{
				{MessageID: fmt.Sprintf("%d@x", i), Bytes: 1},
			}})
		}
		set, err := newArchiveSet(storage.NZBFileTypeRar, "x", volumes)
		if err != nil {
			t.Fatal(err)
		}
		if got := set.inProvenOrder(); got != row.want {
			t.Errorf("%v: in order = %v, want %v", row.names, got, row.want)
		}
	}
}

func zipOf(tb testing.TB, method uint16, files map[string][]byte) []byte {
	tb.Helper()
	var out bytes.Buffer
	writer := stdzip.NewWriter(&out)
	for name, data := range files {
		used := method
		if strings.HasSuffix(name, ".txt") || strings.HasSuffix(name, ".rar") {
			used = stdzip.Store
		}
		entry, err := writer.CreateHeader(&stdzip.FileHeader{Name: name, Method: used})
		if err != nil {
			tb.Fatal(err)
		}
		if _, err = entry.Write(data); err != nil {
			tb.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		tb.Fatal(err)
	}
	return out.Bytes()
}

func TestArchiveVerdictFollowsTheFileFilter(t *testing.T) {
	t.Parallel()
	text := bytes.Repeat([]byte("compressible "), 200)
	compressed := fixtureFiles(t, "rar5-compressed")[0].data
	broken := archiveSite{dir: "rar5-files", damage: flip(0, 13)}.files(t)[0].data
	movie := fixtureFiles(t, "media")[0]
	zipped := func(method uint16, files map[string][]byte) []postedFile {
		return []postedFile{{name: "movie.zip", data: zipOf(t, method, files)}}
	}
	for _, row := range []struct {
		name  string
		files []postedFile
		want  Verdict
	}{
		{
			"stored notes beside a compressed movie",
			zipped(stdzip.Deflate, map[string][]byte{"notes.txt": text, "movie.mkv": text}), VerdictArchiveUnsupported,
		},
		{"only refused files are compressed", zipped(stdzip.Deflate, map[string][]byte{"cover.bmp": text}), VerdictNone},
		{"only refused files", zipped(stdzip.Store, map[string][]byte{"notes.txt": text}), VerdictNone},
		{
			"a compressed RAR inside a ZIP",
			zipped(stdzip.Store, map[string][]byte{"movie.rar": compressed}), VerdictArchiveUnsupported,
		},
		{"a broken RAR inside a ZIP", zipped(stdzip.Store, map[string][]byte{"movie.rar": broken}), VerdictArchiveBroken},
		{
			"a broken RAR beside a movie inside a ZIP",
			zipped(stdzip.Store, map[string][]byte{"extra.rar": broken, "movie.mkv": movie.data}), VerdictNone,
		},
		{
			"a compressed archive beside a healthy movie",
			[]postedFile{{name: "extra.rar", data: compressed}, movie}, VerdictArchiveUnsupported,
		},
		{
			"a compressed archive beside a broken one",
			[]postedFile{{name: "one.rar", data: compressed}, {name: "two.rar", data: broken}}, VerdictNone,
		},
		{
			"a compressed archive beside an unidentified file",
			[]postedFile{{name: "one.rar", data: compressed}, {name: deadOne, data: text}}, VerdictNone,
		},
		{"a compressed sample archive", []postedFile{{name: "sample-one.rar", data: compressed}}, VerdictNone},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			backend, document := post(t, row.name, "", row.files)
			_, outcome, err := parseAndProcess(t.Context(), backend.parser(), "release.nzb", document)
			if err == nil || outcome.Verdict != row.want {
				t.Fatalf("outcome = %+v, error = %v, want %v", outcome, err, row.want)
			}
		})
	}
}

func TestCompressedFilesBesideAStreamableOneAreSkipped(t *testing.T) {
	t.Parallel()
	movie := fixtureFiles(t, "media")[0]
	data := zipOf(t, stdzip.Store, map[string][]byte{"movie.mkv": movie.data})
	backend, document := post(t, "mixed", "", []postedFile{
		{name: "movie.zip", data: data},
		{name: "extras.zip", data: zipOf(t, stdzip.Deflate, map[string][]byte{
			"notes.txt": []byte("notes"), "extra.mkv": bytes.Repeat([]byte("x"), 100),
		})},
	})
	nzb, _, err := parseAndProcess(t.Context(), backend.parser(), "release.nzb", document)
	if err != nil {
		t.Fatal(err)
	}
	if len(nzb.Files) != 1 || nzb.Files[0].Name != "movie.mkv" {
		t.Fatalf("files = %+v, want the stored movie", nzb.Files)
	}
}

type passwordRow struct {
	name, nzbName, meta string
	want                Verdict
}

func (r passwordRow) check(t *testing.T, dir string) {
	t.Helper()
	backend, document := post(t, dir, r.meta, fixtureFiles(t, dir))
	nzb, outcome, err := parseAndProcess(t.Context(), listed(backend.parser()), r.nzbName, document)
	if r.want != VerdictNone {
		if err == nil || outcome.Verdict != r.want {
			t.Fatalf("outcome = %+v, error = %v, want %v", outcome, err, r.want)
		}
		return
	}
	if err != nil {
		t.Fatalf("the right password was not used: %v", err)
	}
	if nzb.Name != "release" || nzb.Files[0].Password != "secret" {
		t.Fatalf("name = %q, password = %q, want the plain name and the working password",
			nzb.Name, nzb.Files[0].Password)
	}
}

func TestEveryPasswordSourceIsTried(t *testing.T) {
	t.Parallel()
	for _, dir := range []string{"rar5-hp", "rar5-aes", "rar4-hp", "7z-aes"} {
		for _, row := range []passwordRow{
			{"in the file name", "release{{secret}}.nzb", "", VerdictNone},
			{"in the metadata", "release.nzb", "secret", VerdictNone},
			{"wrong name, right metadata", "release{{no}}.nzb", "secret", VerdictNone},
			{"right name, wrong metadata", "release{{secret}}.nzb", "no", VerdictNone},
			{"both wrong", "release{{no}}.nzb", "nope", VerdictArchiveEncrypted},
			{"none", "release.nzb", "", VerdictArchiveEncrypted},
		} {
			t.Run(dir+" "+row.name, func(t *testing.T) {
				t.Parallel()
				row.check(t, dir)
			})
		}
	}
}

func TestEscapedPasswordReachesTheArchive(t *testing.T) {
	t.Parallel()
	p := NewParserWithSource(replay{}.source(t), 2, zerolog.Nop())
	parsed, err := p.Parse(t.Context(), "release{{x}}.nzb", []byte(nzbOf(
		`<head><meta type="password">a&amp;b&#33;</meta></head>`, healthyMovie(1),
	)))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a&b!", "x"}; !slices.Equal(parsed.passwords, want) || parsed.NZB.Password != "a&b!" {
		t.Fatalf("passwords = %q (%q), want %q", parsed.passwords, parsed.NZB.Password, want)
	}
}

func TestAFailedReadWithholdsTheArchiveVerdict(t *testing.T) {
	t.Parallel()
	const short = 3
	volume := archiveVolume{name: "x.rar", size: articleSize, segments: []storage.NZBSegment{
		{MessageID: "a@x", Bytes: articleSize},
	}}
	for name, backend := range map[string]*memBackend{
		"end of file": {tb: t, failing: func(string) error { return io.EOF }},
		"short body":  {tb: t, articles: map[string]article{"a@x": {body: make([]byte, short)}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			set, err := newArchiveSet(storage.NZBFileTypeRar, "x", []archiveVolume{volume})
			if err != nil {
				t.Fatal(err)
			}
			p := listed(backend.parser())
			reader := &articleReaderAt{
				ctx: t.Context(), source: p.source, layout: set.layout, workers: 1, audit: set.audit,
			}
			listing := archiveListing{proof: proven(VerdictArchiveBroken, "damaged", "x")}
			file := manifest.File{Segments: []manifest.Segment{{MessageID: "a@x"}}}
			group := &FileGroup{Files: []manifest.File{file}, fileMeta: map[string]filePartMeta{
				fileMetaKey(file): {fileSize: articleSize},
			}}
			failure := errors.New("damaged")
			if got := p.archiveProof(t.Context(), group, set, listing, failure); got.verdict != VerdictArchiveBroken {
				t.Fatalf("before the read: proof = %+v, want a broken archive", got)
			}
			if _, err = reader.ReadAt(make([]byte, 1), 0); err == nil {
				t.Fatal("the read succeeded")
			}
			if got := p.archiveProof(t.Context(), group, set, listing, failure); got.verdict != VerdictNone {
				t.Fatalf("after a failed read: proof = %+v, want no verdict", got)
			}
		})
	}
}
