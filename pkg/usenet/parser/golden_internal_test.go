package parser

import (
	"cmp"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/crypto"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

const (
	articleSize     = 8 << 10
	updateGoldenEnv = "DECYPHARR_UPDATE_GOLDEN"
)

type article struct {
	body []byte
	meta nntp.YencMetadata
}

type memBackend struct {
	tb       testing.TB
	articles map[string]article
	failing  func(id string) error
	latency  time.Duration
	fetches  atomic.Int64
	bytes    atomic.Int64
}

func (b *memBackend) find(id string) (article, nntp.Answer, error) {
	id = strings.Trim(id, "<>")
	if b.failing != nil {
		if err := b.failing(id); err != nil {
			return article{}, nntp.Failed(), err
		}
	}
	found, ok := b.articles[id]
	if !ok {
		return article{}, answertest.Missing(b.tb), &nntp.Error{
			Type: nntp.ErrorTypeArticleNotFound, Code: 430, Message: "no such article",
		}
	}
	return found, nntp.Found(), nil
}

func (b *memBackend) Fetch(ctx context.Context, id string) ([]byte, *nntp.YencMetadata, nntp.Answer, error) {
	if b.latency > 0 {
		select {
		case <-time.After(b.latency):
		case <-ctx.Done():
			return nil, nil, nntp.Failed(), ctx.Err()
		}
	}
	found, answer, err := b.find(id)
	if err != nil {
		return nil, nil, answer, err
	}
	b.fetches.Add(1)
	b.bytes.Add(int64(len(found.body)))
	return found.body, &found.meta, answer, nil
}

func (b *memBackend) Stat(_ context.Context, id string) (nntp.Answer, error) {
	_, answer, err := b.find(id)
	return answer, err
}

type postedFile struct {
	name string
	data []byte
}

func post(tb testing.TB, seed, password string, files []postedFile) (*memBackend, []byte) {
	tb.Helper()
	return postCut(tb, seed, password, files, func(data []byte) [][]byte {
		return slices.Collect(slices.Chunk(data, articleSize))
	})
}

func postCut(
	tb testing.TB,
	seed, password string,
	files []postedFile,
	cut func([]byte) [][]byte,
) (*memBackend, []byte) {
	tb.Helper()
	backend := &memBackend{tb: tb, articles: make(map[string]article)}
	var nzb strings.Builder
	nzb.WriteString(`<?xml version="1.0"?><nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">`)
	if password != "" {
		fmt.Fprintf(&nzb, `<head><meta type="password">%s</meta></head>`, html.EscapeString(password))
	}
	for i, file := range files {
		parts := cut(file.data)
		total, offset := len(parts), 0
		subject := fmt.Sprintf(`[%d/%d] - "%s" yEnc (1/%d)`, i+1, len(files), file.name, total)
		fmt.Fprintf(&nzb, fileOpen, html.EscapeString(subject))
		for part, body := range parts {
			id := articleID(seed, file.name, part)
			backend.articles[id] = article{body: body, meta: nntp.YencMetadata{
				Name:     file.name,
				Size:     int64(len(file.data)),
				Part:     int64(part + 1),
				Total:    int64(total),
				Offset:   int64(offset),
				PartSize: int64(len(body)),
				Begin:    int64(offset + 1),
				End:      int64(offset + len(body)),
			}}
			encoded := len(body) + len(body)/32 + 128
			fmt.Fprintf(&nzb, `<segment bytes="%d" number="%d">%s</segment>`, encoded, part+1, id)
			offset += len(body)
		}
		nzb.WriteString(`</segments></file>`)
	}
	nzb.WriteString(`</nzb>`)
	return backend, []byte(nzb.String())
}

func articleID(seed, name string, part int) string {
	sum := md5.Sum(fmt.Appendf(nil, "%s/%s/%d", seed, name, part))
	return hex.EncodeToString(sum[:8]) + "@golden"
}

type naming uint8

const (
	named naming = iota
	obfuscated
	partlyObfuscated
)

func (n naming) suffix() string {
	return [...]string{named: "", obfuscated: "-obfuscated", partlyObfuscated: "-partly-obfuscated"}[n]
}

type goldenCase struct {
	dir      string
	password string
	naming   naming
}

func (c goldenCase) name() string { return c.dir + c.naming.suffix() }

func goldenCases() []goldenCase {
	return []goldenCase{
		{dir: "rar5-multi"},
		{dir: "rar5-multi", naming: obfuscated},
		{dir: "rar5-files"},
		{dir: "rar5-aes", password: "secret"},
		{dir: "rar5-hp", password: "secret"},
		{dir: "rar5-compressed"},
		{dir: "rar4-multi"},
		{dir: "rar4-aes", password: "secret"},
		{dir: "rar4-hp", password: "secret"},
		{dir: "7z-single"},
		{dir: "7z-multi"},
		{dir: "7z-multi", naming: obfuscated},
		{dir: "7z-firstsmall"},
		{dir: "7z-multi", naming: partlyObfuscated},
		{dir: "7z-aes", password: "secret"},
		{dir: "7z-solid"},
		{dir: "7z-compressed"},
		{dir: "7z-rar"},
		{dir: "zip-stored"},
		{dir: "zip-split"},
		{dir: "zip-split", naming: obfuscated},
		{dir: "zip-crypt", password: "secret"},
		{dir: "zip-deflate"},
		{dir: "media"},
	}
}

func fixtureFiles(tb testing.TB, dir string) []postedFile {
	tb.Helper()
	root := filepath.Join("..", "archive", "testdata", dir)
	entries, err := os.ReadDir(root)
	if err != nil {
		tb.Fatal(err)
	}
	files := make([]postedFile, 0, len(entries))
	for _, entry := range entries {
		data, readErr := os.ReadFile(filepath.Join(root, entry.Name()))
		if readErr != nil {
			tb.Fatal(readErr)
		}
		files = append(files, postedFile{name: entry.Name(), data: data})
	}
	return files
}

func newFixture(tb testing.TB, c goldenCase) (*memBackend, []byte) {
	tb.Helper()
	files := fixtureFiles(tb, c.dir)
	for i := range files {
		if c.naming == obfuscated || c.naming == partlyObfuscated && i%2 == 1 {
			files[i].name = fmt.Sprintf("%x", md5.Sum([]byte(c.dir+"/"+files[i].name)))[:10+i*7%23]
		}
	}
	return post(tb, c.dir, c.password, files)
}

func (b *memBackend) parser() *NZBParser {
	p := NewParserWithSource(newArticleBroker(b, 8, defaultArticleBodyCacheBytes), 8, zerolog.Nop())
	return p.WithFileFilter((&config.Config{AllowedExt: []string{"mkv"}}).ValidateFileAllowed)
}

func parseAndProcess(
	ctx context.Context,
	p *NZBParser,
	name string,
	document []byte,
) (*storage.NZB, Outcome, error) {
	parsed, err := p.Parse(ctx, name, document)
	if err != nil {
		return nil, parsed.Outcome, err
	}
	return p.Process(ctx, parsed)
}

type goldenFile struct {
	Name         string   `json:"name"`
	InternalPath string   `json:"internal_path,omitempty"`
	Size         int64    `json:"size"`
	FileType     string   `json:"file_type"`
	Stored       bool     `json:"stored"`
	Encrypted    bool     `json:"encrypted"`
	Key          string   `json:"key,omitempty"`
	IV           string   `json:"iv,omitempty"`
	SHA256       string   `json:"sha256"`
	Segments     []string `json:"segments"`
}

func (b *memBackend) contentHash(tb testing.TB, f storage.NZBFile) string {
	tb.Helper()
	var content []byte
	for _, s := range segmentsByOffset(f.Segments) {
		body := b.articles[strings.Trim(s.MessageID, "<>")].body
		start := min(max(s.SegmentDataStart, 0), int64(len(body)))
		content = append(content, body[start:min(start+s.Bytes, int64(len(body)))]...)
	}
	if f.IsEncrypted {
		content = content[:min((f.Size+15)&^15, int64(len(content))&^15)]
		if err := crypto.DecryptBlock(content, f.EncryptionKey, f.EncryptionIV); err != nil {
			tb.Fatalf("decrypt %s: %v", f.Name, err)
		}
	}
	sum := sha256.Sum256(content[:min(f.Size, int64(len(content)))])
	return hex.EncodeToString(sum[:])
}

func (b *memBackend) summary(tb testing.TB, nzb *storage.NZB, err error) any {
	tb.Helper()
	if err != nil {
		return map[string]string{"error": err.Error()}
	}
	files := make([]goldenFile, 0, len(nzb.Files))
	for _, f := range nzb.Files {
		file := goldenFile{
			Name:         f.Name,
			InternalPath: f.InternalPath,
			Size:         f.Size,
			FileType:     string(f.FileType),
			Stored:       f.IsStored,
			Encrypted:    f.IsEncrypted,
			Key:          hex.EncodeToString(f.EncryptionKey),
			IV:           hex.EncodeToString(f.EncryptionIV),
			SHA256:       b.contentHash(tb, f),
		}
		for _, s := range f.Segments {
			file.Segments = append(file.Segments, fmt.Sprintf(
				"%s %d %d %d %d", s.MessageID, s.Bytes, s.StartOffset, s.EndOffset, s.SegmentDataStart,
			))
		}
		files = append(files, file)
	}
	slices.SortFunc(files, func(a, b goldenFile) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.InternalPath, b.InternalPath))
	})
	return files
}

func TestParseGolden(t *testing.T) {
	t.Parallel()
	for _, c := range goldenCases() {
		t.Run(c.name(), func(t *testing.T) {
			t.Parallel()
			backend, document := newFixture(t, c)
			nzb, outcome, err := parseAndProcess(t.Context(), backend.parser(), "movie.nzb", document)
			if (err == nil) != reflect.DeepEqual(outcome, Outcome{}) {
				t.Errorf("outcome = %+v beside error %v", outcome, err)
			}
			got, err := json.MarshalIndent(backend.summary(t, nzb, err), "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			checkGolden(t, filepath.Join("testdata", "golden", c.name()+".json"), append(got, '\n'))
		})
	}
}

func checkGolden(t *testing.T, path string, got []byte) {
	t.Helper()
	if os.Getenv(updateGoldenEnv) != "" {
		if err := os.WriteFile(path, got, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with %s=1)", err, updateGoldenEnv)
	}
	gotLines, wantLines := strings.Split(string(got), "\n"), strings.Split(string(want), "\n")
	for i := range max(len(gotLines), len(wantLines)) {
		var g, w string
		if i < len(gotLines) {
			g = gotLines[i]
		}
		if i < len(wantLines) {
			w = wantLines[i]
		}
		if g != w {
			t.Fatalf("%s differs at line %d:\n got: %s\nwant: %s", path, i+1, g, w)
		}
	}
}

func TestVolumeOrder(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]int{
		"movie.part01.rar": 1, "movie.part10.rar": 10, "movie.rar": 0, "movie.r00": 1, "movie.r99": 100,
		"movie.s00": 101, "movie.y99": 800, "movie.7z": 0, "movie.7z.003": 3, "movie.zip.002": 2,
		"movie.rar.004": 4, "movie.z01": 1, "movie.z100": 100, "movie.zip": lastZIPVolume,
		"a8f3k2q9z7": unnamedVolume, "movie.mkv": unnamedVolume,
	} {
		if got := volumeOrder(name); got != want {
			t.Errorf("volumeOrder(%q) = %d, want %d", name, got, want)
		}
	}
}

func BenchmarkParse(b *testing.B) {
	const latency = 20 * time.Millisecond
	for _, c := range goldenCases() {
		b.Run(c.name(), func(b *testing.B) {
			backend, document := newFixture(b, c)
			backend.latency = latency
			for b.Loop() {
				p := backend.parser()
				if _, _, err := parseAndProcess(b.Context(), p, "movie.nzb", document); err != nil {
					b.Logf("%s: %v", c.name(), err)
				}
			}
			b.ReportMetric(float64(backend.fetches.Load())/float64(b.N), "articles/op")
			b.ReportMetric(float64(backend.bytes.Load())/float64(b.N)/1e6, "MB/op")
		})
	}
}

type panickySource struct{ ArticleSource }

func (s panickySource) Body(context.Context, string) ([]byte, error) { panic("malformed article") }

func TestPanicInAConcurrentReadIsAnError(t *testing.T) {
	t.Parallel()
	backend, document := newFixture(t, goldenCase{dir: "rar5-multi"})
	source := panickySource{newArticleBroker(backend, 2, defaultArticleBodyCacheBytes)}
	p := NewParserWithSource(source, 2, zerolog.Nop())
	if _, _, err := parseAndProcess(t.Context(), p, "movie.nzb", document); err == nil ||
		!strings.Contains(err.Error(), "malformed article") {
		t.Fatalf("error = %v, want the panic reported", err)
	}
}
