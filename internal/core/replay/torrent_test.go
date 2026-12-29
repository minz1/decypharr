package replay_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

const showName = "Show.S01E01.1080p.WEB-DL"

// infohash makes the n-th synthetic infohash.
func infohash(n int) string { return fmt.Sprintf("%040x", n) }

// grabDir is where the runtime writes a grab's files: <downloads>/<category>/<grab-id>.
func (s *stack) grabDir(category, grabID string) string {
	return filepath.Join(s.downloads, category, grabID)
}

func (s *stack) completes(hashes ...string) func() bool {
	return func() bool {
		for _, hash := range hashes {
			if s.phaseOf(hash) != grab.PhaseComplete {
				return false
			}
		}
		return true
	}
}

func TestDeletingOneOfTwoSameNameGrabsLeavesTheOtherUntouched(t *testing.T) {
	t.Parallel()
	replay(t, nil, func(t *testing.T, s *stack) {
		first, second := infohash(1), infohash(2)
		s.submit(first, showName, tvCategory)
		s.submit(second, showName, tvCategory)
		s.await("both grabs complete", time.Minute, s.completes(first, second))

		a, b := s.grabOf(first).State, s.grabOf(second).State
		dirA, dirB := s.grabDir(tvCategory, a.ID), s.grabDir(tvCategory, b.ID)
		if a.Admission.DownloadDir != dirA || b.Admission.DownloadDir != dirB || dirA == dirB {
			t.Fatalf("the grabs share or miss their directories: %q and %q", a.Admission.DownloadDir,
				b.Admission.DownloadDir)
		}
		kept := files(t, dirB)
		if len(kept) == 0 {
			t.Fatalf("grab B wrote nothing below %s", dirB)
		}
		targets := links(t, dirB, kept)

		s.remove(first)
		s.await("grab A is gone", time.Minute, func() bool {
			_, found := s.grab(a.ID)
			return !found
		})

		assertOtherGrabUntouched(t, s, first, second, dirA, dirB, b.ID, kept, targets)
	})
}

func assertOtherGrabUntouched(
	t *testing.T, s *stack, first, second, dirA, dirB, bID string, kept, targets []string,
) {
	t.Helper()
	if _, err := os.Lstat(dirA); !os.IsNotExist(err) {
		t.Errorf("grab A's directory survived its delete: %v", err)
	}
	if after := files(t, dirB); !slices.Equal(after, kept) {
		t.Errorf("grab B's files changed from %q to %q", kept, after)
	}
	if after := links(t, dirB, kept); !slices.Equal(after, targets) {
		t.Errorf("grab B's symlinks changed from %q to %q", targets, after)
	}
	if held, found := s.grab(bID); !found || held.State.Phase != grab.PhaseComplete {
		t.Errorf("grab B = %+v (found %t), want it complete", held.State, found)
	}
	if item, found := s.item(second); !found || item.Bad || len(item.Files) == 0 {
		t.Errorf("grab B's library item = %+v (found %t), want it whole", item, found)
	}
	if _, listed := s.listing(second); !listed {
		t.Error("qBittorrent no longer lists grab B")
	}
	if _, listed := s.listing(first); listed {
		t.Error("qBittorrent still lists the deleted grab A")
	}
	if live := s.rd.idsOf(second); len(live) != 1 || !s.rd.live(live[0]) {
		t.Errorf("grab B's Real-Debrid torrent %q is gone", live)
	}
}

// links reads the symlink target of every named file below dir.
func links(tb testing.TB, dir string, names []string) []string {
	tb.Helper()
	out := make([]string, 0, len(names))
	for _, name := range names {
		target, err := os.Readlink(filepath.Join(dir, name))
		if err != nil {
			tb.Fatalf("%s is not a symlink: %v", name, err)
		}
		out = append(out, target)
	}
	return out
}

func TestAnUncachedGrabKeepsItsAdmissionWhenTheProfileTurnsUncachedOff(t *testing.T) {
	t.Parallel()
	replay(t, nil, func(t *testing.T, s *stack) {
		hash := infohash(1)
		s.rd.script(hash, release{uncached: 12})
		s.submit(hash, showName, tvCategory)
		s.await("Real-Debrid is downloading the release", time.Minute, func() bool {
			return s.phaseOf(hash) == grab.PhaseProvider
		})

		s.profiles = defaultProfiles(t, false)
		s.restart()
		pass(time.Minute)
		if phase := s.phaseOf(hash); phase != grab.PhaseProvider {
			t.Errorf("the grab is %s a minute after the profile turned uncached off", phase)
		}
		s.restart()

		s.await("the grab completes", recovery, s.completes(hash))
		held := s.grabOf(hash).State
		if !held.Admission.DownloadUncached {
			t.Errorf("the stored admission lost download_uncached: %+v", held.Admission)
		}
		if item, found := s.item(hash); !found || len(item.Files) == 0 {
			t.Errorf("the library item = %+v (found %t), want it published", item, found)
		}
		if row, listed := s.listing(hash); !listed || row.State == "error" {
			t.Errorf("qBittorrent lists %+v (listed %t), want it complete", row, listed)
		}
		s.steady(hash)
	})
}

func TestAnUnnamedPlacementIsNeverStored(t *testing.T) {
	t.Parallel()
	replay(t, nil, func(t *testing.T, s *stack) {
		hash := infohash(1)
		s.rd.nameNext("", "0")
		s.submit(hash, showName, tvCategory)
		synctest.Wait()

		queued := s.grabOf(hash).State
		if queued.Phase != grab.PhaseQueued {
			t.Fatalf("after an unnamed add the grab is %s, want queued", queued.Phase)
		}
		_, err := s.store.AttachPlacement(t.Context(), store.AttachPlacementParams{
			From: queued, Provider: rdName, AccountID: rdAccount, ProviderTorrentID: "0",
			AddedAt: time.Now(), At: time.Now(),
		})
		if err == nil || !strings.Contains(err.Error(), "CHECK constraint failed") {
			t.Errorf("the store attached the placement %q: %v", "0", err)
		}

		s.await("the grab completes", recovery, s.completes(hash))
		held := s.grabOf(hash)
		for _, placement := range held.Placements {
			if !provider.Named(placement.Ref.ProviderTorrentID()) {
				t.Errorf("the grab holds the unnamed placement %+v", placement)
			}
		}
		if adds := s.rd.requests(routeAdd); adds != 3 {
			t.Errorf("Real-Debrid saw %d adds, want two unnamed ones and one named one", adds)
		}
		for _, intent := range s.intents() {
			if target := intent.Intent.Placement; target.Named() && !provider.Named(target.ProviderTorrentID()) {
				t.Errorf("the outbox holds an intent for an unnamed placement: %+v", intent)
			}
		}
		if failed := s.moves.visited(held.State.ID, grab.PhaseFailed); failed {
			t.Error("the grab failed over an unnamed add")
		}
		s.noDeletes()
		s.noBlocklists()
	})
}
