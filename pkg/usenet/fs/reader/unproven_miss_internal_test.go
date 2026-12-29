package reader

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
	"github.com/sirrobot01/decypharr/internal/testutil/nntpd"
)

func TestOnlyAProvenMissOrADamagedArticleIsCachedAsFailed(t *testing.T) {
	t.Parallel()
	const segIdx = 5
	notFound := &nntp.Error{Type: nntp.ErrorTypeArticleNotFound, Code: 430}
	for _, tc := range []struct {
		name   string
		answer nntp.Answer
		err    error
		state  SegmentState
		proven bool
	}{
		{"missing everywhere", answertest.Missing(t), notFound, StateFailed, true},
		{"missing on one provider", answertest.NotFound(t), notFound, StateEmpty, false},
		{"missing last, after a failure", nntp.Failed(), notFound, StateEmpty, false},
		{"missing with no answer", nntp.Answer{}, notFound, StateEmpty, false},
		{"connection dropped", nntp.Failed(), nntp.NewConnectionError(errors.New("reset")), StateEmpty, false},
		{"timed out", nntp.Failed(), nntp.NewTimeoutError(errors.New("slow")), StateEmpty, false},
		{"damaged", answertest.Corrupt(t), nntp.NewYencDecodeError(errors.New("crc")), StateFailed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sf, _ := newHoleTestFetcher(t, nil)
			sf.cache.MarkFetching(segIdx)
			err := sf.finishClaim(segIdx, tc.answer, tc.err)
			if !errors.Is(err, tc.err) {
				t.Fatalf("error = %v, want one that wraps %v", err, tc.err)
			}
			if got := sf.cache.GetState(segIdx); got != tc.state {
				t.Errorf("state = %s, want %s", got, tc.state)
			}
			if cached := sf.cache.GetError(segIdx); (cached != nil) != (tc.state == StateFailed) {
				t.Errorf("cached error = %v with state %s", cached, tc.state)
			}
			if got := ProvenMissing(err); got != tc.proven {
				t.Errorf("proven missing = %t, want %t", got, tc.proven)
			}
			if got := nntp.IsArticleNotFoundError(err); got != tc.proven {
				t.Errorf("reads as article not found = %t, want %t", got, tc.proven)
			}
			if !tc.proven && !nntp.IsYencDecodeError(err) && customerror.IsPermanentError(err) {
				t.Errorf("%v reads as permanent", err)
			}
		})
	}
}

func TestAProvenMissIsFoundAmongOtherErrors(t *testing.T) {
	t.Parallel()
	notFound := &nntp.Error{Type: nntp.ErrorTypeArticleNotFound, Code: 430}
	unproven := ArticleError(0, 1, answertest.NotFound(t), notFound)
	proven := ArticleError(1, 1, answertest.Missing(t), notFound)
	if ProvenMissing(nil) || ProvenMissing(notFound) || ProvenMissing(unproven) {
		t.Error("an error without a proof was read as one")
	}
	if ProvenMissing(&MissingSegmentError{Err: notFound}) {
		t.Error("a missing segment without an answer was read as proven")
	}
	if !ProvenMissing(errors.Join(unproven, proven)) {
		t.Error("the proven miss was lost behind the unproven one")
	}
}

func TestReadAheadFailureIsNotReplayedToARead(t *testing.T) {
	t.Parallel()
	const segIdx = 5
	for name, reply := range map[string]string{
		"missing on one provider": "430 no such article",
		"provider busy":           "400 service unavailable",
	} {
		for shape, batch := range map[string][]int{
			"alone":   {segIdx},
			"batched": {segIdx, segIdx + 1},
		} {
			t.Run(name+", "+shape, func(t *testing.T) {
				t.Parallel()
				assertReadAheadFailureForgotten(t, reply, segIdx, batch)
			})
		}
	}
}

func assertReadAheadFailureForgotten(t *testing.T, reply string, segIdx int, batch []int) {
	t.Helper()
	var down atomic.Bool
	down.Store(true)
	primary, err := nntpd.New(nntpd.Config{Reply: func(command, messageID string) string {
		if command == "BODY" && messageID == holeTestMessageID(segIdx) && down.Load() {
			return reply
		}
		return ""
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(primary.Close)
	addHoleTestArticle(primary, segIdx)
	addHoleTestArticle(primary, segIdx+1)
	backup := newTestNNTPServer(t)
	client := newProofClient(t, primary, backup)
	backup.Close()

	sf, _ := newHoleTestFetcher(t, client)
	batchErr := sf.fetchPrefetchBatch(t.Context(), batch)
	if batchErr == nil || ProvenMissing(batchErr) {
		t.Fatalf("read-ahead = %v, want a failure that proves nothing", batchErr)
	}
	if got := sf.cache.GetState(segIdx); got != StateEmpty {
		t.Fatalf("segment after the read-ahead = %s, want %s", got, StateEmpty)
	}
	down.Store(false)
	if fetchErr := sf.EnsureSegments(t.Context(), segIdx, segIdx); fetchErr != nil {
		t.Fatalf("read after the read-ahead failed: %v", fetchErr)
	}
	assertHoleTestSegment(t, sf, segIdx)
}

func TestAProvenReadAheadMissIsRemembered(t *testing.T) {
	t.Parallel()
	const segIdx = 5
	var asked atomic.Int32
	primary, err := nntpd.New(nntpd.Config{Reply: func(command, _ string) string {
		if command == "BODY" {
			asked.Add(1)
		}
		return ""
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(primary.Close)
	sf, _ := newHoleTestFetcher(t, newProofClient(t, primary, newTestNNTPServer(t)))
	_ = sf.fetchPrefetchBatch(t.Context(), []int{segIdx})
	before := asked.Load()
	readErr := sf.EnsureSegments(t.Context(), segIdx, segIdx)
	if !ProvenMissing(readErr) || !nntp.IsArticleNotFoundError(readErr) {
		t.Fatalf("read = %v, want the proven miss", readErr)
	}
	if got := asked.Load(); got != before {
		t.Fatalf("the read asked for the article %d more times", got-before)
	}
}
