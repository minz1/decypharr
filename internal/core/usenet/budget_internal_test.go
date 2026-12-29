package usenet

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/usenet/gate"
	"github.com/sirrobot01/decypharr/internal/core/usenet/verdict"
)

const budget = 10 * time.Second

func budgeted(_ *Request, c *Config) { c.Budget = budget }

func late(delay time.Duration) func(e *served) {
	return func(e *served) { e.delay, e.deaf = delay, true }
}

func expired(tb testing.TB, got ran) {
	tb.Helper()
	refused(tb, got, verdict.ReasonBudgetExpired)
	if !got.Retryable {
		tb.Fatal("an expired budget is retryable")
	}
}

func twoEpisodes(s *site) (*upload, *upload) {
	return s.post("Show.E01.mkv", video(2*testPart)), s.post("Show.E02.mkv", video(2*testPart+1))
}

func TestAHangBesideAMissClearsTheVerdict(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := newSite(t)
		lost, stuck := twoEpisodes(s)
		s.source.drop(lost.ids...)
		s.source.change(stuck.ids, func(e *served) { e.hang = true })
		started := time.Now()
		expired(t, s.run("Show.nzb", budgeted))
		if waited := time.Since(started); waited != budget {
			t.Errorf("waited %v, want the budget", waited)
		}
	})
}

func TestAMissWithinTheBudgetStands(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := newSite(t)
		lost, slow := twoEpisodes(s)
		s.source.drop(lost.ids...)
		s.source.change(slow.ids, func(e *served) { e.delay = time.Second })
		articlesMissing(t, s.run("Show.nzb", budgeted))
	})
}

func TestAnAnswerAfterTheBudgetClearsTheVerdict(t *testing.T) {
	t.Parallel()
	for name, row := range map[string]func(s *site){
		"the miss itself is late": func(s *site) {
			file := s.post("Movie.mkv", video(2*testPart))
			s.source.change(file.ids[1:], func(e *served) { e.answer, e.err = s.source.missing, errArticle })
			s.source.change(file.ids[1:], late(budget+time.Second))
		},
		"a success is late beside an early miss": func(s *site) {
			lost, slow := twoEpisodes(s)
			s.source.drop(lost.ids...)
			s.source.change(slow.ids, late(budget+time.Second))
		},
		"everything succeeds late": func(s *site) {
			s.source.change(s.post("Movie.mkv", video(2*testPart)).ids, late(budget+time.Second))
		},
		"only a filtered file, never answering": func(s *site) {
			s.source.change(s.post("setup.exe", blob("MZ", testPart)).ids, func(e *served) { e.hang = true })
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				s := newSite(t)
				row(s)
				expired(t, s.run("Release.nzb", budgeted))
			})
		})
	}
}

func TestCancellingTheCallerClearsTheVerdict(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := newSite(t)
		lost, stuck := twoEpisodes(s)
		s.source.drop(lost.ids...)
		s.source.change(stuck.ids, func(e *served) { e.hang = true })
		ctx, cancel := context.WithCancel(t.Context())
		defer time.AfterFunc(time.Second, cancel).Stop()
		expired(t, s.runIn(ctx, "Show.nzb"))
	})
}

type expiring struct {
	context.Context

	checks atomic.Int32
	alive  int32
}

func (e *expiring) Err() error {
	if e.checks.Add(1) > e.alive {
		return context.DeadlineExceeded
	}
	return nil
}

func TestABudgetThatExpiresDuringReductionClearsTheVerdict(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	lost := []finding{{
		candidate: "Movie.mkv",
		gate:      gate.ArticlesMissing(s.source.missing, "Movie.mkv"),
		answer:    s.source.missing,
	}}
	for alive, want := range map[int32]bool{0: false, 1: false, 2: true} {
		result, done := conclude(&expiring{Context: t.Context(), alive: alive}, release{findings: lost})
		missing := result.ReleaseVerdict == outcome.ArticlesMissing(s.source.missing)
		if !done || missing != want || result.Retryable == want {
			t.Errorf("alive for %d checks: result = %+v, %v", alive, result, done)
		}
	}
}
