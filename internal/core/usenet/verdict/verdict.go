package verdict

import (
	"cmp"
	"slices"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/usenet/gate"
	"github.com/sirrobot01/decypharr/internal/nntp"
)

const (
	ReasonBudgetExpired = "the parse budget expired"
	ReasonNothingLeft   = "no eligible release files"
	ReasonNoAnswer      = "a probe returned no result"
	ReasonIncomplete    = "the release could not be checked"
	ReasonRejected      = "the release content was rejected"
	ReasonMissing       = "articles are missing from every provider"
	ReasonMalformed     = "articles are missing but the NZB is malformed"
)

type ProbeOutcome struct {
	Candidate          string
	Answer             nntp.Answer
	Gate               gate.Result
	BudgetExpired      bool
	PostFilterSurvived bool
	Malformed          bool
}

func Reduce(outcomes []ProbeOutcome) (outcome.ReleaseVerdict, string) {
	ordered := slices.Clone(outcomes)
	slices.SortStableFunc(ordered, func(a, b ProbeOutcome) int {
		return cmp.Or(cmp.Compare(a.Candidate, b.Candidate), cmp.Compare(a.Gate.Reason(), b.Gate.Reason()))
	})
	if slices.ContainsFunc(ordered, func(o ProbeOutcome) bool { return o.BudgetExpired }) {
		return outcome.ReleaseVerdict{}, ReasonBudgetExpired
	}
	survivors := slices.DeleteFunc(ordered, func(o ProbeOutcome) bool { return !o.PostFilterSurvived })
	if len(survivors) == 0 {
		return outcome.ContentRejected(gate.Rejected(ReasonNothingLeft)), ReasonNothingLeft
	}
	if o, found := first(survivors, gate.StatusInvalid); found {
		return outcome.ReleaseVerdict{}, describe(ReasonNoAnswer, o)
	}
	if o, found := first(survivors, gate.StatusIncomplete); found {
		return outcome.ReleaseVerdict{}, describe(ReasonIncomplete, o)
	}
	if o, found := first(survivors, gate.StatusFault); found {
		return outcome.ReleaseVerdict{}, describe(ReasonRejected, o)
	}
	if o, found := first(survivors, gate.StatusRejected); found {
		return outcome.ContentRejected(o.Gate), describe(ReasonRejected, o)
	}
	if at := slices.IndexFunc(survivors, proven); at >= 0 {
		o := survivors[at]
		if slices.ContainsFunc(survivors, func(o ProbeOutcome) bool { return o.Malformed }) {
			return outcome.ReleaseVerdict{}, describe(ReasonMalformed, o)
		}
		return outcome.ArticlesMissing(o.Answer), describe(ReasonMissing, o)
	}
	if o, found := first(survivors, gate.StatusArticlesMissing); found {
		return outcome.ReleaseVerdict{}, describe(ReasonIncomplete, o)
	}
	return outcome.ReleaseVerdict{}, ""
}

func proven(o ProbeOutcome) bool {
	return o.Gate.Status() == gate.StatusArticlesMissing && o.Answer.Kind() == nntp.AnswerMissing
}

func first(outcomes []ProbeOutcome, status gate.Status) (ProbeOutcome, bool) {
	at := slices.IndexFunc(outcomes, func(o ProbeOutcome) bool { return o.Gate.Status() == status })
	if at < 0 {
		return ProbeOutcome{}, false
	}
	return outcomes[at], true
}

func describe(reason string, o ProbeOutcome) string {
	if o.Candidate != "" {
		reason += ": " + o.Candidate
	}
	if detail := o.Gate.Reason(); detail != "" {
		reason += " (" + detail + ")"
	}
	return reason
}
