package usenet

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
	"github.com/sirrobot01/decypharr/pkg/usenet/parser"
)

func TestOnlyAFaultWithoutAVerdictIsTransient(t *testing.T) {
	t.Parallel()
	dropped := nntp.NewConnectionError(errors.New("reset"))
	gone := &nntp.Error{Type: nntp.ErrorTypeArticleNotFound, Code: 430}
	verdict := ProcessResult{Outcome: parser.Outcome{Verdict: parser.VerdictArchiveBroken}}
	for name, tc := range map[string]struct {
		result ProcessResult
		err    error
		want   bool
	}{
		"no error":       {ProcessResult{}, nil, false},
		"dropped":        {ProcessResult{}, fmt.Errorf("x: %w", dropped), true},
		"deadline":       {ProcessResult{}, context.DeadlineExceeded, true},
		"unproven miss":  {ProcessResult{}, nntp.UnprovenAsTransient(answertest.NotFound(t), gone), true},
		"proven miss":    {ProcessResult{}, nntp.UnprovenAsTransient(answertest.Missing(t), gone), false},
		"verdict":        {verdict, dropped, false},
		"gate missing":   {ProcessResult{GateMissing: true}, dropped, false},
		"corrupt":        {ProcessResult{}, errors.Join(customerror.ErrUsenetCorruptContent, dropped), false},
		"segment lost":   {ProcessResult{}, customerror.ErrUsenetSegmentMissing, false},
		"login rejected": {ProcessResult{}, &nntp.Error{Type: nntp.ErrorTypeAuthentication, Code: 481}, false},
	} {
		if got := tc.result.Transient(tc.err); got != tc.want {
			t.Errorf("%s: transient = %v, want %v", name, got, tc.want)
		}
	}
}

type failingSource struct {
	parser.ArticleSource

	err error
}

func (s failingSource) Header(context.Context, string, int) (*nntp.YencMetadata, nntp.Answer, error) {
	return nil, nntp.Failed(), s.err
}

func (failingSource) Metrics() parser.ArticleMetrics { return parser.ArticleMetrics{} }

func processFailing(t *testing.T, failure error) (*Usenet, *storage.NZB, string) {
	t.Helper()
	u, nzb, source := parsingNZB(t, "failing")
	u.analyzer = parser.NewParserWithSource(failingSource{err: failure}, 1, zerolog.Nop())
	_, result, err := u.Process(t.Context(), &parser.Parsed{NZB: nzb, Groups: map[string]*parser.FileGroup{"movie": {
		BaseName: "movie",
		Type:     storage.NZBFileTypeMedia,
		Files: []manifest.File{{
			Filename: "movie.mkv", Bytes: 100, TotalSegments: 1,
			Segments: []manifest.Segment{{Number: 1, Bytes: 100, MessageID: "a@b"}},
		}},
	}}})
	if !errors.Is(err, failure) || result.Transient(err) != nntp.IsTransientError(failure) {
		t.Fatalf("Process = %+v, %v; want the provider's failure %v", result, err, failure)
	}
	return u, nzb, source
}

func assertReleased(t *testing.T, source string) {
	t.Helper()
	for _, path := range []string{source, source + ".processing"} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s still on disk: %v", path, err)
		}
	}
}

func TestProcessLeavesATransientFailureToItsOwner(t *testing.T) {
	t.Parallel()
	u, nzb, source := processFailing(t, nntp.NewTimeoutError(errors.New("slow")))
	assertStillParsing(t, u, nzb, source)

	for range 2 {
		if err := u.Discard(nzb.ID); err != nil {
			t.Fatal(err)
		}
	}
	assertReleased(t, source)
	if _, err := u.nzbStorage.GetNZBHeader(nzb.ID); !errors.Is(err, customerror.ErrUsenetManifestMissing) {
		t.Fatalf("discarded record still reads: %v", err)
	}
}

func TestProcessRecordsARejectedLoginAsFailed(t *testing.T) {
	t.Parallel()
	u, nzb, source := processFailing(t, &nntp.Error{Type: nntp.ErrorTypeAuthentication, Code: 481})
	assertReleased(t, source)

	if err := u.Discard(nzb.ID); err != nil {
		t.Fatal(err)
	}
	header, err := u.nzbStorage.GetNZBHeader(nzb.ID)
	if err != nil || header.Status != NZBStatusFailed {
		t.Fatalf("record = %+v, %v; want failed and kept by a discard", header, err)
	}
}

func TestDiscardKeepsTheRecordOfASourceItCannotRemove(t *testing.T) {
	t.Parallel()
	for name, discard := range map[string]func(*Usenet, string) error{
		"before a retry": (*Usenet).Discard, "on a delete": (*Usenet).DiscardUnfinished,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			u, nzb, source := parsingNZB(t, "stuck")
			blocker := filepath.Join(source, "file")
			if err := errors.Join(os.Remove(source), os.Mkdir(source, 0o700)); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(blocker, nil, 0o600); err != nil {
				t.Fatal(err)
			}

			if err := discard(u, nzb.ID); err == nil {
				t.Fatal("a source that could not be removed was reported as discarded")
			}
			assertStillParsing(t, u, nzb, source)

			if err := errors.Join(os.Remove(blocker), discard(u, nzb.ID)); err != nil {
				t.Fatal(err)
			}
			assertReleased(t, source)
			if _, err := u.nzbStorage.GetNZBHeader(nzb.ID); !errors.Is(err, customerror.ErrUsenetManifestMissing) {
				t.Fatalf("discarded record still reads: %v", err)
			}
		})
	}
}
