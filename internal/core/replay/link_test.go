package replay_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

const importedFileID = 7

func TestAnInfringingLinkBlocklistsTheReleaseInsteadOfCompletingIt(t *testing.T) {
	t.Parallel()
	replay(t, nil, func(t *testing.T, s *stack) {
		hash := infohash(1)
		s.rd.script(hash, release{blocked: true})
		s.submit(hash, showName, tvCategory)
		s.await("the arr_fail is delivered", time.Hour, func() bool {
			owed := s.intents(grab.IntentArrFail)
			return len(owed) == 1 && owed[0].State == store.IntentDone
		})
		pass(time.Minute)

		failed := s.grabOf(hash).State
		if failed.Phase != grab.PhaseFailed || failed.FailureVerdict.Kind() != outcome.VerdictProviderRejected ||
			!strings.Contains(failed.FailureReason, "infringing_file") {
			t.Errorf("the grab is %s (%s: %q), want a provider rejection", failed.Phase, failed.FailureVerdict,
				failed.FailureReason)
		}
		if s.moves.visited(failed.ID, grab.PhaseComplete) {
			t.Error("the grab completed with a link the provider refuses")
		}
		if _, found := s.item(hash); found {
			t.Error("a dead release was published to the library")
		}
		if row, listed := s.listing(hash); !listed || row.State != "error" {
			t.Errorf("qBittorrent lists %+v (listed %t), want it failed", row, listed)
		}
		if told := s.arr.failed(hash); told != 1 {
			t.Errorf("Sonarr was told %d times, want once", told)
		}
		if live := s.rd.liveIDs(); len(live) != 0 {
			t.Errorf("Real-Debrid still holds %q", live)
		}
	})
}

func TestAnImportedItemWhoseLinkTurnsInfringingIsReacquired(t *testing.T) {
	t.Parallel()
	replay(t, nil, func(t *testing.T, s *stack) {
		hash := infohash(1)
		s.rd.script(hash, release{files: []releaseFile{{path: showName + ".mkv", size: defaultMKV}}})
		s.submit(hash, showName, tvCategory)
		s.await("the grab completes", time.Hour, s.completes(hash))
		item, found := s.item(hash)
		if !found || len(item.Files) != 1 {
			t.Fatalf("the library item is %+v (found %t), want one file", item, found)
		}
		dir := s.grabDir(tvCategory, s.grabOf(hash).State.ID)
		s.arr.imported(hash, importedFileID, filepath.Join(dir, item.Files[0].RelPath))
		s.rd.block(hash)

		report, err := s.runtime.Repair(t.Context(), store.SightingStream, hash)
		if err != nil || !slices.Equal(report.Broken, []string{hash}) {
			t.Fatalf("the stream repair reported %+v, %v\n%s", report, err, s.logs)
		}
		s.await("the arr_reacquire is delivered", time.Hour, func() bool {
			owed := s.intents(grab.IntentArrReacquire)
			return len(owed) == 1 && owed[0].State == store.IntentDone
		})
		removed, searches := s.arr.reacquired()
		if !slices.Equal(removed, []string{"7"}) || searches != 1 {
			t.Errorf("Sonarr deleted %q and searched %d times", removed, searches)
		}
		assertStaysBroken(t, s, hash)
		s.noBlocklists()
	})
}

func assertStaysBroken(t *testing.T, s *stack, hash string) {
	t.Helper()
	item, found := s.item(hash)
	if !found || !item.Bad || !item.Files[0].Broken || !strings.Contains(item.Files[0].BrokenReason, "infringing") {
		t.Fatalf("the library item is %+v (found %t), want it broken", item, found)
	}
	unrestricted := s.rd.requests(routeLink)
	report, err := s.runtime.Repair(t.Context(), store.SightingSweep)
	if err != nil || len(report.Recovered) != 0 {
		t.Errorf("the sweep reported %+v, %v", report, err)
	}
	if again := s.rd.requests(routeLink); again != unrestricted {
		t.Errorf("a full sweep unrestricted %d links", again-unrestricted)
	}
	if item, _ = s.item(hash); !item.Bad || item.Files[0].ReacquireRequestedAt.IsZero() {
		t.Errorf("the sweep recovered the item: %+v", item)
	}
}
