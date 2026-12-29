package runtime_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/usenet"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
)

const partSize = 32 << 10

var errArticle = errors.New("article unavailable")

type articleSource struct {
	missing nntp.Answer

	mu       sync.Mutex
	articles map[string]usenet.Article
	broken   bool
	hang     bool
}

func (s *articleSource) find(ctx context.Context, messageID string) (usenet.Article, nntp.Answer, error) {
	s.mu.Lock()
	article, found := s.articles[messageID]
	broken, hang := s.broken, s.hang
	s.mu.Unlock()
	switch {
	case hang:
		<-ctx.Done()
		return usenet.Article{}, nntp.Failed(), ctx.Err()
	case broken:
		return usenet.Article{}, nntp.Failed(), errArticle
	case !found:
		return usenet.Article{}, s.missing, errArticle
	}
	return article, nntp.Found(), nil
}

func (s *articleSource) Fetch(ctx context.Context, messageID string) (usenet.Article, nntp.Answer, error) {
	return s.find(ctx, messageID)
}

func (s *articleSource) Stat(ctx context.Context, messageID string) (nntp.Answer, error) {
	_, answer, err := s.find(ctx, messageID)
	return answer, err
}

func (s *articleSource) set(change func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change()
}

type site struct {
	source *articleSource
}

func newSite(tb testing.TB) *site {
	tb.Helper()
	return &site{source: &articleSource{missing: answertest.Missing(tb), articles: map[string]usenet.Article{}}}
}

func video(size int) []byte {
	return append([]byte("\x1a\x45\xdf\xa3"), bytes.Repeat([]byte{7}, size-4)...)
}

func (s *site) post(name string, data []byte) []byte {
	parts := slices.Collect(slices.Chunk(data, partSize))
	var segments strings.Builder
	offset := 0
	for i, part := range parts {
		id := fmt.Sprintf("%s-%d@test", name, i+1)
		s.source.articles[id] = usenet.Article{Data: part, Meta: nntp.YencMetadata{
			Name: name, Size: int64(len(data)), Part: int64(i + 1), Total: int64(len(parts)),
			PartSize: int64(len(part)), Begin: int64(offset + 1), End: int64(offset + len(part)),
		}}
		fmt.Fprintf(&segments, `<segment bytes="%d" number="%d">%s</segment>`, len(part)+len(part)/32+128, i+1, id)
		offset += len(part)
	}
	return fmt.Appendf(nil, `<?xml version="1.0"?><nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">`+
		`<file poster="p" date="1700000000" subject="[1/1] - &quot;%s&quot; yEnc (1/%d)">`+
		`<groups><group>alt.binaries.test</group></groups><segments>%s</segments></file></nzb>`,
		name, len(parts), segments.String())
}
