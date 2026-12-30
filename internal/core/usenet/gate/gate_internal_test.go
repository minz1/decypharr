package gate

import (
	"testing"

	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
)

func TestZeroResultFailsClosed(t *testing.T) {
	t.Parallel()
	var zero Result
	if zero.Status() != StatusInvalid || zero.Answer().Kind() != nntp.AnswerNone || zero.Reason() != "" {
		t.Fatalf("zero result = %+v, want invalid", zero)
	}
}

func TestOnlyAWireMissBuildsAMissingResult(t *testing.T) {
	t.Parallel()
	missing := ArticlesMissing(answertest.Missing(t), "why")
	if missing.Status() != StatusArticlesMissing || missing.Answer().Kind() != nntp.AnswerMissing ||
		missing.Reason() != "why" {
		t.Fatalf("result = %+v", missing)
	}
	for _, answer := range []nntp.Answer{
		{}, nntp.Failed(), nntp.Found(), answertest.NotFound(t), answertest.Corrupt(t),
	} {
		if got := ArticlesMissing(answer, "why"); got != (Result{}) {
			t.Errorf("ArticlesMissing(%v) = %v, want invalid", answer, got)
		}
	}
}

func TestStatusesAreNamed(t *testing.T) {
	t.Parallel()
	for status, result := range map[Status]Result{
		StatusPass:            Pass(),
		StatusRejected:        Rejected("why"),
		StatusFault:           Fault("why"),
		StatusIncomplete:      Incomplete("why"),
		StatusInvalid:         {},
		StatusArticlesMissing: ArticlesMissing(answertest.Missing(t), "why"),
	} {
		if result.Status() != status || result.String() != status.String() || status.String() == "unknown" {
			t.Errorf("%v: result = %+v", status, result)
		}
	}
	if Status(200).String() != "unknown" {
		t.Error("status names")
	}
}
