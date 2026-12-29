package runtime_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/arr"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

func (h *harness) library(infoHash string) store.LibraryItemSnapshot {
	h.tb.Helper()
	id := h.add(torrentOf(infoHash))
	after(time.Second)
	h.expect(id, grab.PhaseComplete)
	h.remove(id, true)
	after(5 * time.Second)
	if !h.gone(id) {
		h.tb.Fatalf("the imported grab was not reaped\n%s", h.logs)
	}
	return h.item(infoHash)
}

func (h *harness) ledger() []string {
	h.tb.Helper()
	held, err := h.runtime.PruneLedger(h.tb.Context())
	if err != nil {
		h.tb.Fatal(err)
	}
	var out []string
	for _, entry := range held {
		out = append(out, entry.ItemID)
	}
	return out
}

func (h *harness) prune() runtime.PruneReport {
	h.tb.Helper()
	report, err := h.runtime.Prune(h.tb.Context())
	if err != nil {
		h.tb.Fatal(err)
	}
	return report
}

func pruning(h *harness) {
	h.config.Timing.PruneRetention, h.config.Timing.PruneInterval = 48*time.Hour, 24*365*time.Hour
	h.config.Outbox.PollInterval = time.Hour
}

func TestAnUnreferencedItemIsRetiredAfterTheRetention(t *testing.T) {
	t.Parallel()
	simulate(t, pruning, func(t *testing.T, h *harness) {
		h.library(hash)
		h.library(otherHash)
		h.library(thirdHash)
		h.references.set(hash, runtime.Unreferenced)
		h.references.set(otherHash, runtime.Unreferenced)
		if report := h.prune(); !slices.Equal(report.Unknown, []string{thirdHash}) || len(report.Marked) != 2 {
			t.Errorf("reported %+v", report)
		}
		if got := h.ledger(); len(got) != 2 {
			t.Errorf("the ledger holds %q", got)
		}
		after(24 * time.Hour)
		h.references.set(otherHash, runtime.Referenced)
		if report := h.prune(); !slices.Equal(report.Cleared, []string{otherHash}) || len(report.Retired) != 0 {
			t.Errorf("reported %+v", report)
		}
		h.references.set(otherHash, runtime.Unreferenced)
		after(23 * time.Hour)
		h.prune()
		h.item(hash)
		after(2 * time.Hour)
		news, cancel := h.runtime.SubscribeLibraryChanges()
		defer cancel()
		if report := h.prune(); !slices.Equal(report.Retired, []string{hash}) {
			t.Errorf("reported %+v", report)
		}
		if change := <-news; !slices.Equal(change.Removed, []string{hash}) {
			t.Errorf("announced %+v", change)
		}
		after(time.Second)
		h.noItem(hash)
		h.item(otherHash)
		h.item(thirdHash)
		if got := h.rd.deletes(); !slices.Equal(got, []string{"R1"}) {
			t.Errorf("deleted %q", got)
		}
	})
}

func TestPruneNeverRetiresOnDoubt(t *testing.T) {
	t.Parallel()
	simulate(t, pruning, func(t *testing.T, h *harness) {
		h.library(hash)
		h.references.set(hash, runtime.Unreferenced)
		h.prune()
		after(72 * time.Hour)
		h.references.err = errors.New("the mount is down")
		if _, err := h.runtime.Prune(t.Context()); err == nil {
			t.Error("a failed check was not reported")
		}
		h.references.err = nil
		calls := 0
		h.references.hook = func() {
			if calls++; calls == 2 {
				h.references.seen[hash] = runtime.Referenced
			}
		}
		if report := h.prune(); len(report.Retired) != 0 || !slices.Equal(report.Cleared, []string{hash}) {
			t.Errorf("reported %+v though it was used again", report)
		}
		if got := h.ledger(); len(got) != 0 {
			t.Errorf("the ledger still counts %q", got)
		}
		h.references.hook = nil
		h.references.set(hash, runtime.Unreferenced)
		if report := h.prune(); !slices.Equal(report.Marked, []string{hash}) {
			t.Errorf("reported %+v on the first look since it was used", report)
		}
		after(72 * time.Hour)
		held := h.add(torrentOf(hash))
		if report := h.prune(); len(report.Retired) != 0 {
			t.Errorf("retired %q under the grab %s", report.Retired, held)
		}
		h.item(hash)
	})
}

func TestPruneNeedsACheckerAndARetention(t *testing.T) {
	t.Parallel()
	simulate(t, nil, func(t *testing.T, h *harness) {
		if _, err := h.runtime.Prune(t.Context()); err == nil {
			t.Error("pruned without a retention")
		}
		if _, err := h.runtime.Repair(t.Context(), store.SightingManual); err == nil {
			t.Error("repaired without a prober")
		}
	})
}

func (h *harness) standardProber() {
	h.tb.Helper()
	built, err := runtime.NewProber(runtime.ProberConfig{
		Providers: []provider.Client{h.rd}, Manifests: h.manifests, Articles: h.site.source,
	})
	if err != nil {
		h.tb.Fatal(err)
	}
	h.config.Prober = built
	h.arr.imports = []arr.ImportedFile{
		{HistoryID: 1, FileID: 7, MediaID: 9, DroppedPath: "/downloads/tv/x/Season 1/Show.S01E01.mkv"},
		{HistoryID: 2, FileID: 8, MediaID: 9, DroppedPath: "/downloads/tv/x/Season 1/Show.S01E01.srt"},
	}
}

func (h *harness) repair() runtime.RepairReport {
	h.tb.Helper()
	report, err := h.runtime.Repair(h.tb.Context(), store.SightingSweep)
	if err != nil {
		h.tb.Fatal(err)
	}
	settle()
	return report
}

func (h *harness) checkSighting(runID string) {
	h.tb.Helper()
	seen, err := h.runtime.BreakerSightings(h.tb.Context(), "Sonarr:RealDebrid", time.Time{})
	if err != nil || len(seen) != 1 {
		h.tb.Fatalf("recorded %+v, %v", seen, err)
	}
	if got := seen[0]; got.Source != store.SightingSweep || got.RunID != runID || got.ItemID != hash ||
		got.Provider != realdebrid || got.PlacementID != "R1" || !strings.Contains(got.Reason, "not listed") {
		h.tb.Errorf("recorded %+v", got)
	}
}

func TestABrokenItemIsReacquiredOnceAndRecovers(t *testing.T) {
	t.Parallel()
	simulate(t, (*harness).standardProber, func(t *testing.T, h *harness) {
		h.library(hash)
		if report := h.repair(); len(report.Broken)+len(report.Unknown)+len(report.Recovered) != 0 {
			t.Errorf("a healthy library reported %+v", report)
		}
		h.rd.script(func() { h.rd.onPoll = reporting(outcome.TransientError, "status 520") })
		if report := h.repair(); !slices.Equal(report.Unknown, []string{hash}) || h.item(hash).Bad {
			t.Errorf("an outage reported %+v", report)
		}
		h.rd.script(func() { h.rd.onPoll = reporting(outcome.ConfirmedAbsent, "not listed") })
		report := h.repair()
		if !slices.Equal(report.Broken, []string{hash}) || !h.item(hash).Bad {
			t.Errorf("a lost torrent reported %+v", report)
		}
		h.wantIntents(store.OutboxFilter{ItemID: hash}, "arr_reacquire done", "arr_reacquire done")
		h.checkSighting(report.RunID)
		h.repair()
		if _, reacquired := h.arr.counts(); reacquired != 2 {
			t.Errorf("reacquired %d files, want each once", reacquired)
		}
		h.rd.script(func() { h.rd.onPoll = readied(t) })
		if again := h.repair(); !slices.Equal(again.Recovered, []string{hash}) || h.item(hash).Bad {
			t.Errorf("a recovered torrent reported %+v", again)
		}
		h.rd.script(func() { h.rd.onPoll = reporting(outcome.ConfirmedAbsent, "not listed") })
		h.repair()
		if _, reacquired := h.arr.counts(); reacquired != 4 {
			t.Errorf("reacquired %d files after breaking twice", reacquired)
		}
	})
}

func TestAMassFailureTripsTheBreakerBeforeAnyReacquire(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.standardProber()
		h.config.Outbox.Breaker.Threshold = 3
	}, func(t *testing.T, h *harness) {
		for _, infoHash := range []string{hash, otherHash, thirdHash} {
			h.library(infoHash)
		}
		h.rd.script(func() { h.rd.onPoll = reporting(outcome.ConfirmedAbsent, "not listed") })
		if report := h.repair(); len(report.Broken) != 3 || len(report.Tripped) != 1 {
			t.Errorf("reported %+v", report)
		}
		if _, reacquired := h.arr.counts(); reacquired != 0 {
			t.Errorf("reacquired %d files with the breaker open", reacquired)
		}
		h.rd.script(func() { h.rd.onPoll = readied(t) })
		h.repair()
		after(2 * time.Hour)
		if _, reacquired := h.arr.counts(); reacquired != 0 {
			t.Errorf("reacquired %d files that had recovered", reacquired)
		}
		cancelled := h.intents(store.OutboxFilter{States: []store.IntentState{store.IntentCancelled}})
		if len(slices.DeleteFunc(cancelled, func(s string) bool { return s != "arr_reacquire cancelled" })) != 6 {
			t.Errorf("the outbox cancelled %q", cancelled)
		}
	})
}

func TestMissingArticlesBreakAnNZB(t *testing.T) {
	t.Parallel()
	simulate(t, (*harness).standardProber, func(t *testing.T, h *harness) {
		id := h.add(nzbOf(h.site.post("Show.S01E02.mkv", video(3*partSize))))
		after(time.Second)
		h.expect(id, grab.PhaseComplete)
		h.repair()
		h.site.source.set(func() { h.site.source.broken = true })
		if report := h.repair(); !slices.Equal(report.Unknown, []string{id}) {
			t.Errorf("an outage reported %+v", report)
		}
		h.site.source.set(func() {
			h.site.source.broken = false
			delete(h.site.source.articles, "Show.S01E02.mkv-3@test")
		})
		if report := h.repair(); !slices.Equal(report.Broken, []string{id}) || !h.item(id).Bad {
			t.Errorf("a missing article reported %+v", report)
		}
	})
}

func TestAFileIsBrokenOnlyOnSealedEvidence(t *testing.T) {
	t.Parallel()
	place := outcome.PlacementContext{Provider: realdebrid, AccountID: account, ProviderTorrentID: "R1"}
	for name, tc := range map[string]struct {
		seen outcome.Observation
		want runtime.Health
	}{
		"absent":    {outcome.ConfirmedAbsent(place, "x"), runtime.HealthBroken},
		"rejected":  {outcome.ProviderRejected(place, "x"), runtime.HealthBroken},
		"transient": {outcome.TransientError(place, "x"), runtime.HealthUnknown},
		"account":   {outcome.AccountError(place, "x"), runtime.HealthUnknown},
		"throttled": {outcome.Throttled(place, "x"), runtime.HealthUnknown},
		"unseen":    {outcome.NotYetVisible(place, "x"), runtime.HealthUnknown},
		"waiting":   {outcome.Downloading(place, 0.1), runtime.HealthUnknown},
		"nothing":   {outcome.Observation{}, runtime.HealthUnknown},
	} {
		if got := runtime.Lost("f", tc.seen).Health(); got != tc.want {
			t.Errorf("%s = %v, want %v", name, got, tc.want)
		}
	}
	if got := runtime.Dead("f", outcome.ReleaseVerdict{}).Health(); got != runtime.HealthUnknown {
		t.Errorf("no verdict = %v", got)
	}
}

func switching(h *harness) { h.config.Providers = []provider.Client{h.rd, h.tbx} }

func TestSwitchingProviderKeepsTheItemAndRetiresTheOldTorrent(t *testing.T) {
	t.Parallel()
	simulate(t, switching, func(t *testing.T, h *harness) {
		before := h.library(hash)
		news, cancel := h.runtime.SubscribeLibraryChanges()
		defer cancel()
		result, err := h.runtime.SwitchProvider(t.Context(), hash, "TorBox", "")
		if err != nil {
			t.Fatal(err)
		}
		guards, err := h.runtime.OutboxIntents(t.Context(), store.OutboxFilter{
			ItemID: hash, States: []store.IntentState{store.IntentPending},
		})
		if err != nil || !slices.ContainsFunc(guards, func(i store.OutboxIntent) bool {
			return i.Intent.Target().Provider == torbox && i.NextAttemptAt.After(time.Now().Add(5*time.Minute))
		}) {
			t.Errorf("no delayed delete guards the new torrent: %+v, %v", guards, err)
		}
		item := h.item(hash)
		if item.Active.ProviderTorrentID != "T1" || len(item.Placements) != 1 || item.MountPath != before.MountPath ||
			!slices.Equal(
				item.Files,
				before.Files,
			) || !slices.Equal(result.Retired, []grab.PlacementKey{before.Active}) {
			t.Errorf("switched %+v to %+v, retired %+v", before, item, result.Retired)
		}
		if asked := h.tbx.submits(); len(asked) != 1 || asked[0].DownloadUncached || asked[0].InfoHash != hash {
			t.Errorf("submitted %+v", asked)
		}
		if change := <-news; !slices.Equal(change.Changed, []string{hash}) {
			t.Errorf("announced %+v", change)
		}
		after(time.Hour)
		if !slices.Equal(h.rd.deletes(), []string{"R1"}) || len(h.tbx.deletes()) != 0 {
			t.Errorf("deleted %q and %q", h.rd.deletes(), h.tbx.deletes())
		}
	})
}

func TestARefusedSwitchChangesNothing(t *testing.T) {
	t.Parallel()
	short := releaseFiles()[1:]
	for name, tc := range map[string]struct {
		answer  func(tb testing.TB) submitFunc
		deleted bool
	}{
		"not cached": {func(testing.TB) submitFunc { return refusing(outcome.ProviderRejected, "not cached") }, false},
		"uncached":   {func(testing.TB) submitFunc { return acceptedQueued }, true},
		"files missing": {func(tb testing.TB) submitFunc {
			return func(
				ctx context.Context, request provider.SubmitRequest, placement outcome.PlacementContext,
			) provider.SubmitResult {
				result := acceptedCached(tb)(ctx, request, placement)
				result.FilesJSON = filesJSON(tb, short)
				return result
			}
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			simulate(t, func(h *harness) {
				switching(h)
				h.tbx.onSubmit = tc.answer(t)
			}, func(t *testing.T, h *harness) {
				before := h.library(hash)
				if _, err := h.runtime.SwitchProvider(t.Context(), hash, torbox, account); err == nil {
					t.Error("switched")
				}
				after(time.Minute)
				if item := h.item(hash); item.Active != before.Active || !item.UpdatedAt.Equal(before.UpdatedAt) {
					t.Errorf("the item became %+v", item)
				}
				if got := len(h.tbx.deletes()) == 1; got != tc.deleted || len(h.rd.deletes()) != 0 {
					t.Errorf("deleted %q and %q", h.tbx.deletes(), h.rd.deletes())
				}
			})
		})
	}
}

func TestASwitchNeedsATorrentAndAKnownProvider(t *testing.T) {
	t.Parallel()
	simulate(t, switching, func(t *testing.T, h *harness) {
		h.library(hash)
		id := h.add(nzbOf(h.site.post("Show.S01E02.mkv", video(partSize))))
		after(time.Second)
		for name, attempt := range map[string][3]string{
			"no item": {"missing", torbox, ""}, "an NZB": {id, torbox, ""}, "no provider": {hash, "alldebrid", ""},
			"no account": {hash, torbox, "other"},
		} {
			if _, err := h.runtime.SwitchProvider(t.Context(), attempt[0], attempt[1], attempt[2]); err == nil {
				t.Errorf("switched with %s", name)
			}
		}
	})
}

func TestAnImportWebhookRefreshesItsGrabAndItem(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		pruning(h)
		h.config.Timing.Poll = time.Hour
		h.rd.onSubmit = acceptedQueued
	}, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		settle()
		h.expect(id, grab.PhaseProvider)
		allowed := func(r *http.Request) bool { return r.Header.Get("X-Key") == "secret" }
		handler, err := h.runtime.ImportWebhook("Sonarr", allowed)
		if err != nil {
			t.Fatal(err)
		}
		call := func(key, body string) int {
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(body))
			request.Header.Set("X-Key", key)
			answer := httptest.NewRecorder()
			handler.ServeHTTP(answer, request)
			settle()
			return answer.Code
		}
		body := `{"eventType":"Download","downloadId":"` + strings.ToUpper(hash) + `"}`
		if code := call("wrong", body); code != http.StatusUnauthorized {
			t.Errorf("an unknown caller got %d", code)
		}
		h.expect(id, grab.PhaseProvider)
		if code := call("secret", body); code != http.StatusOK {
			t.Errorf("the arr got %d", code)
		}
		h.expect(id, grab.PhaseComplete)
		if _, err = h.store.MarkUnreferenced(t.Context(), hash, time.Now()); err != nil {
			t.Fatal(err)
		}
		news, cancel := h.runtime.SubscribeLibraryChanges()
		defer cancel()
		call("secret", `{"eventType":"Test"}`)
		if got := h.ledger(); len(got) != 1 {
			t.Errorf("a test event left the ledger with %q", got)
		}
		call("secret", body)
		if got := h.ledger(); len(got) != 0 {
			t.Errorf("an import left %q unreferenced", got)
		}
		if change := <-news; !slices.Equal(change.Changed, []string{hash}) {
			t.Errorf("announced %+v", change)
		}
		if _, err = h.runtime.ImportWebhook("Sonarr", nil); err == nil {
			t.Error("a webhook was opened to everyone")
		}
		if _, err = h.runtime.ImportWebhook("personal", allowed); err == nil {
			t.Error("a profile without an arr got a webhook")
		}
	})
}

func TestReadersCannotChangeWhatTheRuntimeHolds(t *testing.T) {
	t.Parallel()
	simulate(t, nil, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		settle()
		var readers sync.WaitGroup
		for range 4 {
			readers.Go(func() {
				items, err := h.runtime.LibraryItems(t.Context())
				if err != nil || len(items) != 1 {
					t.Errorf("read %+v, %v", items, err)
					return
				}
				items[0].Files[0].Name, items[0].Placements[0].FilesJSON = "changed", "changed"
				grabs, err := h.runtime.Grabs(t.Context(), store.GrabFilter{})
				if err != nil || len(grabs) != 1 || grabs[0].State.ID != id {
					t.Errorf("read %+v, %v", grabs, err)
					return
				}
				grabs[0].Placements[0].FilesJSON = "changed"
			})
		}
		readers.Wait()
		item := h.item(hash)
		if item.Files[0].Name == "changed" || item.Placements[0].FilesJSON == "changed" ||
			h.grab(id).Placements[0].FilesJSON == "changed" {
			t.Error("a reader changed the held copy")
		}
	})
}
