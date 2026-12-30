package gate

import "github.com/sirrobot01/decypharr/internal/nntp"

type Status uint8

const (
	StatusInvalid Status = iota
	StatusPass
	StatusRejected
	StatusFault
	StatusArticlesMissing
	StatusIncomplete
)

func (s Status) String() string {
	switch s {
	case StatusInvalid:
		return "invalid"
	case StatusPass:
		return "pass"
	case StatusRejected:
		return "rejected"
	case StatusFault:
		return "fault"
	case StatusArticlesMissing:
		return "articles_missing"
	case StatusIncomplete:
		return "incomplete"
	}
	return "unknown"
}

type Result struct {
	status Status
	reason string
	answer nntp.Answer
}

func Pass() Result { return Result{status: StatusPass} }

func Rejected(reason string) Result { return Result{status: StatusRejected, reason: reason} }

func Fault(reason string) Result { return Result{status: StatusFault, reason: reason} }

func Incomplete(reason string) Result { return Result{status: StatusIncomplete, reason: reason} }

func ArticlesMissing(answer nntp.Answer, reason string) Result {
	if answer.Kind() != nntp.AnswerMissing {
		return Result{}
	}
	return Result{status: StatusArticlesMissing, reason: reason, answer: answer}
}

func (r Result) Status() Status { return r.status }

func (r Result) Reason() string { return r.reason }

func (r Result) Answer() nntp.Answer { return r.answer }

func (r Result) String() string { return r.status.String() }
