package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/profile"
)

const (
	why     = "why"
	torrent = "ABC"
)

func clockAt(second int) time.Time { return time.Unix(1_800_000_000+int64(second), 0).UTC() }

func admitted(tb testing.TB, id string, protocol grab.Protocol, second int) grab.State {
	tb.Helper()
	st, err := grab.New(grab.NewParams{
		ID: id, LookupKey: "hash-" + id, Protocol: protocol, ReleaseName: "Release", At: clockAt(second),
		Admission: grab.Admission{
			ProfileName: "sonarr", Category: "tv", DownloadAction: profile.ActionSymlink, DownloadUncached: true,
			OwningArr: "sonarr", DownloadDir: "/downloads/tv/" + id,
		},
	})
	if err != nil {
		tb.Fatal(err)
	}
	return st
}

func created(tb testing.TB, s *Store, id string, protocol grab.Protocol, second int) grab.State {
	tb.Helper()
	made, err := s.CreateGrab(tb.Context(), admitted(tb, id, protocol, second), "")
	if err != nil {
		tb.Fatal(err)
	}
	return made.State
}

func seen() outcome.PlacementContext {
	return outcome.PlacementContext{Provider: "realdebrid", AccountID: "main", ProviderTorrentID: torrent}
}

func commit(tb testing.TB, s *Store, st grab.State, events ...grab.Event) grab.State {
	tb.Helper()
	for _, ev := range events {
		next, intents, err := grab.Transition(st, ev)
		if err != nil {
			tb.Fatal(err)
		}
		done, err := s.CommitTransition(tb.Context(), CommitTransitionParams{From: st, Next: next, Intents: intents})
		if err != nil {
			tb.Fatal(err)
		}
		if done.Grab.State != next || len(done.Intents) != len(intents) {
			tb.Fatalf("committed %+v with %d intents, want %+v with %d", done.Grab.State, len(done.Intents), next,
				len(intents))
		}
		st = next
	}
	return st
}

func attachment(st grab.State, torrentID string, second int) AttachPlacementParams {
	return AttachPlacementParams{
		From: st, Provider: "realdebrid", AccountID: "main", ProviderTorrentID: torrentID,
		ProviderPhase: grab.ProviderQueued, AddedAt: clockAt(second), At: clockAt(second),
	}
}

func attached(tb testing.TB, s *Store, st grab.State, torrentID string, second int) Committed {
	tb.Helper()
	done, err := s.AttachPlacement(tb.Context(), attachment(st, torrentID, second))
	if err != nil {
		tb.Fatal(err)
	}
	return done
}

func placed(tb testing.TB, s *Store, id string) grab.State {
	tb.Helper()
	st := commit(tb, s, created(tb, s, id, grab.ProtocolTorrent, 0), grab.SubmitStarted{At: clockAt(1)})
	return attached(tb, s, st, torrent, 2).Grab.State
}

func rejected(tb testing.TB, s *Store, id string) grab.State {
	tb.Helper()
	return rejectedAs(tb, s, id, torrent)
}

func rejectedAs(tb testing.TB, s *Store, id, torrentID string) grab.State {
	tb.Helper()
	st := commit(tb, s, created(tb, s, id, grab.ProtocolTorrent, 0), grab.SubmitStarted{At: clockAt(1)})
	st = attached(tb, s, st, torrentID, 2).Grab.State
	held := seen()
	held.ProviderTorrentID = torrentID
	return commit(tb, s, st, grab.ProviderObserved{
		Placement: st.Active, Observation: outcome.ProviderRejected(held, why), At: clockAt(3),
	})
}

func stored(tb testing.TB, s *Store, id string) GrabSnapshot {
	tb.Helper()
	held, found, err := s.GetGrab(tb.Context(), id)
	if err != nil || !found {
		tb.Fatalf("grab %s: %v, %v", id, found, err)
	}
	return held
}

func listed(tb testing.TB, s *Store, filter OutboxFilter) []OutboxIntent {
	tb.Helper()
	intents, err := s.ListIntents(tb.Context(), filter)
	if err != nil {
		tb.Fatal(err)
	}
	return intents
}

func summary(intents []OutboxIntent) []string {
	out := make([]string, 0, len(intents))
	for _, intent := range intents {
		out = append(out, intent.Intent.DedupeKey()+" "+string(intent.State))
	}
	return out
}

func wantConflict(tb testing.TB, err error, what string) {
	tb.Helper()
	if _, ok := errors.AsType[*ConflictError](err); !ok {
		tb.Errorf("%s = %v, want a conflict", what, err)
	}
}

func wantMissing(tb testing.TB, err error, what string) {
	tb.Helper()
	if _, ok := errors.AsType[*NotFoundError](err); !ok {
		tb.Errorf("%s = %v, want it not found", what, err)
	}
}

func TestEveryOperationReportsAClosedStore(t *testing.T) {
	t.Parallel()
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "decypharr.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, now := t.Context(), clockAt(0)
	st := admitted(t, "g", grab.ProtocolTorrent, 0)
	for name, call := range map[string]func() error{
		"CreateGrab":           func() error { _, e := s.CreateGrab(ctx, st, ""); return e },
		"GetGrab":              func() error { _, _, e := s.GetGrab(ctx, "g"); return e },
		"ListGrabs":            func() error { _, e := s.ListGrabs(ctx, GrabFilter{}); return e },
		"FindGrabsByLookupKey": func() error { _, e := s.FindGrabsByLookupKey(ctx, "h"); return e },
		"CommitTransition":     func() error { _, e := s.CommitTransition(ctx, CommitTransitionParams{}); return e },
		"AttachPlacement":      func() error { _, e := s.AttachPlacement(ctx, AttachPlacementParams{}); return e },
		"DeleteGrab":           func() error { _, e := s.DeleteGrab(ctx, "g"); return e },
		"ReferenceCount":       func() error { _, e := s.PlacementReferenceCount(ctx, "a", "b", "c"); return e },
		"GetLibraryItem":       func() error { _, _, e := s.GetLibraryItem(ctx, "i"); return e },
		"ListLibraryItems":     func() error { _, e := s.ListLibraryItems(ctx); return e },
		"GetLibraryFile":       func() error { _, _, e := s.GetLibraryFile(ctx, "f"); return e },
		"DeleteLibraryItem":    func() error { _, e := s.DeleteLibraryItem(ctx, removal("i")); return e },
		"SwitchLibraryItem": func() error {
			_, e := s.SwitchLibraryItem(ctx, SwitchLibraryItemParams{})
			return e
		},
		"CompleteGrabAndPublish": func() error {
			_, e := s.CompleteGrabAndPublish(ctx, CompleteGrabParams{})
			return e
		},
		"PruneLibraryItem": func() error {
			_, e := s.PruneLibraryItem(ctx, PruneLibraryItemParams{})
			return e
		},
		"BeginAdd":              func() error { _, e := s.BeginAdd(ctx, OutboxIntent{}); return e },
		"EndAdd":                func() error { _, e := s.EndAdd(ctx, 1); return e },
		"MarkLibraryItemBad":    func() error { _, e := s.MarkLibraryItemBad(ctx, "i", true, now, now); return e },
		"EnqueueIntent":         func() error { _, e := s.EnqueueIntent(ctx, OutboxIntent{}); return e },
		"LeaseDueIntents":       func() error { _, e := s.LeaseDueIntents(ctx, now, 1); return e },
		"NextIntentDueAt":       func() error { _, _, e := s.NextIntentDueAt(ctx); return e },
		"RecoverRunningIntents": func() error { _, e := s.RecoverRunningIntents(ctx, now); return e },
		"AckIntent":             func() error { _, _, e := s.AckIntent(ctx, 1, now); return e },
		"GetIntent":             func() error { _, _, e := s.GetIntent(ctx, 1); return e },
		"ArrFailStillCurrent":   func() error { _, e := s.ArrFailStillCurrent(ctx, 1); return e },
		"ListIntents":           func() error { _, e := s.ListIntents(ctx, OutboxFilter{}); return e },
		"CountIntents":          func() error { _, e := s.CountIntents(ctx, OutboxFilter{}); return e },
		"PruneTerminalIntents": func() error {
			_, e := s.PruneTerminalIntents(ctx, PruneIntentsParams{DoneBefore: now})
			return e
		},
		"RecordBreakerSighting": func() error { _, e := s.RecordBreakerSighting(ctx, BreakerSighting{}); return e },
		"ListBreakerSightings":  func() error { _, e := s.ListBreakerSightings(ctx, "b", now); return e },
		"MarkUnreferenced":      func() error { _, e := s.MarkUnreferenced(ctx, "i", now); return e },
		"ClearUnreferenced":     func() error { _, e := s.ClearUnreferenced(ctx, "i"); return e },
		"ListPruneLedger":       func() error { _, e := s.ListPruneLedger(ctx); return e },
	} {
		if call() == nil {
			t.Errorf("%s of a closed store reports no error", name)
		}
	}
}

func rejection() outcome.Observation {
	return outcome.ProviderRejected(outcome.PlacementContext{Provider: "realdebrid"}, why)
}
