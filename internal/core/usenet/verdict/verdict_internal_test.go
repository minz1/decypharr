package verdict

import (
	"slices"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/usenet/gate"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
)

func TestReduce(t *testing.T) {
	t.Parallel()
	missing := answertest.Missing(t)
	dead := ProbeOutcome{
		Candidate: "dead", Answer: missing, Gate: gate.ArticlesMissing(missing, ""), PostFilterSurvived: true,
	}
	passed := ProbeOutcome{Candidate: "good", Answer: nntp.Found(), Gate: gate.Pass(), PostFilterSurvived: true}
	with := func(o ProbeOutcome, edit func(*ProbeOutcome)) ProbeOutcome {
		edit(&o)
		return o
	}
	for name, row := range map[string]struct {
		outcomes []ProbeOutcome
		verdict  outcome.VerdictKind
		reason   string
	}{
		"nothing":            {nil, outcome.VerdictContentRejected, ReasonNothingLeft},
		"all pass":           {[]ProbeOutcome{passed}, outcome.VerdictNone, ""},
		"dead survivor":      {[]ProbeOutcome{dead}, outcome.VerdictArticlesMissing, ReasonMissing},
		"dead beside a pass": {[]ProbeOutcome{passed, dead}, outcome.VerdictArticlesMissing, ReasonMissing},
		"dead but filtered out": {
			[]ProbeOutcome{passed, with(dead, func(o *ProbeOutcome) { o.PostFilterSurvived = false })},
			outcome.VerdictNone, "",
		},
		"only a filtered candidate": {
			[]ProbeOutcome{with(dead, func(o *ProbeOutcome) { o.PostFilterSurvived = false })},
			outcome.VerdictContentRejected, ReasonNothingLeft,
		},
		"dead as the budget expired": {
			[]ProbeOutcome{with(dead, func(o *ProbeOutcome) { o.BudgetExpired = true })},
			outcome.VerdictNone, ReasonBudgetExpired,
		},
		"another candidate ran out of budget": {
			[]ProbeOutcome{dead, with(passed, func(o *ProbeOutcome) { o.BudgetExpired = true })},
			outcome.VerdictNone, ReasonBudgetExpired,
		},
		"a filtered candidate marks the budget": {
			[]ProbeOutcome{dead, {BudgetExpired: true}}, outcome.VerdictNone, ReasonBudgetExpired,
		},
		"dead beside a transient failure": {
			[]ProbeOutcome{
				dead,
				{Candidate: "busy", Answer: nntp.Failed(), Gate: gate.Incomplete("503"), PostFilterSurvived: true},
			},
			outcome.VerdictNone, ReasonIncomplete,
		},
		"dead beside an unanswered probe": {
			[]ProbeOutcome{dead, {Candidate: "lost", PostFilterSurvived: true}},
			outcome.VerdictNone, ReasonNoAnswer,
		},
		"dead beside a rejected container": {
			[]ProbeOutcome{dead, {Candidate: "locked", Gate: gate.Rejected("password"), PostFilterSurvived: true}},
			outcome.VerdictContentRejected, ReasonRejected,
		},
		"dead beside an internal fault": {
			[]ProbeOutcome{dead, {Candidate: "panic", Gate: gate.Fault("panic"), PostFilterSurvived: true}},
			outcome.VerdictNone, ReasonRejected,
		},
		"rejected beside an internal fault": {
			[]ProbeOutcome{
				{Candidate: "locked", Gate: gate.Rejected("password"), PostFilterSurvived: true},
				{Candidate: "panic", Gate: gate.Fault("panic"), PostFilterSurvived: true},
			},
			outcome.VerdictNone, ReasonRejected,
		},
		"dead in a malformed release": {
			[]ProbeOutcome{with(dead, func(o *ProbeOutcome) { o.Malformed = true })},
			outcome.VerdictNone, ReasonMalformed,
		},
		"dead beside a filtered file of a malformed release": {
			[]ProbeOutcome{dead, {Candidate: "nfo", Gate: gate.Pass(), Malformed: true}},
			outcome.VerdictArticlesMissing, ReasonMissing,
		},
		"rejected": {
			[]ProbeOutcome{passed, {Candidate: "locked", Gate: gate.Rejected("password"), PostFilterSurvived: true}},
			outcome.VerdictContentRejected, ReasonRejected,
		},
		"fault": {
			[]ProbeOutcome{passed, {Candidate: "unscreened", Gate: gate.Fault("unscreened"), PostFilterSurvived: true}},
			outcome.VerdictNone, ReasonRejected,
		},
		"a missing result without the wire answer": {
			[]ProbeOutcome{with(dead, func(o *ProbeOutcome) { o.Answer = nntp.Failed() })},
			outcome.VerdictNone, ReasonIncomplete,
		},
		"a wire miss the gate did not conclude from": {
			[]ProbeOutcome{with(passed, func(o *ProbeOutcome) { o.Answer = missing })},
			outcome.VerdictNone, "",
		},
		"not found on some providers": {
			[]ProbeOutcome{with(dead, func(o *ProbeOutcome) {
				o.Answer = answertest.NotFound(t)
				o.Gate = gate.ArticlesMissing(o.Answer, "")
			})},
			outcome.VerdictNone, ReasonNoAnswer,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, outcomes := range [][]ProbeOutcome{row.outcomes, reversed(row.outcomes)} {
				got, reason := Reduce(outcomes)
				if got.Kind() != row.verdict || !strings.HasPrefix(reason, row.reason) ||
					(row.reason == "") != (reason == "") {
					t.Fatalf("Reduce = %v %q, want %v %q", got, reason, row.verdict, row.reason)
				}
			}
		})
	}
}

func reversed(outcomes []ProbeOutcome) []ProbeOutcome {
	out := slices.Clone(outcomes)
	slices.Reverse(out)
	return out
}

func TestReduceNamesTheCandidateAndLeavesItsInputAlone(t *testing.T) {
	t.Parallel()
	missing := answertest.Missing(t)
	outcomes := []ProbeOutcome{
		{Candidate: "b.mkv", Answer: missing, Gate: gate.ArticlesMissing(missing, "part 2"), PostFilterSurvived: true},
		{Candidate: "a.mkv"},
	}
	_, reason := Reduce(outcomes)
	if want := ReasonMissing + ": b.mkv (part 2)"; reason != want {
		t.Errorf("reason = %q, want %q", reason, want)
	}
	if outcomes[0].Candidate != "b.mkv" || len(outcomes) != 2 || outcomes[1].Candidate != "a.mkv" {
		t.Errorf("Reduce changed its input: %+v", outcomes)
	}
}
