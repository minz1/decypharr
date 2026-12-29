package store

import (
	"math"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
)

func tooLate() time.Time { return time.Date(2263, 1, 1, 0, 0, 0, 0, time.UTC) }

func TestDated(t *testing.T) {
	t.Parallel()
	last := time.Unix(0, math.MaxInt64)
	for name, tc := range map[string]struct {
		given        time.Time
		dated, ifSet bool
	}{
		"unset":     {time.Time{}, false, true},
		"epoch":     {time.Unix(0, 0), false, false},
		"before it": {time.Unix(-5, 0), false, false},
		"now":       {clockAt(0), true, true},
		"last":      {last, true, true},
		"overflow":  {last.Add(time.Nanosecond), false, false},
		"2263":      {tooLate(), false, false},
	} {
		if err := dated(tc.given, "time"); (err == nil) != tc.dated {
			t.Errorf("%s: dated = %v", name, err)
		}
		if err := datedIfSet(tc.given, "time"); (err == nil) != tc.ifSet {
			t.Errorf("%s: datedIfSet = %v", name, err)
		}
	}
}

func TestATimePast2262IsRefusedEverywhere(t *testing.T) {
	t.Parallel()
	s := memoryStore(t)
	st := placed(t, s, "g")
	publish(t, s, published("i"))
	id := enqueue(t, s, reacquire("f", 1)).ID
	lease(t, s, 1, 1)
	ctx := t.Context()
	next := func(edit func(*grab.State)) error {
		to := st
		to.UpdatedAt = clockAt(9)
		edit(&to)
		_, err := s.CommitTransition(ctx, CommitTransitionParams{From: st, Next: to})
		return err
	}
	attachAt := func(added, at time.Time) error {
		params := attachment(st, "DEF", 9)
		params.AddedAt, params.At = added, at
		_, err := s.AttachPlacement(ctx, params)
		return err
	}
	publishAt := func(at, downloaded time.Time) error {
		params := published("i")
		params.PublishedAt, params.Placements[0].DownloadedAt = at, downloaded
		_, err := s.PublishLibraryItem(ctx, params)
		return err
	}
	for name, call := range map[string]func() error{
		"creation": func() error {
			fresh := admitted(t, "h", grab.ProtocolTorrent, 0)
			fresh.CreatedAt, fresh.UpdatedAt, fresh.PhaseSince = tooLate(), tooLate(), tooLate()
			_, err := s.CreateGrab(ctx, fresh, "")
			return err
		},
		"update":   func() error { return next(func(n *grab.State) { n.UpdatedAt = tooLate() }) },
		"phase":    func() error { return next(func(n *grab.State) { n.PhaseSince = tooLate() }) },
		"stall":    func() error { return next(func(n *grab.State) { n.StalledSince = tooLate() }) },
		"failure":  func() error { return next(func(n *grab.State) { n.FailureAt = tooLate() }) },
		"download": func() error { return next(func(n *grab.State) { n.DownloadedAt = tooLate() }) },
		"links":    func() error { return next(func(n *grab.State) { n.LinksReadyAt = tooLate() }) },
		"files": func() error {
			_, err := s.CommitTransition(ctx, CommitTransitionParams{
				From: st, Next: st, PlacementFiles: &PlacementFilesUpdate{st.Active, "[]"}, At: tooLate(),
			})
			return err
		},
		"added":        func() error { return attachAt(tooLate(), clockAt(9)) },
		"attached":     func() error { return attachAt(clockAt(9), tooLate()) },
		"published":    func() error { return publishAt(tooLate(), clockAt(1)) },
		"library file": func() error { return publishAt(clockAt(9), tooLate()) },
		"bad": func() error {
			_, err := s.MarkLibraryItemBad(ctx, "i", true, clockAt(3), tooLate())
			return err
		},
		"switch": func() error {
			_, err := s.SwitchLibraryPlacement(ctx, "i", "torbox", "main", "T1", clockAt(3), tooLate())
			return err
		},
		"provider switch": func() error {
			_, err := s.SwitchLibraryItem(ctx, SwitchLibraryItemParams{
				ItemID: "i", Placement: LibraryPlacement{Key: libraryKey("torbox", "T1")},
				ExpectedUpdatedAt: clockAt(3), UpdatedAt: tooLate(),
			})
			return err
		},
		"prune": func() error {
			_, err := s.PruneLibraryItem(ctx, PruneLibraryItemParams{
				ItemID: "i", ExpectedUpdatedAt: clockAt(3), UnreferencedBefore: clockAt(9), At: tooLate(), Reason: why,
			})
			return err
		},
		"enqueued": func() error {
			_, err := s.EnqueueIntent(ctx, OutboxIntent{Intent: reacquire("x", 1).Intent, CreatedAt: tooLate()})
			return err
		},
		"due": func() error {
			given := reacquire("x", 1)
			given.NextAttemptAt = tooLate()
			_, err := s.EnqueueIntent(ctx, given)
			return err
		},
		"next attempt": func() error {
			_, _, err := s.RetryIntent(ctx, id, tooLate(), why, clockAt(2))
			return err
		},
		"moved":     func() error { _, _, err := s.AckIntent(ctx, id, tooLate()); return err },
		"leased":    func() error { _, err := s.LeaseDueIntents(ctx, tooLate(), 1); return err },
		"recovered": func() error { _, err := s.RecoverRunningIntents(ctx, tooLate()); return err },
		"sighting": func() error {
			_, err := s.RecordBreakerSighting(ctx, BreakerSighting{
				Bucket: "a", Source: SightingSweep, Reason: why, SeenAt: tooLate(),
			})
			return err
		},
		"sightings since": func() error { _, err := s.ListBreakerSightings(ctx, "a", tooLate()); return err },
		"unreferenced":    func() error { _, err := s.MarkUnreferenced(ctx, "i", tooLate()); return err },
	} {
		if err := call(); err == nil {
			t.Errorf("a %s time in 2263 was accepted", name)
		}
	}
	if held := stored(t, s, "g"); held.State != st || len(held.Placements) != 1 {
		t.Errorf("refused times left %+v, want %+v", held, st)
	}
	if early := column(t, s.db, `SELECT count(*) FROM outbox_intents
		WHERE next_attempt_ns <= 0 OR created_at_ns <= 0 OR updated_at_ns <= 0`); early[0] != "0" {
		t.Errorf("%s intents have a time before 1970", early[0])
	}
}
