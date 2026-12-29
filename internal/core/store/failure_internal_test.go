package store

import (
	"slices"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/grab"
)

func sameDownload(tb testing.TB, id string, protocol grab.Protocol, edit func(*grab.NewParams)) grab.State {
	tb.Helper()
	given := admitted(tb, id, protocol, 9)
	params := grab.NewParams{
		ID: id, LookupKey: "HASH-g", Protocol: protocol, ReleaseName: "Release", Admission: given.Admission,
		At: clockAt(9),
	}
	edit(&params)
	st, err := grab.New(params)
	if err != nil {
		tb.Fatal(err)
	}
	return st
}

func unedited(*grab.NewParams) {}

func byHand(p *grab.NewParams) { p.Admission.OwningArr, p.Admission.Manual = "", true }

func byRadarr(p *grab.NewParams) { p.Admission.OwningArr = "radarr" }

func leasedFailure(tb testing.TB, s *Store) (grab.State, OutboxIntent) {
	tb.Helper()
	failed := rejected(tb, s, "g")
	leased := lease(tb, s, 5, 1)
	if len(leased) != 1 || leased[0].Intent.Kind != grab.IntentArrFail {
		tb.Fatalf("leased %q", summary(leased))
	}
	return failed, leased[0]
}

func wantCurrent(tb testing.TB, s *Store, id int64, want bool, what string) {
	tb.Helper()
	if got, err := s.ArrFailStillCurrent(tb.Context(), id); err != nil || got != want {
		tb.Errorf("%s: ArrFailStillCurrent = %v, %v; want %v", what, got, err, want)
	}
}

func TestAReplacementGrabIsNotFailedByAnOlderOne(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		lease    bool
		edit     func(*grab.NewParams)
		conflict bool
		want     IntentState
	}{
		"undelivered":      {false, unedited, false, IntentCancelled},
		"in flight":        {true, unedited, true, IntentRunning},
		"another arr":      {true, byRadarr, false, IntentRunning},
		"a manual grab":    {true, byHand, false, IntentRunning},
		"another download": {true, func(p *grab.NewParams) { p.LookupKey = "other" }, false, IntentRunning},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := memoryStore(t)
			rejected(t, s, "g")
			if tc.lease {
				lease(t, s, 5, 1)
			}
			before := listed(t, s, OutboxFilter{Kinds: []grab.IntentKind{grab.IntentArrFail}})[0]
			_, err := s.CreateGrab(t.Context(), sameDownload(t, "h", grab.ProtocolTorrent, tc.edit), "")
			if tc.conflict {
				wantConflict(t, err, name)
				if _, found, getErr := s.GetGrab(t.Context(), "h"); getErr != nil || found {
					t.Errorf("conflicted replacement grab was stored: %v, %v", found, getErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			checkOlderFailure(t, s, before.ID, tc.want)
			other := listed(t, s, OutboxFilter{Kinds: []grab.IntentKind{grab.IntentProviderDelete}})
			if got := summary(other); !slices.Equal(got, []string{"provider_delete:g:1 pending"}) {
				t.Errorf("the provider delete became %q", got)
			}
		})
	}
}

func checkOlderFailure(tb testing.TB, s *Store, id int64, want IntentState) {
	tb.Helper()
	held, _, err := s.GetIntent(tb.Context(), id)
	if err != nil || held.State != want {
		tb.Fatalf("the older failure is %+v, %v; want it %s", held, err, want)
	}
	if want == IntentCancelled && (held.LastError != reasonSuperseded || held.UpdatedAt != clockAt(9)) {
		tb.Errorf("cancelled as %+v", held)
	}
	wantCurrent(tb, s, id, want == IntentRunning, "after the replacement")
	after, moved, err := s.AckIntent(tb.Context(), id, clockAt(10))
	if err != nil || moved != (want == IntentRunning) {
		tb.Errorf("acknowledged as %+v, %v, %v", after, moved, err)
	}
}

func TestArrFailStillCurrent(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	failed, message := leasedFailure(t, s)
	wantCurrent(t, s, message.ID, true, "leased")
	if _, _, err := s.RetryIntent(t.Context(), message.ID, clockAt(6), why, clockAt(6)); err != nil {
		t.Fatal(err)
	}
	wantCurrent(t, s, message.ID, false, "waiting for a retry")
	lease(t, s, 6, 9)
	wantCurrent(t, s, message.ID, true, "leased again")
	if _, err := s.ArrFailStillCurrent(t.Context(), 99); err == nil {
		t.Error("an unknown intent is current")
	} else {
		wantMissing(t, err, "an unknown intent")
	}
	remove := listed(t, s, OutboxFilter{Kinds: []grab.IntentKind{grab.IntentProviderDelete}})[0]
	if current, err := s.ArrFailStillCurrent(t.Context(), remove.ID); err == nil || current {
		t.Errorf("a provider delete is a current failure: %v, %v", current, err)
	}
	again := commit(t, s, failed, grab.RetryRequested{At: clockAt(7)})
	wantCurrent(t, s, message.ID, false, "the grab was retried")
	if err := update(t, s, "outbox_intents.state", "running"); err != nil {
		t.Fatal(err)
	}
	wantCurrent(t, s, message.ID, false, "running for a grab that was retried")
	commit(
		t,
		s,
		again,
		grab.SubmitStarted{At: clockAt(8)},
		grab.SubmitObserved{Observation: rejection(), At: clockAt(9)},
	)
	if err := update(t, s, "outbox_intents.state", "running"); err != nil {
		t.Fatal(err)
	}
	wantCurrent(t, s, message.ID, false, "running for an earlier failure")
}

func TestAFailureIsNotCurrentWhileAnotherGrabWantsTheDownload(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		edit   func(*grab.NewParams)
		events []grab.Event
		want   bool
	}{
		"queued": {unedited, nil, false},
		"failed too": {unedited, []grab.Event{
			grab.SubmitStarted{At: clockAt(10)}, grab.SubmitObserved{Observation: rejection(), At: clockAt(11)},
		}, true},
		"deleting":    {unedited, []grab.Event{grab.DeleteRequested{At: clockAt(10)}}, true},
		"another arr": {byRadarr, nil, true},
		"manual":      {byHand, nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := memoryStore(t)
			other, err := s.CreateGrab(t.Context(), sameDownload(t, "h", grab.ProtocolTorrent, tc.edit), "")
			if err != nil {
				t.Fatal(err)
			}
			_, message := leasedFailure(t, s)
			commit(t, s, other.State, tc.events...)
			wantCurrent(t, s, message.ID, tc.want, name)
			held, moved, err := s.RetryIntent(t.Context(), message.ID, clockAt(60), why, clockAt(12))
			want := IntentCancelled
			if tc.want {
				want = IntentPending
			}
			if err != nil || !moved || held.State != want {
				t.Errorf("retried as %+v, %v, %v; want it %s", held, moved, err, want)
			}
		})
	}
}

func TestDeletingAGrabCancelsItsFailures(t *testing.T) {
	t.Parallel()
	for _, state := range []IntentState{IntentPending, IntentRunning} {
		s := memoryStore(t)
		failed, message := leasedFailure(t, s)
		rejectedAs(t, s, "other", "DEF")
		commit(t, s, failed, grab.DeleteRequested{At: clockAt(9)})
		if _, err := s.db.ExecContext(t.Context(), "UPDATE outbox_intents SET state = ? WHERE kind = 'arr_fail'",
			string(state)); err != nil {
			t.Fatal(err)
		}
		if deleted, err := s.DeleteGrab(t.Context(), "g"); err != nil || !deleted {
			t.Fatalf("DeleteGrab = %v, %v", deleted, err)
		}
		if held, _, err := s.GetIntent(t.Context(), message.ID); err != nil || held.State != IntentCancelled {
			t.Errorf("a %s failure of a removed grab is %+v, %v", state, held, err)
		}
		others := listed(t, s, OutboxFilter{GrabID: "other", Kinds: []grab.IntentKind{grab.IntentArrFail}})
		if got := summary(others); !slices.Equal(got, []string{"arr_fail:other:1 " + string(state)}) {
			t.Errorf("another grab's failure became %q", got)
		}
	}
}
