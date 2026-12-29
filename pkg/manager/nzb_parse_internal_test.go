package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/pkg/hearsay"
	"github.com/sirrobot01/decypharr/pkg/manager/grab"
	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
	"github.com/sirrobot01/decypharr/pkg/usenet/parser"
)

type parseFunc = func(ctx context.Context, id, name string, content []byte, category string) (*parser.Parsed, error)

func newParseRetryManager(t *testing.T, parse parseFunc) *Manager {
	t.Helper()
	store, err := storage.NewStorage(filepath.Join(t.TempDir(), "db"), storage.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	m := &Manager{
		work:          testGroup(t),
		queue:         newQueue(store, nil, &grabIndex{}, zerolog.Nop()),
		logger:        zerolog.Nop(),
		usenetTimeout: 20 * time.Millisecond,
		parseNZBFunc:  parse,
	}
	if addErr := m.queue.Add(
		&storage.Entry{InfoHash: "nzb-1", Name: "Show.S01", Protocol: config.ProtocolNZB},
	); addErr != nil {
		t.Fatal(addErr)
	}
	return m
}

func waitOutBudget(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// Obfuscated multi-episode batches share the article broker and can each run
// out of parse budget while the provider is healthy; one more budget usually
// finishes from the broker's cache instead of blocklisting a good release.
func TestParseNZBRetriesOnceWhenOnlyItsBudgetRanOut(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		m := newParseRetryManager(
			t,
			func(ctx context.Context, _, _ string, _ []byte, _ string) (*parser.Parsed, error) {
				if calls.Add(1) == 1 {
					return &parser.Parsed{}, waitOutBudget(ctx)
				}
				return &parser.Parsed{NZB: &storage.NZB{Name: "Show.S01"}}, nil
			},
		)

		meta, err := m.parseNZB(t.Context(), "nzb-1", "Show.S01", nil, "sonarr")
		if err != nil || meta.NZB == nil || calls.Load() != 2 {
			t.Fatalf("parse = %v, %v after %d calls, want the second attempt's result", meta, err, calls.Load())
		}
	})
}

func TestParseNZBGivesUpAfterTwoBudgets(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		m := newParseRetryManager(
			t,
			func(ctx context.Context, _, _ string, _ []byte, _ string) (*parser.Parsed, error) {
				calls.Add(1)
				return &parser.Parsed{
					NZB:     &storage.NZB{Name: "Show.S01"},
					Groups:  parsedGroups(),
					Outcome: parser.Outcome{Verdict: parser.VerdictArticlesMissing, Rule: "every group failed"},
				}, waitOutBudget(ctx)
			},
		)

		parsed, err := m.parseNZB(t.Context(), "nzb-1", "Show.S01", nil, "sonarr")
		if !errors.Is(err, errParseBudget) || !errors.Is(err, context.DeadlineExceeded) || calls.Load() != 2 {
			t.Fatalf(
				"parse err = %v after %d calls, want the budget error wrapping the deadline after 2",
				err,
				calls.Load(),
			)
		}
		if !reflect.DeepEqual(parsed.Outcome, parser.Outcome{}) {
			t.Fatalf("budget expiry kept the outcome %+v, want none", parsed.Outcome)
		}
		if parsed.NZB == nil || len(parsed.Groups) != 1 {
			t.Fatalf("budget expiry dropped the NZB or groups: %+v", parsed)
		}
	})
}

func TestParseNZBDoesNotRetry(t *testing.T) {
	t.Parallel()
	cases := map[string]func(t *testing.T, m *Manager) (context.Context, parseFunc){
		"missing segment": func(t *testing.T, _ *Manager) (context.Context, parseFunc) {
			return t.Context(), func(context.Context, string, string, []byte, string) (*parser.Parsed, error) {
				return &parser.Parsed{}, customerror.ErrUsenetSegmentMissing
			}
		},
		"missing segment as the budget ran out": func(t *testing.T, _ *Manager) (context.Context, parseFunc) {
			return t.Context(), func(ctx context.Context, _, _ string, _ []byte, _ string) (*parser.Parsed, error) {
				_ = waitOutBudget(ctx)
				return &parser.Parsed{}, customerror.ErrUsenetSegmentMissing
			}
		},
		"an operation's own deadline": func(t *testing.T, _ *Manager) (context.Context, parseFunc) {
			return t.Context(), func(context.Context, string, string, []byte, string) (*parser.Parsed, error) {
				return &parser.Parsed{}, context.DeadlineExceeded
			}
		},
		"caller cancelled": func(t *testing.T, _ *Manager) (context.Context, parseFunc) {
			ctx, cancel := context.WithCancel(t.Context())
			return ctx, func(ctx context.Context, _, _ string, _ []byte, _ string) (*parser.Parsed, error) {
				cancel()
				return &parser.Parsed{}, ctx.Err()
			}
		},
		"caller deadline": func(t *testing.T, _ *Manager) (context.Context, parseFunc) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
			t.Cleanup(cancel)
			return ctx, func(ctx context.Context, _, _ string, _ []byte, _ string) (*parser.Parsed, error) {
				return &parser.Parsed{}, waitOutBudget(ctx)
			}
		},
		"entry removed": func(t *testing.T, m *Manager) (context.Context, parseFunc) {
			return t.Context(), func(ctx context.Context, id, _ string, _ []byte, _ string) (*parser.Parsed, error) {
				if err := m.queue.storage.RemoveQueued(id, nil); err != nil {
					t.Error(err)
				}
				return &parser.Parsed{}, waitOutBudget(ctx)
			}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				m := newParseRetryManager(t, nil)
				ctx, parse := setup(t, m)
				var calls atomic.Int32
				m.parseNZBFunc = func(ctx context.Context, id, n string, c []byte, cat string) (*parser.Parsed, error) {
					calls.Add(1)
					return parse(ctx, id, n, c, cat)
				}

				if _, err := m.parseNZB(ctx, "nzb-1", "Show.S01", nil, "sonarr"); err == nil || calls.Load() != 1 {
					t.Fatalf("parse err = %v after %d calls, want the first failure and no retry", err, calls.Load())
				}
			})
		})
	}
}

func storedEntry(t *testing.T, m *Manager) *storage.Entry {
	t.Helper()
	entry, err := m.queue.GetTorrent("nzb-1")
	if err != nil {
		t.Fatal(err)
	}
	return entry
}

// newParseChildCall stages nzb-1 and returns the call of its submit child on a manager whose parse is parse.
func newParseChildCall(t *testing.T, parse parseFunc) (*Manager, entryChildCall) {
	t.Helper()
	return newParseChildCallWith(t, parse, []byte("<nzb/>"))
}

func newParseChildCallWith(t *testing.T, parse parseFunc, content []byte) (*Manager, entryChildCall) {
	t.Helper()
	m := withTestConfig(t, newParseRetryManager(t, parse))
	m.usenet = newUnreachableUsenet(t)
	staged := filepath.Join(t.TempDir(), "Show.S01.nzb")
	if err := os.WriteFile(staged, content, 0o600); err != nil {
		t.Fatal(err)
	}
	entry := storedEntry(t, m)
	entry.Magnet = staged
	entry.Category = "sonarr"
	call := entryChildCall{
		kind: grab.ChildSubmit,
		grab: grab.Grab{State: grab.State{Key: "nzb-1", Phase: grab.PhaseSubmitting, NZB: true}, Entry: entry},
	}
	return m, call
}

func parsedGroups() map[string]*parser.FileGroup {
	return map[string]*parser.FileGroup{"a": {
		BaseName: "a",
		Files:    []manifest.File{{Segments: []manifest.Segment{{Number: 1, MessageID: "a@example"}}}},
	}}
}

func assertParseFailed(t *testing.T, msg entryMsg, reason string) {
	t.Helper()
	assertParseFailedAs(t, msg, grab.FailEntry, reason)
}

func assertParseFailedAs(t *testing.T, msg entryMsg, fail grab.FailEffect, reason string) {
	t.Helper()
	if msg.ev == nil || msg.ev.Kind != grab.EvParseResult || msg.ev.Outcome != grab.OutcomePermanent ||
		msg.ev.Fail != fail || !strings.Contains(msg.ev.Reason, reason) {
		t.Fatalf("parse result = %+v, want a permanent failure mentioning %q", msg.ev, reason)
	}
}

func assertParseThrottled(t *testing.T, msg entryMsg, reason string) {
	t.Helper()
	if msg.ev == nil || msg.ev.Kind != grab.EvParseResult || msg.ev.Outcome != grab.OutcomeThrottled ||
		!strings.HasPrefix(msg.ev.Reason, reason) || msg.update == nil {
		t.Fatalf("parse result = %+v, want a throttled outcome because %q", msg.ev, reason)
	}
	var e storage.Entry
	if msg.update(&e); e.LastError != msg.ev.Reason {
		t.Fatalf("record says %q, want the retry's reason %q", e.LastError, msg.ev.Reason)
	}
}

func TestParseChildThrottlesAParseThatRanOutOfTime(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, call := newParseChildCall(
			t,
			func(ctx context.Context, _, _ string, _ []byte, _ string) (*parser.Parsed, error) {
				return &parser.Parsed{}, waitOutBudget(ctx)
			},
		)

		assertParseThrottled(t, m.parseChild(t.Context(), call), "usenet parse failed: NZB parse ran out of time")
	})
}

func TestParseChildFailsAtOnceOnAMissingSegment(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	m, call := newParseChildCall(
		t,
		func(context.Context, string, string, []byte, string) (*parser.Parsed, error) {
			calls.Add(1)
			return &parser.Parsed{}, customerror.ErrUsenetSegmentMissing
		},
	)

	assertParseFailed(t, m.parseChild(t.Context(), call), "usenet parse failed")
	if calls.Load() != 1 {
		t.Fatalf("parsed %d times, want 1", calls.Load())
	}
}

func TestParseChildReportsNothingOnceStopped(t *testing.T) {
	t.Parallel()
	m, call := newParseChildCall(
		t,
		func(context.Context, string, string, []byte, string) (*parser.Parsed, error) {
			return &parser.Parsed{NZB: &storage.NZB{ID: "nzb-1", Name: "Show.S01"}, Groups: parsedGroups()}, nil
		},
	)
	m.usenetTimeout = time.Minute
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if msg := m.parseChild(ctx, call); msg.ev != nil {
		t.Fatalf("parse result = %+v, want none so the grab is looked up", msg.ev)
	}
	if _, err := os.Stat(call.grab.Entry.Magnet); err != nil {
		t.Fatalf("staged NZB lost by the interrupted parse: %v", err)
	}
}

func TestParseChildRetriesAProcessRunThatOutlivesItsBudget(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, call := newParseChildCall(
			t,
			func(context.Context, string, string, []byte, string) (*parser.Parsed, error) {
				return &parser.Parsed{NZB: &storage.NZB{ID: "nzb-1", Name: "Show.S01"}, Groups: parsedGroups()}, nil
			},
		)
		var processErr error
		m.processNZBFunc = func(ctx context.Context, _ *parser.Parsed) (*storage.NZB, usenet.ProcessResult, error) {
			select {
			case <-ctx.Done():
				processErr = ctx.Err()
			case <-time.After(time.Hour):
				processErr = errors.New("Process was never given a budget")
			}
			return nil, usenet.ProcessResult{}, processErr
		}

		assertParseThrottled(t, m.parseChild(t.Context(), call), "failed to process nzb: context deadline exceeded")
		if !errors.Is(processErr, context.DeadlineExceeded) {
			t.Fatalf("Process ended with %v, want its budget deadline", processErr)
		}
	})
}

// A manual grab keeps hearsay's verdict that the segments are gone: it fails at once instead of parsing again.
func TestParseChildFailsOnHearsayIncompleteVerdict(t *testing.T) {
	t.Parallel()
	groups := parsedGroups()
	var calls atomic.Int32
	m, call := newParseChildCall(
		t,
		func(context.Context, string, string, []byte, string) (*parser.Parsed, error) {
			calls.Add(1)
			return &parser.Parsed{NZB: &storage.NZB{Name: "Show.S01"}, Groups: groups}, nil
		},
	)
	cfg := &config.Config{}
	cfg.WithDir(t.TempDir())
	cfg.Hearsay.AdviceMode = "active"
	cfg.Usenet.Providers = []config.UsenetProvider{{Host: "news.example", Backbone: "omicron"}}
	service, err := hearsay.New(testGroup(t), cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.Close)
	service.ReportNZB(hearsay.NZBSubjectFromGroups(groups), false)
	m.hearsay = service
	call.grab.Entry.Manual = true
	var processed atomic.Int32
	m.processNZBFunc = func(context.Context, *parser.Parsed) (*storage.NZB, usenet.ProcessResult, error) {
		processed.Add(1)
		return &storage.NZB{}, usenet.ProcessResult{}, nil
	}

	msg := m.parseChild(t.Context(), call)
	assertParseFailed(t, msg, "hearsay")
	if msg.ev.Cause != "" {
		t.Fatalf("hearsay failure cause %q, want none", msg.ev.Cause)
	}
	if processed.Load() != 0 {
		t.Fatalf("Process ran %d times, want none", processed.Load())
	}
	if calls.Load() != 1 {
		t.Fatalf("parsed %d times, want 1", calls.Load())
	}
}

func TestParseNZBFirstExpiryOfAnUnqueuedEntryCarriesNoOutcome(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ran := &parser.Parsed{
			NZB:     &storage.NZB{Name: "Show.S01"},
			Groups:  parsedGroups(),
			Outcome: parser.Outcome{Verdict: parser.VerdictArticlesMissing, Rule: "every group failed"},
		}
		var calls atomic.Int32
		var m *Manager
		m = newParseRetryManager(
			t,
			func(ctx context.Context, id, _ string, _ []byte, _ string) (*parser.Parsed, error) {
				calls.Add(1)
				if err := m.queue.storage.RemoveQueued(id, nil); err != nil {
					t.Error(err)
				}
				return ran, waitOutBudget(ctx)
			},
		)

		parsed, err := m.parseNZB(t.Context(), "nzb-1", "Show.S01", nil, "sonarr")
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errParseBudget) || calls.Load() != 1 {
			t.Fatalf("parse err = %v after %d calls, want the raw deadline after 1", err, calls.Load())
		}
		if !reflect.DeepEqual(parsed.Outcome, parser.Outcome{}) {
			t.Fatalf("budget expiry kept the outcome %+v, want none", parsed.Outcome)
		}
		if parsed.NZB != ran.NZB || len(parsed.Groups) != 1 {
			t.Fatalf("budget expiry dropped the NZB or groups: %+v", parsed)
		}
		if ran.Outcome.Verdict != parser.VerdictArticlesMissing {
			t.Fatalf("budget expiry changed the parser's own result: %+v", ran.Outcome)
		}
	})
}

func TestParseChildGivesAnUnqueuedBudgetExpiryNoCause(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		groups := parsedGroups()
		var m *Manager
		m, call := newParseChildCallWith(
			t,
			func(ctx context.Context, id, _ string, _ []byte, _ string) (*parser.Parsed, error) {
				if err := m.queue.storage.RemoveQueued(id, nil); err != nil {
					t.Error(err)
				}
				return &parser.Parsed{
					Groups:  groups,
					Outcome: parser.Outcome{Verdict: parser.VerdictArticlesMissing, Rule: "every group failed"},
				}, waitOutBudget(ctx)
			},
			oneFile(48*time.Hour),
		)
		m.pruneNow = causeNow
		m.hearsay = newHearsayService(t)

		msg := m.parseChild(t.Context(), call)

		assertParseFailed(t, msg, "usenet parse failed")
		if msg.ev.Cause != "" {
			t.Fatalf("cause = %q, want none for a budget expiry", msg.ev.Cause)
		}
		if m.hearsay.NZBClaimedIncomplete(hearsay.NZBSubjectFromGroups(groups)) {
			t.Fatal("a budget expiry was reported to hearsay as a missing release")
		}
	})
}
