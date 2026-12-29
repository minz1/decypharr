package parser

import (
	"testing"

	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/testutil/nntpd"
)

func errorClass(err error) nntp.AnswerKind {
	switch {
	case err == nil:
		return nntp.AnswerFound
	case nntp.IsNotFoundEverywhere(err):
		return nntp.AnswerMissing
	case nntp.IsArticleNotFoundError(err):
		return nntp.AnswerNotFound
	case nntp.IsYencDecodeError(err):
		return nntp.AnswerCorrupt
	}
	return nntp.AnswerFailed
}

func brokerWireRows() []answerRow {
	return []answerRow{
		{"broker stat absent", nntp.AnswerMissing, nil, func(t *testing.T) answered {
			answer, err := NewArticleBroker(wireWithArticle(t), 2, 1<<20).Stat(t.Context(), "absent@example")
			return answered{answer, err}
		}},
		{"broker stat served", nntp.AnswerFound, nil, func(t *testing.T) answered {
			answer, err := NewArticleBroker(wireWithArticle(t), 2, 1<<20).Stat(t.Context(), servedArticle)
			return answered{answer, err}
		}},
		{"broker header 423", nntp.AnswerNotFound, nil, func(t *testing.T) answered {
			client := wireServing(t, nntpd.Config{Reply: replying("BODY", "423 no number")}, nil)
			return headerAnswer(t.Context(), NewArticleBroker(client, 2, 1<<20), servedArticle, 0)
		}},
		{"broker header 451", nntp.AnswerFailed, nil, func(t *testing.T) answered {
			client := wireServing(t, nntpd.Config{Reply: replying("BODY", "451 not now")}, nil)
			return headerAnswer(t.Context(), NewArticleBroker(client, 2, 1<<20), servedArticle, 0)
		}},
	}
}

func TestAnswerMatchesErrorClass(t *testing.T) {
	t.Parallel()
	for _, rows := range [][]answerRow{wireRows(), cacheRows(), flightRows(), brokerWireRows()} {
		for _, row := range rows {
			t.Run(row.name, func(t *testing.T) {
				t.Parallel()
				got := row.run(t)
				kind := got.answer.Kind()
				if kind == nntp.AnswerNone {
					kind = nntp.AnswerFailed
				}
				if class := errorClass(got.err); kind != class || got.answer.Kind() != row.want {
					t.Errorf(
						"answer = %v (want %v), but the error reads as %v: %v",
						got.answer,
						row.want,
						class,
						got.err,
					)
				}
			})
		}
	}
}
