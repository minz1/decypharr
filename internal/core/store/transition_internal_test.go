package store

import (
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
)

func statuses(held GrabSnapshot) []PlacementStatus {
	out := make([]PlacementStatus, 0, len(held.Placements))
	for _, placement := range held.Placements {
		out = append(out, placement.Status)
	}
	return out
}

func TestATorrentGrabSurvivesStorageAtEveryStep(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	st := commit(t, s, created(t, s, "g", grab.ProtocolTorrent, 0), grab.SubmitStarted{At: clockAt(1)})
	done := attached(t, s, st, torrent, 2)
	if done.Placement.AttemptID() <= 0 || done.Grab.State.Active != done.Placement ||
		done.Grab.State.Phase != grab.PhaseProvider || len(done.Intents) != 0 {
		t.Fatalf("attached = %+v", done)
	}
	st = done.Grab.State
	here := seen()
	for i, step := range []struct {
		obs  outcome.Observation
		want PlacementStatus
	}{
		{outcome.Queued(here, 0), PlacementQueued},
		{outcome.Downloading(here, 0.1), PlacementDownloading},
		{outcome.Downloading(here, 0.1), PlacementDownloading},
		{outcome.FinalizingNoLinks(here), PlacementDownloaded},
		{outcome.Ready(here), PlacementDownloaded},
	} {
		st = commit(t, s, st, grab.ProviderObserved{Placement: st.Active, Observation: step.obs, At: clockAt(3 + i)})
		held := stored(t, s, "g")
		active, ok := held.ActivePlacement()
		if held.State != st || !ok || active.Status != step.want || active.Progress != st.Progress {
			t.Errorf("after %v the store holds %+v, want %+v with a %s placement", step.obs, held, st, step.want)
		}
		if at := active.Context(); at.AddedAt != clockAt(2) || !at.Named() {
			t.Errorf("the placement is polled as %+v", at)
		}
	}
	st = commit(t, s, st, grab.ActionCompleted{At: clockAt(20)}, grab.DeleteRequested{At: clockAt(21)})
	held := stored(t, s, "g")
	if held.State != st || !slices.Equal(statuses(held), []PlacementStatus{PlacementDropped}) {
		t.Errorf("a deleting grab is stored as %+v", held)
	}
	if active, ok := held.ActivePlacement(); ok {
		t.Errorf("a deleting grab holds %+v", active)
	}
}

func TestAnNZBGrabSurvivesStorage(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	missing := outcome.ArticlesMissing(answertest.Missing(t))
	st := commit(t, s, created(t, s, "g", grab.ProtocolNZB, 0), grab.SubmitStarted{At: clockAt(1)},
		grab.UsenetReady{NZBMetaID: "meta", At: clockAt(2)},
		grab.UsenetFailed{Verdict: missing, Reason: "gone", At: clockAt(3)})
	if held := stored(t, s, "g"); held.State != st || held.State.FailureVerdict != missing {
		t.Errorf("stored %+v, want %+v", held.State, st)
	}
	owed := listed(t, s, OutboxFilter{})
	if len(owed) != 1 || owed[0].Intent.Verdict != missing || owed[0].State != IntentPending ||
		owed[0].CreatedAt != clockAt(3) || owed[0].NextAttemptAt != clockAt(3) || owed[0].Attempts != 0 {
		t.Errorf("the outbox holds %+v", owed)
	}
	if _, err := s.AttachPlacement(t.Context(), attachment(st, torrent, 4)); err == nil {
		t.Error("an NZB took a provider placement")
	}
	if left := column(t, s.db, "SELECT count(*) FROM placements"); left[0] != "0" {
		t.Errorf("a refused attach left %s placements", left[0])
	}
}

func TestFilesAreKeptUntilReplaced(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	st := commit(t, s, created(t, s, "g", grab.ProtocolTorrent, 0), grab.SubmitStarted{At: clockAt(1)})
	params := attachment(st, torrent, 2)
	params.FilesJSON = `["a"]`
	done, err := s.AttachPlacement(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	st = done.Grab.State
	files := func(ref grab.PlacementRef, text string) *PlacementFilesUpdate {
		return &PlacementFilesUpdate{ref, text}
	}
	for _, tc := range []struct {
		update *PlacementFilesUpdate
		at     time.Time
		files  string
		moved  time.Time
	}{
		{nil, clockAt(8), `["a"]`, clockAt(2)},
		{files(st.Active, `["b"]`), clockAt(9), `["b"]`, clockAt(9)},
		{nil, time.Time{}, `["b"]`, clockAt(9)},
		{files(st.Active, `["c"]`), time.Time{}, `["c"]`, clockAt(9).Add(time.Nanosecond)},
		{files(st.Active, `["c"]`), clockAt(3), `["c"]`, clockAt(9).Add(2 * time.Nanosecond)},
	} {
		if done, err = s.CommitTransition(t.Context(),
			CommitTransitionParams{From: st, Next: st, PlacementFiles: tc.update, At: tc.at}); err != nil {
			t.Fatal(err)
		}
		want := st
		want.UpdatedAt = tc.moved
		if got := done.Grab.Placements[0].FilesJSON; got != tc.files || done.Grab.State != want {
			t.Errorf(
				"after %+v the files are %q in %+v, want %q in %+v",
				tc.update,
				got,
				done.Grab.State,
				tc.files,
				want,
			)
		}
		st = done.Grab.State
	}
	params = attachment(st, "DEF", 10)
	params.FilesJSON = "["
	if _, err = s.AttachPlacement(t.Context(), params); err == nil {
		t.Error("a broken file list was attached")
	}
	st = commit(t, s, st, grab.ProviderObserved{
		Placement: st.Active, Observation: outcome.Downloading(seen(), 0.5), At: clockAt(11),
	})
	for name, update := range map[string]*PlacementFilesUpdate{
		"a broken list": files(st.Active, "["), "no list": files(st.Active, ""), "no placement": files(grab.PlacementRef{}, "[]"),
	} {
		if _, err = s.CommitTransition(t.Context(),
			CommitTransitionParams{From: st, Next: st, PlacementFiles: update, At: clockAt(12)}); err == nil {
			t.Errorf("%s was stored", name)
		}
	}
	if held := stored(t, s, "g"); held.State != st || held.Placements[0].FilesJSON != `["c"]` {
		t.Errorf("refused files left %+v", held)
	}
}

func TestFilesOfAnotherAttemptAreNeverStored(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	st := placed(t, s, "g")
	old := st.Active
	st = commit(t, s, st, grab.ProviderObserved{
		Placement: old, Observation: outcome.Throttled(seen(), why), At: clockAt(3),
	}, grab.SubmitStarted{At: clockAt(4)})
	st = attached(t, s, st, torrent, 5).Grab.State
	polled := grab.ProviderObserved{
		Placement: st.Active, Observation: outcome.Downloading(seen(), 0.5), At: clockAt(6),
	}
	next, _, err := grab.Transition(st, polled)
	if err != nil {
		t.Fatal(err)
	}
	deleting, owed, err := grab.Transition(st, grab.DeleteRequested{At: clockAt(6)})
	if err != nil {
		t.Fatal(err)
	}
	queued := created(t, s, "h", grab.ProtocolTorrent, 0)
	for name, params := range map[string]CommitTransitionParams{
		"files only":  {From: st, Next: st, PlacementFiles: &PlacementFilesUpdate{old, `["late"]`}},
		"with a poll": {From: st, Next: next, PlacementFiles: &PlacementFilesUpdate{old, `["late"]`}},
		"released by the way": {
			From: st, Next: deleting, Intents: owed, PlacementFiles: &PlacementFilesUpdate{st.Active, `["late"]`},
		},
		"nothing is held": {From: queued, Next: queued, PlacementFiles: &PlacementFilesUpdate{old, `["late"]`}},
	} {
		_, commitErr := s.CommitTransition(t.Context(), params)
		wantConflict(t, commitErr, name)
	}
	held := stored(t, s, "g")
	if held.State != st || held.Placements[0].FilesJSON != "[]" || held.Placements[1].FilesJSON != "[]" {
		t.Errorf("stale files left %+v", held)
	}
}

func TestOnlyOneOfManyFileWritersWins(t *testing.T) {
	t.Parallel()
	s := openFile(t, filepath.Join(t.TempDir(), "decypharr.db"))
	st := placed(t, s, "g")
	var won atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, err := s.CommitTransition(t.Context(), CommitTransitionParams{
				From: st, Next: st, PlacementFiles: &PlacementFilesUpdate{st.Active, `["x"]`}, At: st.UpdatedAt,
			})
			if err == nil {
				won.Add(1)
				return
			}
			wantConflict(t, err, "a losing file writer")
		})
	}
	wg.Wait()
	if won.Load() != 1 {
		t.Errorf("%d file writers won, want 1", won.Load())
	}
}

func TestAStaleWriterChangesNothing(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	st := placed(t, s, "g")
	poll := func(progress float64, second int) grab.ProviderObserved {
		return grab.ProviderObserved{
			Placement: st.Active, Observation: outcome.Downloading(seen(), progress),
			At: clockAt(second),
		}
	}
	current := commit(t, s, st, poll(0.5, 9))
	stale, _, err := grab.Transition(st, poll(0.1, 9))
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.CommitTransition(t.Context(), CommitTransitionParams{From: st, Next: stale})
	wantConflict(t, err, "a commit in the same phase and at the same time")
	_, err = s.AttachPlacement(t.Context(), attachment(st, "DEF", 10))
	wantConflict(t, err, "a stale attach")
	wrongPhase := current
	wrongPhase.Phase = grab.PhaseAwaitingLinks
	_, err = s.CommitTransition(t.Context(), CommitTransitionParams{From: wrongPhase, Next: wrongPhase})
	wantConflict(t, err, "a commit from another phase")
	if held := stored(t, s, "g"); held.State != current || len(held.Placements) != 1 {
		t.Errorf("a stale writer left %+v, want %+v", held, current)
	}
	gone := admitted(t, "missing", grab.ProtocolTorrent, 0)
	_, err = s.CommitTransition(t.Context(), CommitTransitionParams{From: gone, Next: gone})
	wantMissing(t, err, "a commit of an unknown grab")
	_, err = s.AttachPlacement(t.Context(), attachment(gone, torrent, 1))
	wantMissing(t, err, "an attach to an unknown grab")
}

func TestOneOfManyConcurrentWritersWins(t *testing.T) {
	t.Parallel()
	s := openFile(t, filepath.Join(t.TempDir(), "decypharr.db"))
	st := placed(t, s, "g")
	var won atomic.Int32
	var wg sync.WaitGroup
	const writers = 8
	for range writers {
		wg.Go(func() {
			next, intents, err := grab.Transition(st, grab.DeleteRequested{At: clockAt(9)})
			if err != nil {
				t.Error(err)
				return
			}
			if _, err = s.CommitTransition(t.Context(),
				CommitTransitionParams{From: st, Next: next, Intents: intents}); err == nil {
				won.Add(1)
				return
			}
			wantConflict(t, err, "a losing writer")
		})
	}
	wg.Wait()
	if won.Load() != 1 {
		t.Errorf("%d writers won, want 1", won.Load())
	}
}

func TestCommitRefusesAStateTheReducerDidNotMake(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	st := placed(t, s, "g")
	other, err := grab.NewPlacementRef("realdebrid", "main", "DEF", 9)
	if err != nil {
		t.Fatal(err)
	}
	rejection := grab.ProviderObserved{
		Placement: st.Active, Observation: outcome.ProviderRejected(seen(), why), At: clockAt(9),
	}
	failed, failedOwes, err := grab.Transition(st, rejection)
	if err != nil {
		t.Fatal(err)
	}
	deleting, deletingOwes, err := grab.Transition(st, grab.DeleteRequested{At: clockAt(9)})
	if err != nil {
		t.Fatal(err)
	}
	foreign := slices.Clone(deletingOwes)
	foreign[0].GrabID = "h"
	edited := func(edit func(*grab.State)) grab.State {
		next := st
		next.UpdatedAt = clockAt(9)
		edit(&next)
		return next
	}
	for name, tc := range map[string]struct {
		next  grab.State
		owes  []grab.Intent
		wants string
	}{
		"another category":     {edited(func(n *grab.State) { n.Admission.Category = "movies" }), nil, "frozen"},
		"another lookup key":   {edited(func(n *grab.State) { n.LookupKey = "x" }), nil, "frozen"},
		"another id":           {edited(func(n *grab.State) { n.ID = "h" }), nil, "frozen"},
		"an illegal move":      {edited(func(n *grab.State) { n.Phase = grab.PhaseComplete }), nil, "may not move"},
		"the same update time": {edited(func(n *grab.State) { n.Progress, n.UpdatedAt = 1, st.UpdatedAt }), nil, "update time"},
		"a lower failure":      {edited(func(n *grab.State) { n.FailureSeq = -1 }), nil, "went back"},
		"a made up placement":  {edited(func(n *grab.State) { n.Active = other }), nil, "AttachPlacement"},
		"progress of nothing": {
			edited(func(n *grab.State) {
				n.Active, n.Phase, n.Progress = grab.PlacementRef{}, grab.PhaseQueued, 0.5
			}), nil, "survive storage",
		},
		"local time":               {edited(func(n *grab.State) { n.PhaseSince = n.PhaseSince.In(time.FixedZone("local", 60)) }), nil, "survive storage"},
		"no message to the arr":    {failed, failedOwes[1:], "owes the intent arr_fail:g:1"},
		"no rejected torrent":      {failed, failedOwes[:1], "owes the intent provider_delete:g:1"},
		"no directory cleanup":     {deleting, deletingOwes[1:], "owes the intent dir_cleanup:g"},
		"no deleted torrent":       {deleting, deletingOwes[:1], "owes the intent provider_delete:g:1"},
		"another grab's directory": {deleting, foreign, `belongs to grab "h"`},
		"a failure while deleting": {deleting, append(slices.Clone(deletingOwes), failedOwes[0]), "does not match"},
		"an incomplete intent":     {deleting, []grab.Intent{{Kind: grab.IntentDirCleanup, GrabID: "g"}}, "incomplete"},
	} {
		_, err = s.CommitTransition(t.Context(), CommitTransitionParams{From: st, Next: tc.next, Intents: tc.owes})
		if err == nil || !strings.Contains(err.Error(), tc.wants) {
			t.Errorf("%s: CommitTransition = %v, want %q", name, err, tc.wants)
		}
	}
	if held := stored(t, s, "g"); held.State != st || held.Placements[0].Status != PlacementQueued {
		t.Errorf("refused commits left %+v", held)
	}
	if owed := listed(t, s, OutboxFilter{}); len(owed) != 0 {
		t.Errorf("refused commits left %q", summary(owed))
	}
}

func TestMovingOnCancelsAnUndeliveredFailure(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		event grab.Event
		want  []string
	}{
		"deleted": {grab.DeleteRequested{At: clockAt(9)}, []string{
			"arr_fail:g:1 cancelled", "provider_delete:g:1 pending", "dir_cleanup:g pending",
		}},
		"retried": {grab.RetryRequested{At: clockAt(9)}, []string{
			"arr_fail:g:1 cancelled", "provider_delete:g:1 pending",
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := memoryStore(t)
			failed := rejected(t, s, "g")
			rejectedAs(t, s, "other", "DEF")
			commit(t, s, failed, tc.event)
			owed := listed(t, s, OutboxFilter{GrabID: "g"})
			if got := summary(owed); !slices.Equal(got, tc.want) {
				t.Errorf("the outbox holds %q, want %q", got, tc.want)
			}
			if owed[0].LastError != reasonSuperseded || owed[0].UpdatedAt != clockAt(9) {
				t.Errorf("cancelled as %+v", owed[0])
			}
			others := listed(t, s, OutboxFilter{GrabID: "other", Kinds: []grab.IntentKind{grab.IntentArrFail}})
			if got := summary(others); !slices.Equal(got, []string{"arr_fail:other:1 pending"}) {
				t.Errorf("another grab's failure became %q", got)
			}
		})
	}
}

func TestADeliveredFailureStaysDelivered(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	failed := rejected(t, s, "g")
	if held := stored(t, s, "g"); !slices.Equal(statuses(held), []PlacementStatus{PlacementFailed}) {
		t.Errorf("a rejected grab is stored as %+v", held)
	}
	leased, err := s.LeaseDueIntents(t.Context(), clockAt(4), 1)
	if err != nil || len(leased) != 1 {
		t.Fatalf("leased %+v, %v", leased, err)
	}
	if _, moved, ackErr := s.AckIntent(t.Context(), leased[0].ID, clockAt(5)); ackErr != nil || !moved {
		t.Fatal(ackErr)
	}
	commit(t, s, failed, grab.DeleteRequested{At: clockAt(9)})
	if got := summary(listed(t, s, OutboxFilter{Kinds: []grab.IntentKind{grab.IntentArrFail}})); !slices.Equal(got,
		[]string{"arr_fail:g:1 done"}) {
		t.Errorf("the outbox holds %q", got)
	}
}

func TestASubmitThatOutlivesADeleteLeavesNoTorrent(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	st := commit(t, s, created(t, s, "g", grab.ProtocolTorrent, 0), grab.SubmitStarted{At: clockAt(1)},
		grab.DeleteRequested{At: clockAt(2)})
	done := attached(t, s, st, torrent, 3)
	if done.Grab.State != st || !slices.Equal(statuses(done.Grab), []PlacementStatus{PlacementDropped}) {
		t.Errorf("a late placement = %+v", done.Grab)
	}
	if got := summary(done.Intents); !slices.Equal(got, []string{"provider_delete:g:1 pending"}) ||
		done.Intents[0].Intent.Placement != done.Placement || done.Intents[0].CreatedAt != clockAt(3) {
		t.Errorf("a late placement owes %+v", done.Intents)
	}
}

func TestResubmittingReplacesThePlacement(t *testing.T) {
	t.Parallel()
	for torrentID, owes := range map[string][]string{torrent: {}, "DEF": {"provider_delete:g:1 pending"}} {
		s := memoryStore(t)
		st := placed(t, s, "g")
		throttled := grab.ProviderObserved{
			Placement: st.Active, Observation: outcome.Throttled(seen(), why), At: clockAt(3),
		}
		st = commit(t, s, st, throttled, grab.SubmitStarted{At: clockAt(4)})
		done := attached(t, s, st, torrentID, 5)
		if want := []PlacementStatus{PlacementDropped, PlacementQueued}; !slices.Equal(statuses(done.Grab), want) {
			t.Errorf("resubmitted as %s: placements %q, want %q", torrentID, statuses(done.Grab), want)
		}
		if got := summary(done.Intents); !slices.Equal(got, owes) {
			t.Errorf("resubmitted as %s owes %q, want %q", torrentID, got, owes)
		}
	}
}

func TestAttachRefusesAnUnnamedPlacement(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	st := commit(t, s, created(t, s, "g", grab.ProtocolTorrent, 0), grab.SubmitStarted{At: clockAt(1)})
	for name, edit := range map[string]func(*AttachPlacementParams){
		"no provider":   func(p *AttachPlacementParams) { p.Provider = "" },
		"no account":    func(p *AttachPlacementParams) { p.AccountID = "" },
		"no torrent":    func(p *AttachPlacementParams) { p.ProviderTorrentID = "" },
		"zero torrent":  func(p *AttachPlacementParams) { p.ProviderTorrentID = "0" },
		"no add time":   func(p *AttachPlacementParams) { p.AddedAt = clockAt(0).AddDate(-100, 0, 0) },
		"unknown phase": func(p *AttachPlacementParams) { p.ProviderPhase = "stalled" },
	} {
		params := attachment(st, torrent, 2)
		edit(&params)
		if done, err := s.AttachPlacement(t.Context(), params); err == nil {
			t.Errorf("%s was attached: %+v", name, done)
		}
	}
	if held := stored(t, s, "g"); held.State != st || len(held.Placements) != 0 {
		t.Errorf("refused attaches left %+v", held)
	}
}

func TestUnreadableTextStillFailsTheGrab(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	given := admitted(t, "g", grab.ProtocolTorrent, 0)
	st, err := grab.New(grab.NewParams{
		ID: "g", LookupKey: given.LookupKey, Protocol: given.Protocol, ReleaseName: "Rel\xffease",
		Admission: given.Admission, At: clockAt(0),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.CreateGrab(t.Context(), st, ""); err != nil {
		t.Fatal(err)
	}
	st = attached(t, s, commit(t, s, st, grab.SubmitStarted{At: clockAt(1)}), torrent, 2).Grab.State
	st = commit(t, s, st, grab.ProviderObserved{
		Placement: st.Active, Observation: outcome.ProviderRejected(seen(), "b\xffd"), At: clockAt(3),
	})
	if st.ReleaseName != "Rel\uFFFDease" || st.FailureReason != "b\uFFFDd" {
		t.Errorf("failed as %+v", st)
	}
	want := []string{"arr_fail:g:1 pending", "provider_delete:g:1 pending"}
	if got := summary(listed(t, s, OutboxFilter{})); !slices.Equal(got, want) {
		t.Errorf("the outbox holds %q, want %q", got, want)
	}
}

func TestCommitTakesOnlyIntentsOfItsOwnGrab(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	st := placed(t, s, "g")
	other := placed(t, s, "h")
	failed, failedOwes, err := grab.Transition(st, grab.ProviderObserved{
		Placement: st.Active, Observation: outcome.ProviderRejected(seen(), why), At: clockAt(9),
	})
	if err != nil {
		t.Fatal(err)
	}
	deleting, deletingOwes, err := grab.Transition(st, grab.DeleteRequested{At: clockAt(9)})
	if err != nil {
		t.Fatal(err)
	}
	extra := func(owes []grab.Intent, intent grab.Intent) []grab.Intent { return append(slices.Clone(owes), intent) }
	edited := func(owes []grab.Intent, edit func(*grab.Intent)) []grab.Intent {
		out := slices.Clone(owes)
		edit(&out[0])
		return out
	}
	for name, tc := range map[string]struct {
		next  grab.State
		owes  []grab.Intent
		wants string
	}{
		"another grab's directory": {
			deleting, edited(deletingOwes, func(i *grab.Intent) { i.DownloadDir = "/downloads/tv/h" }), "admitted with",
		},
		"the download root": {
			deleting, edited(deletingOwes, func(i *grab.Intent) { i.DownloadDir = "/downloads" }), "admitted with",
		},
		"another arr": {
			failed, edited(failedOwes, func(i *grab.Intent) { i.Arr = "radarr" }), "does not match",
		},
		"another download": {
			failed, edited(failedOwes, func(i *grab.Intent) { i.DownloadID = "hash-h" }), "does not match",
		},
		"another failure": {
			failed, edited(failedOwes, func(i *grab.Intent) { i.FailureSeq = 2 }), "does not match",
		},
		"no verdict": {
			failed, edited(failedOwes, func(i *grab.Intent) { i.Verdict = outcome.ReleaseVerdict{} }), "does not match",
		},
		"another grab's placement": {
			deleting, extra(deletingOwes, grab.Intent{
				Kind: grab.IntentProviderDelete, GrabID: "g", Placement: other.Active,
			}), "never had the placement",
		},
		"an unattached torrent": {
			deleting, extra(deletingOwes, grab.DeleteOrphanPlacement("g", libraryKey("torbox", "T1"), why)), "never had",
		},
		"a library delete": {
			deleting, extra(deletingOwes, libraryDelete(libraryKey("torbox", "T1")).Intent), "belongs to grab",
		},
		"a reacquire": {deleting, extra(deletingOwes, reacquire("f", 9).Intent), "belongs to grab"},
		"a reacquire for the grab": {deleting, extra(deletingOwes, func() grab.Intent {
			intent := reacquire("f", 9).Intent
			intent.GrabID = "g"
			return intent
		}()), "owes no arr_reacquire"},
	} {
		_, err = s.CommitTransition(t.Context(), CommitTransitionParams{From: st, Next: tc.next, Intents: tc.owes})
		if err == nil || !strings.Contains(err.Error(), tc.wants) {
			t.Errorf("%s: CommitTransition = %v, want %q", name, err, tc.wants)
		}
	}
	if held := stored(t, s, "g"); held.State != st || len(listed(t, s, OutboxFilter{})) != 0 {
		t.Errorf("refused intents left %+v and %q", held, summary(listed(t, s, OutboxFilter{})))
	}
	if _, err = s.CommitTransition(t.Context(),
		CommitTransitionParams{From: st, Next: deleting, Intents: deletingOwes}); err != nil {
		t.Errorf("the grab's own intents were refused: %v", err)
	}
}

func TestCommitLetsADeleteKeepTheFiles(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	for _, st := range []grab.State{placed(t, s, "g"), created(t, s, "q", grab.ProtocolTorrent, 0)} {
		next, owes, err := grab.Transition(st, grab.DeleteRequested{At: clockAt(9), KeepFiles: true})
		if err != nil {
			t.Fatal(err)
		}
		refused := []CommitTransitionParams{{From: st, Next: next, Intents: owes}}
		if st.Active.Named() {
			refused = append(refused, CommitTransitionParams{From: st, Next: next, KeepFiles: true})
		}
		for _, params := range refused {
			_, err = s.CommitTransition(t.Context(), params)
			if err == nil || !strings.Contains(err.Error(), "owes the intent") {
				t.Errorf("%s, keep %v: CommitTransition = %v", st.ID, params.KeepFiles, err)
			}
		}
		if _, err = s.CommitTransition(t.Context(), CommitTransitionParams{
			From: st, Next: next, Intents: owes, KeepFiles: true,
		}); err != nil {
			t.Fatalf("%s: a delete keeping files was refused: %v", st.ID, err)
		}
		if deleted, deleteErr := s.DeleteGrab(t.Context(), st.ID); deleteErr != nil || !deleted {
			t.Errorf("%s: DeleteGrab = %v, %v", st.ID, deleted, deleteErr)
		}
	}
	want := []string{"provider_delete:g:1 pending"}
	if got := summary(listed(t, s, OutboxFilter{})); !slices.Equal(got, want) {
		t.Errorf("the outbox holds %q, want %q", got, want)
	}
}

func TestCommitRefusesAFailureOnceTheGrabIsRetried(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	st := placed(t, s, "g")
	st = commit(t, s, st, grab.ProviderObserved{
		Placement: st.Active, Observation: outcome.Ready(seen()), At: clockAt(3),
	}, grab.ActionFailed{Permanent: true, Reason: why, At: clockAt(4)})
	owed := listed(t, s, OutboxFilter{})
	if len(owed) != 1 {
		t.Fatalf("the failure owes %q", summary(owed))
	}
	next, _, err := grab.Transition(st, grab.RetryRequested{At: clockAt(5)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.CommitTransition(t.Context(), CommitTransitionParams{
		From: st, Next: next, Intents: []grab.Intent{owed[0].Intent},
	}); err == nil {
		t.Error("a retried grab told the arr that it failed")
	}
}

func TestFilesNeedAPlacementEvenWhenNoneIsHeld(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	st := created(t, s, "g", grab.ProtocolTorrent, 0)
	if _, err := s.CommitTransition(t.Context(), CommitTransitionParams{
		From: st, Next: st, PlacementFiles: &PlacementFilesUpdate{FilesJSON: "[]"}, At: clockAt(9),
	}); err == nil {
		t.Error("files without a placement were stored")
	}
	if held := stored(t, s, "g"); held.State != st {
		t.Errorf("refused files left %+v", held.State)
	}
}

func TestCommitRefusesKeepFilesWithDirCleanup(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	st := placed(t, s, "g")
	next, intents, err := grab.Transition(st, grab.DeleteRequested{At: clockAt(5)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.CommitTransition(t.Context(), CommitTransitionParams{
		From: st, Next: next, Intents: intents, At: clockAt(5), KeepFiles: true,
	}); err == nil {
		t.Error("accepted KeepFiles alongside dir_cleanup")
	}
}
