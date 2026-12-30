package usenet

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/usenet/verdict"
	"github.com/sirrobot01/decypharr/internal/nntp"
)

type flaky struct {
	*fakeSource

	failed atomic.Bool
}

func (f *flaky) Fetch(ctx context.Context, messageID string) (Article, nntp.Answer, error) {
	if f.failed.CompareAndSwap(false, true) {
		return Article{}, nntp.Failed(), errArticle
	}
	return f.fakeSource.Fetch(ctx, messageID)
}

func TestAnUnidentifiedFileThatDidNotAnswerIsRetryable(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.post("Zk3j9QmP2xLa7", video(testPart))
	writer := &memoryWriter{}
	pipeline, err := NewPipeline(&flaky{fakeSource: s.source}, writer, Config{})
	if err != nil {
		t.Fatal(err)
	}
	request := Request{ID: "x", Filename: "r.nzb", Content: s.document(), Rules: rules()}
	got := ran{PipelineResult: pipeline.Run(t.Context(), request), writer: writer}
	refused(t, got, verdict.ReasonIncomplete)
	if !got.Retryable {
		t.Fatal("want a retry")
	}
}

func TestAnUnresolvedHeaderIsNotJudgedByItsSubjectExtension(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.postAs("payload.bin", "Movie.mkv", video(testPart))
	writer := &memoryWriter{}
	pipeline, err := NewPipeline(&flaky{fakeSource: s.source}, writer, Config{})
	if err != nil {
		t.Fatal(err)
	}
	request := Request{
		ID: "x", Filename: "r.nzb", Content: s.document(), Rules: Rules{Allowed: []string{"mkv"}},
	}
	got := ran{PipelineResult: pipeline.Run(t.Context(), request), writer: writer}
	refused(t, got, verdict.ReasonIncomplete)
	if !got.Retryable {
		t.Fatal("a transient header failure must be retryable, not a content rejection")
	}
}
