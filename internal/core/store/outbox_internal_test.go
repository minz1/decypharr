package store

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
	"github.com/sirrobot01/decypharr/internal/state/statetest"
)

func reacquire(file string, second int) OutboxIntent {
	return OutboxIntent{
		Intent:    grab.ReacquireLibraryFile("sonarr", "realdebrid", "i", file, "repair-1", why),
		CreatedAt: clockAt(second), NextAttemptAt: clockAt(second),
	}
}

func enqueue(tb testing.TB, s *Store, intent OutboxIntent) OutboxIntent {
	tb.Helper()
	kept, err := s.EnqueueIntent(tb.Context(), intent)
	if err != nil {
		tb.Fatal(err)
	}
	return kept
}

func lease(tb testing.TB, s *Store, second, limit int) []OutboxIntent {
	tb.Helper()
	leased, err := s.LeaseDueIntents(tb.Context(), clockAt(second), limit)
	if err != nil {
		tb.Fatal(err)
	}
	return leased
}

func intentStates() []IntentState {
	return []IntentState{IntentPending, IntentRunning, IntentDone, IntentCancelled, IntentDead}
}

func TestIntentSuccessors(t *testing.T) {
	t.Parallel()
	statetest.Table(t, IntentSuccessors, intentStates(), []statetest.Edge[IntentState]{
		{From: IntentPending, To: IntentRunning}, {From: IntentPending, To: IntentCancelled},
		{From: IntentRunning, To: IntentPending}, {From: IntentRunning, To: IntentDone},
		{From: IntentRunning, To: IntentCancelled}, {From: IntentRunning, To: IntentDead},
	})
}

func TestEnqueueKeepsOneIntentPerKey(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	first := enqueue(t, s, reacquire("f", 1))
	want := reacquire("f", 1)
	want.ID, want.State, want.UpdatedAt = first.ID, IntentPending, clockAt(1)
	if first != want || first.ID <= 0 {
		t.Errorf("enqueued %+v, want %+v", first, want)
	}
	again := reacquire("f", 5)
	again.Intent.Reason = "another reason"
	if kept := enqueue(t, s, again); kept != first {
		t.Errorf("a second enqueue returned %+v, want %+v", kept, first)
	}
	lease(t, s, 9, 1)
	if _, moved, err := s.AckIntent(t.Context(), first.ID, clockAt(9)); err != nil || !moved {
		t.Fatal(err)
	}
	if kept := enqueue(t, s, again); kept.State != IntentDone {
		t.Errorf("a delivered intent was enqueued again: %+v", kept)
	}
	if held := listed(t, s, OutboxFilter{}); len(held) != 1 {
		t.Errorf("the outbox holds %q", summary(held))
	}
	undated := reacquire("g", 2)
	undated.NextAttemptAt = time.Time{}
	if kept := enqueue(t, s, undated); kept.NextAttemptAt != clockAt(2) {
		t.Errorf("an intent without a due time is due %v", kept.NextAttemptAt)
	}
}

func TestEnqueueRefusesWhatItCannotDeliver(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	placed(t, s, "busy")
	for name, edit := range map[string]func(*OutboxIntent){
		"no kind":        func(o *OutboxIntent) { o.Intent.Kind = "" },
		"no time":        func(o *OutboxIntent) { o.CreatedAt = time.Time{} },
		"a stored one":   func(o *OutboxIntent) { o.ID = 1 },
		"a running one":  func(o *OutboxIntent) { o.State = IntentRunning },
		"an attempted":   func(o *OutboxIntent) { o.Attempts = 1 },
		"broken text":    func(o *OutboxIntent) { o.Intent.FileID = "\xff" },
		"broken reason":  func(o *OutboxIntent) { o.Intent.Reason = "\xff" },
		"no failed grab": func(o *OutboxIntent) { o.Intent = failure("missing") },
		"a working grab": func(o *OutboxIntent) { o.Intent = failure("busy") },
	} {
		given := reacquire("f", 1)
		edit(&given)
		if kept, err := s.EnqueueIntent(t.Context(), given); err == nil {
			t.Errorf("%s was enqueued: %+v", name, kept)
		}
	}
	if held := listed(t, s, OutboxFilter{}); len(held) != 0 {
		t.Errorf("refused intents left %q", summary(held))
	}
}

func failure(grabID string) grab.Intent {
	return grab.Intent{Kind: grab.IntentArrFail, GrabID: grabID, FailureSeq: 1, Arr: "sonarr", DownloadID: "h"}
}

func TestLeaseTakesDueIntentsOldestFirst(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	for _, given := range []struct {
		file        string
		made, ready int
	}{
		{"late", 5, 5}, {"b", 2, 4}, {"a", 2, 3}, {"future", 1, 100},
	} {
		intent := reacquire(given.file, given.made)
		intent.NextAttemptAt = clockAt(given.ready)
		enqueue(t, s, intent)
	}
	if due, ok, err := s.NextIntentDueAt(t.Context()); err != nil || !ok || due != clockAt(3) {
		t.Errorf("next due %v, %v, %v; want %v", due, ok, err, clockAt(3))
	}
	if early := lease(t, s, 2, 9); len(early) != 0 {
		t.Errorf("leased %q before they were due", summary(early))
	}
	got := lease(t, s, 5, 2)
	if want := []string{
		"arr_reacquire:i:b:repair-1 running",
		"arr_reacquire:i:a:repair-1 running",
	}; !slices.Equal(
		summary(got),
		want,
	) {
		t.Errorf("leased %q, want %q", summary(got), want)
	}
	if got[0].Attempts != 1 || got[0].UpdatedAt != clockAt(5) {
		t.Errorf("leased %+v", got[0])
	}
	if rest := summary(lease(t, s, 5, 9)); !slices.Equal(rest, []string{"arr_reacquire:i:late:repair-1 running"}) {
		t.Errorf("then leased %q", rest)
	}
	if none := lease(t, s, 5, 9); len(none) != 0 {
		t.Errorf("leased %q twice", summary(none))
	}
	for _, limit := range []int{0, -1} {
		if leased, err := s.LeaseDueIntents(t.Context(), clockAt(200), limit); err == nil {
			t.Errorf("a limit of %d leased %+v", limit, leased)
		}
	}
	if _, err := s.LeaseDueIntents(t.Context(), time.Time{}, 1); err == nil {
		t.Error("leased without a time")
	}
	if _, moved, err := s.CancelIntent(t.Context(), 4, why, clockAt(6)); err != nil || !moved {
		t.Fatal(err)
	}
	if due, ok, err := s.NextIntentDueAt(t.Context()); err != nil || ok {
		t.Errorf("nothing is pending, but %v is due, %v", due, err)
	}
}

func TestIntentMoves(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		move func(*Store, int64) (OutboxIntent, bool, error)
		from []IntentState
		want OutboxIntent
	}{
		"ack": {
			func(s *Store, id int64) (OutboxIntent, bool, error) { return s.AckIntent(t.Context(), id, clockAt(9)) },
			[]IntentState{IntentRunning}, OutboxIntent{State: IntentDone, NextAttemptAt: clockAt(1)},
		},
		"retry": {
			func(s *Store, id int64) (OutboxIntent, bool, error) {
				return s.RetryIntent(t.Context(), id, clockAt(60), "refused", clockAt(9))
			},
			[]IntentState{IntentRunning},
			OutboxIntent{State: IntentPending, NextAttemptAt: clockAt(60), LastError: "refused"},
		},
		"dead letter": {
			func(s *Store, id int64) (OutboxIntent, bool, error) {
				return s.DeadLetterIntent(t.Context(), id, "gave up", clockAt(9))
			},
			[]IntentState{IntentRunning},
			OutboxIntent{State: IntentDead, NextAttemptAt: clockAt(1), LastError: "gave up"},
		},
		"cancel": {
			func(s *Store, id int64) (OutboxIntent, bool, error) {
				return s.CancelIntent(t.Context(), id, "not needed", clockAt(9))
			},
			[]IntentState{IntentPending, IntentRunning},
			OutboxIntent{State: IntentCancelled, NextAttemptAt: clockAt(1), LastError: "not needed"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, from := range intentStates() {
				checkIntentMove(t, from, slices.Contains(tc.from, from), tc.want, tc.move)
			}
			_, _, err := tc.move(memoryStore(t), 7)
			wantMissing(t, err, "an unknown intent")
		})
	}
}

func checkIntentMove(
	tb testing.TB,
	from IntentState,
	legal bool,
	target OutboxIntent,
	move func(*Store, int64) (OutboxIntent, bool, error),
) {
	tb.Helper()
	s := memoryStore(tb)
	id := enqueue(tb, s, reacquire("f", 1)).ID
	if err := update(tb, s, "outbox_intents.state", string(from)); err != nil {
		tb.Fatal(err)
	}
	before, _, err := s.GetIntent(tb.Context(), id)
	if err != nil {
		tb.Fatal(err)
	}
	want := before
	if legal {
		want = target
		want.ID, want.Intent, want.CreatedAt, want.UpdatedAt = id, before.Intent, clockAt(1), clockAt(9)
	}
	got, moved, err := move(s, id)
	if err != nil || moved != legal || got != want {
		tb.Errorf("from %s: %+v, %v, %v; want %+v, %v", from, got, moved, err, want, legal)
	}
	if held, _, getErr := s.GetIntent(tb.Context(), id); getErr != nil || held != want {
		tb.Errorf("from %s: stored %+v, %v; want %+v", from, held, getErr, want)
	}
}

func TestIntentMovesNeedATime(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	id := enqueue(t, s, reacquire("f", 1)).ID
	lease(t, s, 1, 1)
	if _, _, err := s.AckIntent(t.Context(), id, time.Time{}); err == nil {
		t.Error("acknowledged without a time")
	}
	if _, _, err := s.RetryIntent(t.Context(), id, time.Time{}, why, clockAt(2)); err == nil {
		t.Error("retried without a next attempt")
	}
	if _, err := s.RecoverRunningIntents(t.Context(), time.Time{}); err == nil {
		t.Error("recovered without a time")
	}
	if held, _, err := s.GetIntent(t.Context(), id); err != nil || held.State != IntentRunning {
		t.Errorf("refused moves left %+v, %v", held, err)
	}
	if _, found, err := s.GetIntent(t.Context(), 99); found || err != nil {
		t.Errorf("GetIntent(99) = %v, %v", found, err)
	}
}

func TestRecoverRunningIntents(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	for i, file := range []string{"a", "b", "c"} {
		enqueue(t, s, reacquire(file, i+1))
	}
	lease(t, s, 2, 9)
	recovered, err := s.RecoverRunningIntents(t.Context(), clockAt(50))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"arr_reacquire:i:a:repair-1 pending", "arr_reacquire:i:b:repair-1 pending"}
	if got := summary(recovered); !slices.Equal(got, want) {
		t.Errorf("recovered %q, want %q", got, want)
	}
	for _, intent := range recovered {
		if intent.Attempts != 1 || intent.NextAttemptAt != clockAt(50) || intent.UpdatedAt != clockAt(50) {
			t.Errorf("recovered %+v", intent)
		}
	}
	if left := listed(t, s, OutboxFilter{States: []IntentState{IntentRunning}}); len(left) != 0 {
		t.Errorf("still running: %q", summary(left))
	}
}

func TestAFailureInFlightIsNotRetriedOnceTheGrabMovedOn(t *testing.T) {
	t.Parallel()
	retry := func(s *Store, id int64) error {
		_, _, err := s.RetryIntent(t.Context(), id, clockAt(60), "arr is down", clockAt(10))
		return err
	}
	restart := func(s *Store, _ int64) error {
		_, err := s.RecoverRunningIntents(t.Context(), clockAt(10))
		return err
	}
	for name, tc := range map[string]struct {
		moveOn []grab.Event
		remove bool
		again  func(*Store, int64) error
		want   IntentState
	}{
		"still failed, retried":     {nil, false, retry, IntentPending},
		"still failed, restarted":   {nil, false, restart, IntentPending},
		"deleted, retried":          {[]grab.Event{grab.DeleteRequested{At: clockAt(9)}}, false, retry, IntentCancelled},
		"deleted, restarted":        {[]grab.Event{grab.DeleteRequested{At: clockAt(9)}}, false, restart, IntentCancelled},
		"removed, retried":          {[]grab.Event{grab.DeleteRequested{At: clockAt(9)}}, true, retry, IntentCancelled},
		"grab retried, retried":     {[]grab.Event{grab.RetryRequested{At: clockAt(9)}}, false, retry, IntentCancelled},
		"grab retried, restarted":   {[]grab.Event{grab.RetryRequested{At: clockAt(9)}}, false, restart, IntentCancelled},
		"failed again, then resent": {failAgain(), false, retry, IntentCancelled},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := memoryStore(t)
			failed := rejected(t, s, "g")
			leased := lease(t, s, 5, 1)
			commit(t, s, failed, tc.moveOn...)
			if tc.remove {
				if _, err := s.DeleteGrab(t.Context(), "g"); err != nil {
					t.Fatal(err)
				}
			}
			wantInFlight(t, s, leased[0].ID, len(tc.moveOn) == 0)
			if err := tc.again(s, leased[0].ID); err != nil {
				t.Fatal(err)
			}
			held, _, err := s.GetIntent(t.Context(), leased[0].ID)
			if err != nil || held.Intent.Kind != grab.IntentArrFail || held.State != tc.want {
				t.Errorf("the failure is %+v, %v; want it %s", held, err, tc.want)
			}
		})
	}
}

func wantInFlight(tb testing.TB, s *Store, id int64, running bool) {
	tb.Helper()
	want := IntentCancelled
	if running {
		want = IntentRunning
	}
	if held, _, err := s.GetIntent(tb.Context(), id); err != nil || held.State != want {
		tb.Fatalf("the delivery in flight is %+v, %v; want it %s", held, err, want)
	}
}

func failAgain() []grab.Event {
	return []grab.Event{
		grab.RetryRequested{At: clockAt(6)}, grab.SubmitStarted{At: clockAt(7)},
		grab.SubmitObserved{Observation: rejection(), At: clockAt(8)},
	}
}

func TestListIntentsFilters(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	rejected(t, s, "g")
	enqueue(t, s, reacquire("f", 1))
	for name, tc := range map[string]struct {
		filter OutboxFilter
		want   []string
	}{
		"all": {OutboxFilter{}, []string{
			"arr_reacquire:i:f:repair-1 pending", "arr_fail:g:1 pending", "provider_delete:g:1 pending",
		}},
		"by state": {OutboxFilter{States: []IntentState{IntentDone, IntentDead}}, []string{}},
		"by kind": {OutboxFilter{Kinds: []grab.IntentKind{grab.IntentProviderDelete, grab.IntentDirCleanup}}, []string{
			"provider_delete:g:1 pending",
		}},
		"by grab": {OutboxFilter{GrabID: "g"}, []string{"arr_fail:g:1 pending", "provider_delete:g:1 pending"}},
		"by item": {OutboxFilter{ItemID: "i"}, []string{"arr_reacquire:i:f:repair-1 pending"}},
	} {
		if got := summary(listed(t, s, tc.filter)); !slices.Equal(got, tc.want) {
			t.Errorf("%s = %q, want %q", name, got, tc.want)
		}
	}
}

func TestATamperedIntentIsNotRead(t *testing.T) {
	t.Parallel()
	for _, payload := range []string{
		"{", `{"kind":"arr_reacquire","item_id":"i","file_id":"other","occurrence":"repair-1","arr":"sonarr"}`,
		`{"kind":"arr_reacquire","item_id":"i","file_id":"f","occurrence":"repair-1","arr":"sonarr","verdict":"none"}`,
		`{"kind":"arr_reacquire","item_id":"i","file_id":"f","occurrence":"repair-1","arr":"sonarr","placement":{"attempt_id":7}}`,
	} {
		s := memoryStore(t)
		enqueue(t, s, reacquire("f", 1))
		if err := update(t, s, "outbox_intents.payload_json", payload); err != nil {
			t.Fatal(err)
		}
		if leased, err := s.LeaseDueIntents(t.Context(), clockAt(9), 1); err == nil {
			t.Errorf("%s was leased as %+v", payload, leased)
		}
	}
}

func TestAStoredIntentKeepsItsVerdict(t *testing.T) {
	t.Parallel()
	ref, err := grab.NewPlacementRef("realdebrid", "main", torrent, 7)
	if err != nil {
		t.Fatal(err)
	}
	for _, verdict := range []outcome.ReleaseVerdict{
		{}, outcome.ArticlesMissing(answertest.Missing(t)), outcome.VerdictOnRelease(rejection()),
	} {
		given := grab.Intent{
			Kind: grab.IntentProviderDelete, GrabID: "g", Placement: ref, Verdict: verdict, Reason: why,
		}
		s := memoryStore(t)
		if kept := enqueue(t, s, OutboxIntent{Intent: given, CreatedAt: clockAt(1)}); kept.Intent != given {
			t.Errorf("stored %+v, want %+v", kept.Intent, given)
		}
		if leased := lease(t, s, 1, 1); len(leased) != 1 || leased[0].Intent != given {
			t.Errorf("leased %+v, want %+v", leased, given)
		}
	}
}

func TestALaterOccurrenceIsNotHeldBackByAnEarlierOne(t *testing.T) {
	t.Parallel()
	ack := func(s *Store, id int64) (OutboxIntent, bool, error) { return s.AckIntent(t.Context(), id, clockAt(2)) }
	cancel := func(s *Store, id int64) (OutboxIntent, bool, error) {
		return s.CancelIntent(t.Context(), id, "still in use", clockAt(2))
	}
	for name, tc := range map[string]struct {
		build  func(occurrence string) grab.Intent
		finish func(*Store, int64) (OutboxIntent, bool, error)
	}{
		"reacquire after a delivery": {func(occurrence string) grab.Intent {
			return grab.ReacquireLibraryFile("sonarr", "realdebrid", "i", "f", occurrence, why)
		}, ack},
		"library delete after a cancellation": {func(occurrence string) grab.Intent {
			return grab.DeleteLibraryPlacement("i", occurrence, libraryKey("torbox", "T1"), why)
		}, cancel},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := memoryStore(t)
			first := enqueue(t, s, OutboxIntent{Intent: tc.build("one"), CreatedAt: clockAt(1)})
			lease(t, s, 1, 1)
			finished, moved, err := tc.finish(s, first.ID)
			if err != nil || !moved {
				t.Fatalf("finished %+v, %v, %v", finished, moved, err)
			}
			if again := enqueue(t, s, OutboxIntent{Intent: tc.build("one"), CreatedAt: clockAt(3)}); again != finished {
				t.Errorf("the same occurrence became %+v, want %+v", again, finished)
			}
			later := enqueue(t, s, OutboxIntent{Intent: tc.build("two"), CreatedAt: clockAt(3)})
			if later.ID == first.ID || later.State != IntentPending {
				t.Errorf("a later occurrence became %+v", later)
			}
			if leased := lease(t, s, 3, 9); len(leased) != 1 || leased[0].ID != later.ID {
				t.Errorf("leased %q, want only the later occurrence", summary(leased))
			}
		})
	}
}

func TestListAndCountIntentsPaginate(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	for i := range 5 {
		enqueue(t, s, reacquire(fmt.Sprintf("f-%d", i), i+1))
	}
	if _, err := s.ListIntents(t.Context(), OutboxFilter{Limit: -1}); err == nil {
		t.Error("negative limit was accepted")
	}
	if _, err := s.ListIntents(t.Context(), OutboxFilter{Offset: -1}); err == nil {
		t.Error("negative offset was accepted")
	}
	total, err := s.CountIntents(t.Context(), OutboxFilter{Limit: 1, Offset: 3})
	if err != nil || total != 5 {
		t.Fatalf("CountIntents = %d, %v; want 5", total, err)
	}
	page1 := listed(t, s, OutboxFilter{Limit: 2, Offset: 0})
	page2 := listed(t, s, OutboxFilter{Limit: 2, Offset: 2})
	page3 := listed(t, s, OutboxFilter{Limit: 2, Offset: 4})
	if len(page1) != 2 || len(page2) != 2 || len(page3) != 1 {
		t.Fatalf("page lengths = %d, %d, %d; want 2, 2, 1", len(page1), len(page2), len(page3))
	}
	if page1[0].Intent.FileID != "f-0" || page2[0].Intent.FileID != "f-2" || page3[0].Intent.FileID != "f-4" {
		t.Errorf("pages = %q, %q, %q", summary(page1), summary(page2), summary(page3))
	}
}

func TestListIntentsPageReturnsConsistentTotalAndPage(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	for i := range 5 {
		enqueue(t, s, reacquire(fmt.Sprintf("f-%d", i), i+1))
	}
	for i := range 3 {
		enqueue(t, s, OutboxIntent{
			Intent: grab.Intent{
				Kind:        grab.IntentDirCleanup,
				GrabID:      fmt.Sprintf("g-%d", i),
				DownloadDir: fmt.Sprintf("/tmp/g-%d", i),
				Reason:      "cleanup",
			},
			CreatedAt:     clockAt(10 + i),
			NextAttemptAt: clockAt(10 + i),
		})
	}
	if _, _, err := s.ListIntentsPage(t.Context(), OutboxFilter{Limit: -1}); err == nil {
		t.Error("negative limit was accepted by ListIntentsPage")
	}
	if _, _, err := s.ListIntentsPage(t.Context(), OutboxFilter{Offset: -1}); err == nil {
		t.Error("negative offset was accepted by ListIntentsPage")
	}

	page, total, err := s.ListIntentsPage(t.Context(), OutboxFilter{Limit: 3, Offset: 2})
	if err != nil || total != 8 || len(page) != 3 {
		t.Fatalf("unfiltered page = (%d items, total=%d, err=%v), want (3, 8, nil)", len(page), total, err)
	}
	if page[0].Intent.FileID != "f-2" || page[2].Intent.FileID != "f-4" {
		t.Errorf("unfiltered page items = %q", summary(page))
	}

	kindPage, kindTotal, err := s.ListIntentsPage(t.Context(), OutboxFilter{
		Kinds:  []grab.IntentKind{grab.IntentDirCleanup},
		Limit:  2,
		Offset: 1,
	})
	if err != nil || kindTotal != 3 || len(kindPage) != 2 {
		t.Fatalf("filtered page = (%d items, total=%d, err=%v), want (2, 3, nil)", len(kindPage), kindTotal, err)
	}
	if kindPage[0].Intent.GrabID != "g-1" || kindPage[1].Intent.GrabID != "g-2" {
		t.Errorf("filtered page items = %q", summary(kindPage))
	}

	emptyPage, emptyTotal, err := s.ListIntentsPage(t.Context(), OutboxFilter{
		Kinds:  []grab.IntentKind{grab.IntentArrReacquire},
		Limit:  2,
		Offset: 10,
	})
	if err != nil || emptyTotal != 5 || len(emptyPage) != 0 {
		t.Fatalf("past-end page = (%d items, total=%d, err=%v), want (0, 5, nil)", len(emptyPage), emptyTotal, err)
	}
}

func mustMove(tb testing.TB, moved bool, err error) {
	tb.Helper()
	if err != nil || !moved {
		tb.Fatalf("move intent: moved=%v err=%v", moved, err)
	}
}

func checkPruneMembership(tb testing.TB, s *Store, wantKept, wantGone []string) {
	tb.Helper()
	remaining := listed(tb, s, OutboxFilter{})
	gotKeys := make([]string, 0, len(remaining))
	for _, owed := range remaining {
		gotKeys = append(gotKeys, owed.Intent.DedupeKey())
	}
	for _, key := range wantKept {
		if !slices.Contains(gotKeys, key) {
			tb.Errorf("expected %q to survive pruning, remaining = %q", key, gotKeys)
		}
	}
	for _, key := range wantGone {
		if slices.Contains(gotKeys, key) {
			tb.Errorf("expected %q to be pruned, remaining = %q", key, gotKeys)
		}
	}
}

func TestPruneTerminalIntentsRespectsTTLsAndProtectsActiveArrFail(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)

	// Active failed grab creates a current arr_fail intent (at t=3).
	st := rejected(t, s, "g-failed")
	arrFail := listed(t, s, OutboxFilter{GrabID: st.ID, Kinds: []grab.IntentKind{grab.IntentArrFail}})
	if len(arrFail) != 1 {
		t.Fatalf("arr_fail intents = %+v, want 1", arrFail)
	}

	pending := enqueue(t, s, reacquire("f-pending", 10))
	running := enqueue(t, s, reacquire("f-running", 11))
	doneOld := enqueue(t, s, reacquire("f-done-old", 12))
	doneFresh := enqueue(t, s, reacquire("f-done-fresh", 13))
	cancelledOld := enqueue(t, s, reacquire("f-cancel-old", 14))
	deadMid := enqueue(t, s, reacquire("f-dead-mid", 15))
	deadOld := enqueue(t, s, reacquire("f-dead-old", 16))

	lease(t, s, 20, 20)
	_, moved, err := s.AckIntent(t.Context(), arrFail[0].ID, clockAt(20))
	mustMove(t, moved, err)
	_, moved, err = s.RetryIntent(t.Context(), pending.ID, clockAt(20), "retry", clockAt(20))
	mustMove(t, moved, err)
	_, moved, err = s.AckIntent(t.Context(), doneOld.ID, clockAt(100))
	mustMove(t, moved, err)
	_, moved, err = s.AckIntent(t.Context(), doneFresh.ID, clockAt(300))
	mustMove(t, moved, err)
	_, moved, err = s.CancelIntent(t.Context(), cancelledOld.ID, "cancelled", clockAt(100))
	mustMove(t, moved, err)
	_, moved, err = s.DeadLetterIntent(t.Context(), deadMid.ID, "dead", clockAt(100))
	mustMove(t, moved, err)
	_, moved, err = s.DeadLetterIntent(t.Context(), deadOld.ID, "dead", clockAt(50))
	mustMove(t, moved, err)

	// Prune done/cancelled <= t=200 and dead <= t=60.
	removed, err := s.PruneTerminalIntents(t.Context(), PruneIntentsParams{
		DoneBefore: clockAt(200), DeadBefore: clockAt(60),
	})
	if err != nil || removed != 3 {
		t.Fatalf("PruneTerminalIntents = %d, %v; want 3", removed, err)
	}
	checkPruneMembership(t, s,
		[]string{
			arrFail[0].Intent.DedupeKey(), pending.Intent.DedupeKey(), running.Intent.DedupeKey(),
			doneFresh.Intent.DedupeKey(), deadMid.Intent.DedupeKey(),
		},
		[]string{doneOld.Intent.DedupeKey(), cancelledOld.Intent.DedupeKey(), deadOld.Intent.DedupeKey()},
	)

	// Once the failed grab is deleted, its aged terminal arr_fail intent can be pruned.
	commit(t, s, st, grab.DeleteRequested{At: clockAt(25)})
	if _, err = s.DeleteGrab(t.Context(), st.ID); err != nil {
		t.Fatal(err)
	}
	removed, err = s.PruneTerminalIntents(t.Context(), PruneIntentsParams{
		DoneBefore: clockAt(200), DeadBefore: clockAt(60),
	})
	if err != nil || removed != 1 {
		t.Fatalf("removed after deleting failed grab = %d, %v; want 1", removed, err)
	}
	if leftover := listed(t, s, OutboxFilter{
		GrabID: st.ID, Kinds: []grab.IntentKind{grab.IntentArrFail},
	}); len(leftover) != 0 {
		t.Errorf("arr_fail survived after failed grab deletion: %+v", leftover)
	}
}
