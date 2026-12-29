package parser

import (
	"context"
	"testing"

	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
)

type answeredError struct {
	error

	kind nntp.AnswerKind
}

func (e answeredError) Unwrap() error { return e.error }

func answering(kind nntp.AnswerKind, err error) error { return answeredError{error: err, kind: kind} }

func answerOf(tb testing.TB, kind nntp.AnswerKind) nntp.Answer {
	tb.Helper()
	switch kind {
	case nntp.AnswerFound:
		return nntp.Found()
	case nntp.AnswerNotFound:
		return answertest.NotFound(tb)
	case nntp.AnswerCorrupt:
		return answertest.Corrupt(tb)
	case nntp.AnswerMissing:
		return answertest.Missing(tb)
	case nntp.AnswerFailed:
		return nntp.Failed()
	case nntp.AnswerNone:
	}
	return nntp.Answer{}
}

func answerFromError(tb testing.TB, err error) nntp.Answer {
	tb.Helper()
	scripted, ok := any(err).(answeredError)
	switch {
	case ok:
		return answerOf(tb, scripted.kind)
	case err == nil:
		return nntp.Found()
	case nntp.IsArticleNotFoundError(err):
		return answertest.NotFound(tb)
	case nntp.IsYencDecodeError(err):
		return answertest.Corrupt(tb)
	}
	return nntp.Failed()
}

func statWith(tb testing.TB, stat func(context.Context, string) error) statArticleFunc {
	return func(ctx context.Context, id string) (nntp.Answer, error) {
		err := stat(ctx, id)
		return answerFromError(tb, err), err
	}
}
