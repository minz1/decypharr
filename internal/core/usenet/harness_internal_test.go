package usenet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
	"github.com/sirrobot01/decypharr/internal/crypto"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
)

const testPart = 32 << 10

var errArticle = errors.New("article unavailable")

type served struct {
	article Article
	answer  nntp.Answer
	err     error
	delay   time.Duration
	hang    bool
	deaf    bool
	panics  bool

	statGone bool
	statHere bool
}

type fakeSource struct {
	missing nntp.Answer

	mu       sync.Mutex
	articles map[string]served
	asked    []string
}

func (f *fakeSource) lookup(ctx context.Context, messageID string) (served, error) {
	f.mu.Lock()
	entry, found := f.articles[messageID]
	f.asked = append(f.asked, messageID)
	f.mu.Unlock()
	if !found {
		return served{answer: f.missing, err: errArticle}, nil
	}
	if entry.panics {
		panic("source")
	}
	if entry.hang {
		<-ctx.Done()
		return served{}, ctx.Err()
	}
	if entry.delay == 0 {
		return entry, nil
	}
	if entry.deaf {
		<-time.After(entry.delay)
		return entry, nil
	}
	select {
	case <-time.After(entry.delay):
		return entry, nil
	case <-ctx.Done():
		return served{}, ctx.Err()
	}
}

func (f *fakeSource) Fetch(ctx context.Context, messageID string) (Article, nntp.Answer, error) {
	entry, err := f.lookup(ctx, messageID)
	if err != nil {
		return Article{}, nntp.Failed(), err
	}
	return entry.article, entry.answer, entry.err
}

func (f *fakeSource) Stat(ctx context.Context, messageID string) (nntp.Answer, error) {
	f.mu.Lock()
	override := f.articles[messageID]
	f.mu.Unlock()
	switch {
	case override.statGone:
		return f.missing, errArticle
	case override.statHere:
		return nntp.Found(), nil
	}
	entry, err := f.lookup(ctx, messageID)
	if err != nil {
		return nntp.Failed(), err
	}
	return entry.answer, entry.err
}

func (f *fakeSource) wasAsked(ids []string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.ContainsFunc(ids, func(id string) bool { return slices.Contains(f.asked, id) })
}

func (f *fakeSource) change(ids []string, edit func(*served)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range ids {
		entry := f.articles[id]
		edit(&entry)
		f.articles[id] = entry
	}
}

func (f *fakeSource) drop(ids ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range ids {
		delete(f.articles, id)
	}
}

type upload struct {
	subject string
	ids     []string
	numbers []int
	sizes   []int
}

type site struct {
	tb      testing.TB
	source  *fakeSource
	head    []string
	uploads []*upload
	next    int
}

func newSite(tb testing.TB) *site {
	tb.Helper()
	source := &fakeSource{missing: answertest.Missing(tb), articles: map[string]served{}}
	return &site{tb: tb, source: source}
}

func (s *site) post(name string, data []byte) *upload {
	return s.postAs(name, name, data)
}

func (s *site) postAs(subject, yencName string, data []byte) *upload {
	s.next++
	file := &upload{subject: subject}
	parts := slices.Collect(slices.Chunk(data, testPart))
	offset := 0
	for i, part := range parts {
		id := fmt.Sprintf("f%d-p%d@test", s.next, i+1)
		s.source.articles[id] = served{answer: nntp.Found(), article: Article{Data: part, Meta: nntp.YencMetadata{
			Name:     yencName,
			Size:     int64(len(data)),
			Part:     int64(i + 1),
			Total:    int64(len(parts)),
			PartSize: int64(len(part)),
			Begin:    int64(offset + 1),
			End:      int64(offset + len(part)),
		}}}
		file.ids = append(file.ids, id)
		file.numbers = append(file.numbers, i+1)
		file.sizes = append(file.sizes, len(part)+len(part)/32+128)
		offset += len(part)
	}
	s.uploads = append(s.uploads, file)
	return file
}

func (s *site) document() []byte {
	var out strings.Builder
	out.WriteString(`<?xml version="1.0"?><nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">`)
	if len(s.head) > 0 {
		out.WriteString("<head>")
		for _, password := range s.head {
			fmt.Fprintf(&out, `<meta type="password">%s</meta>`, html.EscapeString(password))
		}
		out.WriteString("</head>")
	}
	for i, file := range s.uploads {
		subject := fmt.Sprintf(`[%d/%d] - "%s" yEnc (1/%d)`, i+1, len(s.uploads), file.subject, len(file.ids))
		fmt.Fprintf(&out, `<file poster="p" date="1700000000" subject="%s">`, html.EscapeString(subject))
		out.WriteString(`<groups><group>alt.binaries.test</group></groups><segments>`)
		for part, id := range file.ids {
			number := ""
			if file.numbers[part] != 0 {
				number = fmt.Sprintf(` number="%d"`, file.numbers[part])
			}
			fmt.Fprintf(&out, `<segment bytes="%d"%s>%s</segment>`, file.sizes[part], number, id)
		}
		out.WriteString(`</segments></file>`)
	}
	out.WriteString(`</nzb>`)
	return []byte(out.String())
}

type memoryWriter struct {
	mu      sync.Mutex
	written []meta.Manifest
	err     error
}

func (w *memoryWriter) Write(manifest meta.Manifest) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return w.err
	}
	w.written = append(w.written, manifest)
	return nil
}

func rules() Rules {
	return Rules{Allowed: []string{
		"mkv", "mp4", "avi", "srt", "epub", "pdf", "mobi", "azw3", "azw", "m4b", "m4a", "mp3", "cbz",
	}}
}

type ran struct {
	PipelineResult

	manifest meta.Manifest
	writer   *memoryWriter
}

func (s *site) run(filename string, tweak ...func(*Request, *Config)) ran {
	s.tb.Helper()
	return s.runIn(s.tb.Context(), filename, tweak...)
}

func (s *site) runIn(ctx context.Context, filename string, tweak ...func(*Request, *Config)) ran {
	s.tb.Helper()
	request := Request{ID: "meta-1", Filename: filename, Content: s.document(), Rules: rules()}
	config := Config{Connections: 4}
	for _, change := range tweak {
		change(&request, &config)
	}
	writer := &memoryWriter{}
	pipeline, err := NewPipeline(s.source, writer, config)
	if err != nil {
		s.tb.Fatal(err)
	}
	out := ran{PipelineResult: pipeline.Run(ctx, request), writer: writer}
	if len(writer.written) == 1 {
		out.manifest = writer.written[0]
	}
	return out
}

func (s *site) content(file meta.File) []byte {
	s.tb.Helper()
	var out []byte
	for _, segment := range file.Segments {
		data := s.source.articles[segment.MessageID].article.Data
		if int64(len(data)) < segment.SegmentDataStart+segment.Bytes {
			s.tb.Fatalf("%s: segment %s is out of range", file.Name, segment.MessageID)
		}
		if segment.StartOffset != int64(len(out)) || segment.EndOffset != segment.StartOffset+segment.Bytes-1 {
			s.tb.Fatalf("%s: segment %s is misplaced", file.Name, segment.MessageID)
		}
		out = append(out, data[segment.SegmentDataStart:segment.SegmentDataStart+segment.Bytes]...)
	}
	if !file.Encrypted {
		return out
	}
	if err := crypto.DecryptBlock(out, file.EncryptionKey, slices.Clone(file.EncryptionIV)); err != nil {
		s.tb.Fatal(err)
	}
	return out[:file.Size]
}

func (s *site) expect(got ran, want map[string][]byte) {
	s.tb.Helper()
	if got.FailureReason != "" || got.NZBMetaID != "meta-1" || got.Retryable {
		s.tb.Fatalf("result = %+v, want success", got.PipelineResult)
	}
	if len(got.Files) != len(want) || len(got.manifest.Files) != len(want) {
		s.tb.Fatalf("files = %+v, want %d", got.Files, len(want))
	}
	for i, file := range got.manifest.Files {
		data, found := want[file.Name]
		if !found {
			s.tb.Fatalf("unexpected file %q", file.Name)
		}
		listedAs := ReleaseFile{Name: file.Name, RelPath: file.Name, SizeBytes: int64(len(data))}
		if got.Files[i] != listedAs || file.Size != int64(len(data)) {
			s.tb.Fatalf("release file = %+v, size %d, want %+v", got.Files[i], file.Size, listedAs)
		}
		if !bytes.Equal(s.content(file), data) {
			s.tb.Fatalf("%s: content differs", file.Name)
		}
	}
}

func refused(tb testing.TB, got ran, reason string) {
	tb.Helper()
	if got.ReleaseVerdict != (outcome.ReleaseVerdict{}) {
		tb.Fatalf("verdict = %v, want none (%s)", got.ReleaseVerdict, got.FailureReason)
	}
	if !strings.Contains(got.FailureReason, reason) || got.NZBMetaID != "" || len(got.Files) != 0 {
		tb.Fatalf("result = %+v, want failure containing %q", got.PipelineResult, reason)
	}
	if len(got.writer.written) != 0 {
		tb.Fatal("a failed release stored a manifest")
	}
}

func contentRejected(tb testing.TB, got ran, reason string) {
	tb.Helper()
	if got.ReleaseVerdict.Kind() != outcome.VerdictContentRejected || got.Retryable {
		tb.Fatalf("verdict = %v retryable = %v, want content_rejected non-retryable (%s)",
			got.ReleaseVerdict, got.Retryable, got.FailureReason)
	}
	if !strings.Contains(got.FailureReason, reason) || got.NZBMetaID != "" || len(got.Files) != 0 {
		tb.Fatalf("result = %+v, want failure containing %q", got.PipelineResult, reason)
	}
	if len(got.writer.written) != 0 {
		tb.Fatal("a failed release stored a manifest")
	}
}

func articlesMissing(tb testing.TB, got ran) {
	tb.Helper()
	want := outcome.ArticlesMissing(answertest.Missing(tb))
	if got.ReleaseVerdict != want || got.Retryable || got.NZBMetaID != "" || len(got.writer.written) != 0 {
		tb.Fatalf("result = %+v, want articles missing", got.PipelineResult)
	}
}

func blob(head string, size int) []byte {
	source := rand.NewChaCha8([32]byte{byte(size), byte(size >> 8), byte(len(head))})
	out := make([]byte, size)
	_, _ = source.Read(out)
	copy(out, head)
	return out
}

func video(size int) []byte { return blob("\x1a\x45\xdf\xa3", size) }
