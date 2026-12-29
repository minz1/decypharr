package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/logger"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/task"
	"github.com/sirrobot01/decypharr/internal/testutil/nntpd"
	"github.com/sirrobot01/decypharr/pkg/manager/grab"
	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet"
	"github.com/sirrobot01/decypharr/pkg/usenet/parser"
)

const allNZBAttempts = 5

func dropped() error { return nntp.NewConnectionError(errors.New("connection reset")) }

type nzbRetryRig struct {
	*actorHarness

	m        *Manager
	staged   string
	copied   string
	began    time.Time
	attempts []time.Duration
	parse    func(attempt int) error
	process  func(ctx context.Context, attempt int) (usenet.ProcessResult, error)
}

func newNZBRetryRig(t *testing.T, store *storage.Storage) *nzbRetryRig {
	t.Helper()
	r := &nzbRetryRig{
		actorHarness: newActorHarness(t, store),
		parse:        func(int) error { return nil },
		process: func(context.Context, int) (usenet.ProcessResult, error) {
			return usenet.ProcessResult{}, nil
		},
		began: time.Now(),
	}
	r.m = withTestConfig(t, &Manager{
		work: testGroup(t), queue: newQueue(store, nil, r.grabs, zerolog.Nop()), grabs: r.grabs,
		logger: zerolog.Nop(), usenetTimeout: time.Minute, entries: r.a,
	})
	r.m.usenet = newUnreachableUsenet(t)
	r.m.parseNZBFunc = r.parseAttempt
	r.m.processNZBFunc = func(ctx context.Context, _ *parser.Parsed) (*storage.NZB, usenet.ProcessResult, error) {
		result, err := r.process(ctx, len(r.attempts))
		return &storage.NZB{
			ID:    "nzb-1",
			Name:  "Show.S01",
			Files: []storage.NZBFile{{Name: "a.mkv", Size: 1}},
		}, result, err
	}
	staged, err := r.m.usenet.StageNZB("nzb-1", oneFile(48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	r.staged, r.copied = staged, strings.TrimSuffix(staged, ".queued")+".nzb"
	fake := r.a.child
	r.a.child = func(call entryChildCall) func(context.Context) entryMsg {
		if call.kind == grab.ChildSubmit || call.kind == grab.ChildCleanup {
			return r.m.entryChild(call)
		}
		return fake(call)
	}
	r.a.fail = r.m.failEffects
	return r
}

func (r *nzbRetryRig) parseAttempt(context.Context, string, string, []byte, string) (*parser.Parsed, error) {
	r.attempts = append(r.attempts, time.Since(r.began))
	if err := r.parse(len(r.attempts)); err != nil {
		return &parser.Parsed{}, err
	}
	if err := os.WriteFile(r.copied, []byte("<nzb/>"), 0o600); err != nil {
		return &parser.Parsed{}, err
	}
	nzb := &storage.NZB{ID: "nzb-1", Name: "Show.S01", Path: r.copied, Status: usenet.NZBStatusParsing}
	return &parser.Parsed{NZB: nzb, Groups: parsedGroups()}, r.m.usenet.NZBStorage().AddNZB(nzb)
}

func (r *nzbRetryRig) start() {
	r.t.Helper()
	seed(r.t, r.store, &storage.Entry{
		InfoHash: "nzb-1", Name: "Show.S01", Category: "sonarr", Protocol: config.ProtocolNZB, Magnet: r.staged,
		Action: config.DownloadActionNone, Files: map[string]*storage.File{},
	}, grab.State{Phase: grab.PhaseQueued, NZB: true})
	r.mustAsk("nzb-1", grab.Event{Kind: grab.EvRecover})
	synctest.Wait()
}

func (r *nzbRetryRig) lastError() string {
	r.t.Helper()
	v, ok := r.grabs.get("nzb-1")
	if !ok {
		r.t.Fatal("the grab is gone")
	}
	return v.Entry.LastError
}

func (r *nzbRetryRig) recordStatus() string {
	r.t.Helper()
	header, err := r.m.usenet.NZBStorage().GetNZBHeader("nzb-1")
	if errors.Is(err, customerror.ErrUsenetManifestMissing) {
		return ""
	}
	if err != nil {
		r.t.Fatal(err)
	}
	return header.Status
}

func (r *nzbRetryRig) assertHeld(record string, staged bool) {
	r.t.Helper()
	if got := r.recordStatus(); got != record {
		r.t.Errorf("NZB record is %q, want %q", got, record)
	}
	for path, want := range map[string]bool{r.staged: staged, r.copied: false, r.copied + ".processing": false} {
		if _, err := os.Stat(path); (err == nil) != want {
			r.t.Errorf("%s on disk = %v, want %v", path, err == nil, want)
		}
	}
}

func (r *nzbRetryRig) assertWaiting(reason string) {
	r.t.Helper()
	r.mustBe("nzb-1", grab.PhaseThrottled)
	if got := r.lastError(); !strings.HasPrefix(got, reason) || !strings.Contains(got, "connection reset") {
		r.t.Errorf("waiting grab says %q, want %q with the fault", got, reason)
	}
	r.assertHeld("", true)
}

func (r *nzbRetryRig) assertAttempts(want ...time.Duration) {
	r.t.Helper()
	if len(r.attempts) != len(want) {
		r.t.Fatalf("attempts at %v, want %v", r.attempts, want)
	}
	for i := range want {
		if r.attempts[i] != want[i] {
			r.t.Fatalf("attempts at %v, want %v", r.attempts, want)
		}
	}
}

func (r *nzbRetryRig) failure() grab.Failure {
	r.t.Helper()
	v, _ := r.grabs.get("nzb-1")
	return v.State.Failure
}

func TestATransientNZBFailureIsRetriedUntilItSucceeds(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	synctest.Test(t, func(t *testing.T) {
		r := newNZBRetryRig(t, store)
		r.parse = func(attempt int) error {
			if attempt == 1 {
				return dropped()
			}
			return nil
		}
		r.process = func(_ context.Context, attempt int) (usenet.ProcessResult, error) {
			if attempt == 2 {
				return usenet.ProcessResult{}, dropped()
			}
			return usenet.ProcessResult{}, nil
		}
		r.start()
		r.assertWaiting("usenet parse failed: ")
		time.Sleep(time.Minute)
		r.assertWaiting("failed to process nzb: ")
		time.Sleep(2 * time.Minute)

		r.mustBe("nzb-1", grab.PhaseActing)
		r.next(grab.ChildAction)
		r.assertAttempts(0, time.Minute, 3*time.Minute)
		if got := r.lastError(); got != "" {
			t.Errorf("a grab that got through still says %q", got)
		}
		if got := r.grabs.throttlesOf("nzb-1"); got != 0 {
			t.Errorf("%d waits still counted after a success", got)
		}
		if _, err := os.Stat(r.staged); !os.IsNotExist(err) {
			t.Errorf("staged NZB kept after a success: %v", err)
		}
	})
}

func (r *nzbRetryRig) assertFailed(reason, record string) {
	r.t.Helper()
	r.mustBe("nzb-1", grab.PhaseFailed)
	if got := r.failure(); got.Reason != reason+dropped().Error() || got.Cause != "" {
		r.t.Errorf("failure %+v, want the last fault with no cause", got)
	}
	r.assertHeld(record, false)
	if got := r.grabs.throttlesOf("nzb-1"); got != 0 {
		r.t.Errorf("a failed grab still counts %d waits, so a new add would start short", got)
	}
}

func TestATransientNZBFailureFailsOnceItsRetriesAreUsed(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		parse, process error
		reason, record string
	}{
		"parse":   {parse: dropped(), reason: "usenet parse failed: "},
		"process": {process: dropped(), reason: "failed to process nzb: ", record: usenet.NZBStatusFailed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store := newTestStore(t)
			synctest.Test(t, func(t *testing.T) {
				r := newNZBRetryRig(t, store)
				r.parse = func(int) error { return tc.parse }
				r.process = func(context.Context, int) (usenet.ProcessResult, error) {
					return usenet.ProcessResult{}, tc.process
				}
				r.start()
				for wait := time.Minute; len(r.attempts) < allNZBAttempts; wait *= 2 {
					r.assertWaiting(tc.reason)
					time.Sleep(wait)
					synctest.Wait()
				}
				r.assertFailed(tc.reason, tc.record)
				time.Sleep(time.Hour)
				synctest.Wait()
				r.assertAttempts(0, time.Minute, 3*time.Minute, 7*time.Minute, 15*time.Minute)
			})
		})
	}
}

func TestDeletingAnNZBLeavesNoRecord(t *testing.T) {
	t.Parallel()
	for name, midProcess := range map[string]bool{"while it waits": false, "while it is processed": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store := newTestStore(t)
			synctest.Test(t, func(t *testing.T) {
				r := newNZBRetryRig(t, store)
				r.process = func(ctx context.Context, _ int) (usenet.ProcessResult, error) {
					if !midProcess {
						return usenet.ProcessResult{}, dropped()
					}
					<-ctx.Done()
					return usenet.ProcessResult{}, ctx.Err()
				}
				r.start()
				if midProcess && r.recordStatus() != usenet.NZBStatusParsing {
					t.Fatalf("record is %q while it is processed", r.recordStatus())
				}
				r.mustAsk("nzb-1", grab.Event{Kind: grab.EvDelete, Cleanup: grab.Cleanup{}})
				time.Sleep(2 * time.Minute)

				r.mustBe("nzb-1", grab.PhaseAbsent)
				r.assertHeld("", false)
				r.assertAttempts(0)
			})
		})
	}
}

func TestCleanupDropsOnlyAnUnfinishedNZBRecord(t *testing.T) {
	t.Parallel()
	for status, kept := range map[string]bool{
		usenet.NZBStatusParsing: false, usenet.NZBStatusCompleted: true, usenet.NZBStatusFailed: false,
	} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			m, call := parsingNZB(t)
			records := m.usenet.NZBStorage()
			if err := records.AddNZB(&storage.NZB{ID: "nzb-1", Name: "Show.S01", Status: status}); err != nil {
				t.Fatal(err)
			}
			call.kind = grab.ChildCleanup

			if msg := m.cleanupChild(t.Context(), call); msg.ev == nil || msg.ev.Kind != grab.EvCleanupDone {
				t.Fatalf("cleanup result = %+v, want done", msg.ev)
			}
			if _, err := records.GetNZBHeader("nzb-1"); (err == nil) != kept {
				t.Fatalf("record after the cleanup reads with %v, want kept %v", err, kept)
			}
		})
	}
}

func TestAnNZBWithAVerdictIsNotRetried(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		result usenet.ProcessResult
		err    error
		fail   grab.FailEffect
		cause  string
	}{
		"broken archive": {
			usenet.ProcessResult{Outcome: archiveOutcome(parser.VerdictArchiveBroken)}, dropped(),
			grab.FailBadRelease, grab.CauseArchiveBroken,
		},
		"gate missing": {usenet.ProcessResult{GateMissing: true}, dropped(), grab.FailBadRelease, ""},
		"corrupt":      {usenet.ProcessResult{}, customerror.ErrUsenetCorruptContent, grab.FailBadRelease, ""},
		"no answer":    {usenet.ProcessResult{}, errors.New("no valid files found in NZB"), grab.FailEntry, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m, call := parsingNZB(t)
			m.usenetTimeout = time.Minute
			m.processNZBFunc = func(context.Context, *parser.Parsed) (*storage.NZB, usenet.ProcessResult, error) {
				return nil, tc.result, tc.err
			}

			msg := m.parseChild(t.Context(), call)

			if msg.ev == nil || msg.ev.Outcome != grab.OutcomePermanent || msg.ev.Fail != tc.fail ||
				msg.ev.Cause != tc.cause {
				t.Fatalf("result = %+v, want a permanent %v with cause %q", msg.ev, tc.fail, tc.cause)
			}
			header, err := m.usenet.NZBStorage().GetNZBHeader("nzb-1")
			if err != nil || header.Status != usenet.NZBStatusFailed {
				t.Fatalf("record = %+v, %v; want failed", header, err)
			}
		})
	}
}

func serveUsenet(t *testing.T, m *Manager, reply func(command, messageID string) string) *nntpd.Server {
	t.Helper()
	srv, err := nntpd.New(nntpd.Config{Reply: reply})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	host, port := srv.Addr()
	store := testConfigStore(t, func(cfg *config.Config) {
		cfg.Retries = 0
		cfg.Usenet = config.Usenet{
			Providers: []config.UsenetProvider{{
				Host: host, Port: port, Username: "u", Password: "p", MaxConnections: 1,
			}},
			MaxConnections: 1, ProcessingMaxConnections: 1,
		}
	})
	root := task.NewRoot(t.Context(), "test", zerolog.Nop())
	t.Cleanup(func() { stopUsenetRoot(t, root) })
	if m.usenet, err = usenet.New(root, store, logger.Discard()); err != nil {
		t.Fatal(err)
	}
	return srv
}

func TestTheProvidersAnswerDecidesWhetherAnNZBIsRetried(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		command, reply string
		retried        bool
	}{
		"login rejected":     {"AUTHINFO", "481 authentication rejected", false},
		"login out of order": {"AUTHINFO", "482 out of sequence", false},
		"article gone":       {"STAT", "430 no such article", false},
		"provider busy":      {"STAT", "400 try again later", true},
		"provider down":      {"STAT", "503 service unavailable", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m, call := newParseChildCallWith(t, nil, oneFile(48*time.Hour))
			m.pruneNow = causeNow
			m.usenetTimeout = time.Minute
			var asked atomic.Int32
			serveUsenet(t, m, func(command, _ string) string {
				if command != tc.command {
					return ""
				}
				asked.Add(1)
				return tc.reply
			})

			msg := m.parseChild(t.Context(), call)

			if tc.retried {
				assertParseThrottled(t, msg, "usenet parse failed: ")
			} else if msg.ev == nil || msg.ev.Outcome != grab.OutcomePermanent {
				t.Fatalf("result = %+v, want a permanent failure", msg.ev)
			}
			if asked.Load() == 0 || !strings.Contains(msg.ev.Reason, tc.reply[4:]) {
				t.Fatalf("reason %q after %d replies, want the provider's %q", msg.ev.Reason, asked.Load(), tc.reply)
			}
			if _, err := os.Stat(call.grab.Entry.Magnet); err != nil {
				t.Fatalf("staged NZB gone before the grab decided: %v", err)
			}
		})
	}
}

func TestAParseThatKeepsRunningOutOfTimeFailsOnceItsRetriesAreUsed(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	synctest.Test(t, func(t *testing.T) {
		r := newNZBRetryRig(t, store)
		var rounds atomic.Int32
		r.m.parseNZBFunc = func(ctx context.Context, _, _ string, _ []byte, _ string) (*parser.Parsed, error) {
			rounds.Add(1)
			return &parser.Parsed{Outcome: missing()}, waitOutBudget(ctx)
		}
		const reason = "usenet parse failed: NZB parse ran out of time"
		r.start()
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		if got := r.lastError(); !strings.HasPrefix(got, reason) || rounds.Load() < 2 {
			t.Fatalf("after %d parses the grab says %q, want it waiting on its time budget", rounds.Load(), got)
		}
		time.Sleep(time.Hour)
		r.mustBe("nzb-1", grab.PhaseFailed)
		if got := rounds.Load(); got != 2*allNZBAttempts {
			t.Errorf("parsed %d times, want two rounds in each of %d attempts", got, allNZBAttempts)
		}
		if got := r.failure(); !strings.HasPrefix(got.Reason, reason) || got.Cause != "" {
			t.Errorf("failure %+v, want the time budget with no cause", got)
		}
		r.assertHeld("", false)
	})
}

func TestTheLastParseTimeoutFailsTheGrabNotTheRelease(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m, call := newParseChildCall(
			t,
			func(ctx context.Context, _, _ string, _ []byte, _ string) (*parser.Parsed, error) {
				return &parser.Parsed{Outcome: missing()}, waitOutBudget(ctx)
			},
		)
		call.throttles = allNZBAttempts - 1

		msg := m.parseChild(t.Context(), call)

		assertParseFailed(t, msg, "NZB parse ran out of time")
		if msg.ev.Cause != "" {
			t.Fatalf("cause = %q, want none", msg.ev.Cause)
		}
	})
}

func TestDeletingAFailedNZBLeavesNoRecord(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	synctest.Test(t, func(t *testing.T) {
		r := newNZBRetryRig(t, store)
		r.process = func(context.Context, int) (usenet.ProcessResult, error) {
			return usenet.ProcessResult{}, errors.New("no valid files found in NZB")
		}
		r.start()
		r.mustBe("nzb-1", grab.PhaseFailed)
		r.assertHeld(usenet.NZBStatusFailed, false)

		r.mustAsk("nzb-1", grab.Event{Kind: grab.EvDelete, Cleanup: grab.Cleanup{}})

		r.mustBe("nzb-1", grab.PhaseAbsent)
		r.assertHeld("", false)
	})
}

func blockRemoval(t *testing.T, path string) func() {
	t.Helper()
	blocker := filepath.Join(path, "file")
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.Remove(blocker); err != nil {
			t.Error(err)
		}
	}
}

func TestDeletingAnNZBWaitsUntilItsSourceIsGone(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	synctest.Test(t, func(t *testing.T) {
		r := newNZBRetryRig(t, store)
		r.process = func(ctx context.Context, _ int) (usenet.ProcessResult, error) {
			<-ctx.Done()
			return usenet.ProcessResult{}, ctx.Err()
		}
		r.start()
		unblock := blockRemoval(t, r.copied)

		r.mustAsk("nzb-1", grab.Event{Kind: grab.EvDelete, Cleanup: grab.Cleanup{}})
		time.Sleep(10 * time.Minute)

		r.mustBe("nzb-1", grab.PhaseDeleting)
		if got := r.recordStatus(); got != usenet.NZBStatusParsing {
			t.Fatalf("record is %q while its source is still there, want it kept", got)
		}
		unblock()
		time.Sleep(time.Hour)
		r.mustBe("nzb-1", grab.PhaseAbsent)
		r.assertHeld("", false)
	})
}

func TestCleanupLeavesAnUnreadableRecordAndFinishes(t *testing.T) {
	t.Parallel()
	m, call := parsingNZB(t)
	staged, err := m.usenet.StageNZB("other", []byte("<nzb/>"))
	if err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(filepath.Dir(filepath.Dir(staged)), "meta", "nzb-1.meta")
	if writeErr := os.WriteFile(record, []byte{0xff}, 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	if _, readErr := m.usenet.NZBStorage().GetNZBHeader("nzb-1"); !errors.Is(
		readErr, customerror.ErrUsenetManifestInvalid) {
		t.Fatalf("record reads with %v, want it unreadable", readErr)
	}

	if msg := m.cleanupChild(t.Context(), call); msg.ev == nil || msg.ev.Kind != grab.EvCleanupDone {
		t.Fatalf("cleanup result = %+v, want done", msg.ev)
	}
}

func TestAnNZBThatCannotBeDiscardedFailsInsteadOfWaiting(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	synctest.Test(t, func(t *testing.T) {
		r := newNZBRetryRig(t, store)
		r.process = func(context.Context, int) (usenet.ProcessResult, error) {
			blockRemoval(t, r.copied)
			return usenet.ProcessResult{}, dropped()
		}
		r.start()

		r.mustBe("nzb-1", grab.PhaseFailed)
		got := r.failure()
		if !strings.Contains(got.Reason, "connection reset") || !strings.Contains(got.Reason, "not tried again") {
			t.Errorf("failure %+v, want the fault and why it is not tried again", got)
		}
		if status := r.recordStatus(); status != usenet.NZBStatusFailed {
			t.Errorf("record is %q, want failed and not left parsing", status)
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		r.assertAttempts(0)
	})
}
