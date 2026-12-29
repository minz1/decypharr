package runtime_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

func TestRemovingAnItemDeletesItsPlacementsAndTellsTheListeners(t *testing.T) {
	t.Parallel()
	simulate(t, nil, func(t *testing.T, h *harness) {
		h.library(hash)
		h.library(otherHash)
		news, cancel := h.runtime.SubscribeLibraryChanges()
		defer cancel()
		if err := h.runtime.RemoveLibraryItem(t.Context(), hash, "deleted in the browser"); err != nil {
			t.Fatal(err)
		}
		if change := <-news; !slices.Equal(change.Removed, []string{hash}) {
			t.Errorf("announced %+v", change)
		}
		after(time.Second)
		h.noItem(hash)
		h.item(otherHash)
		if got := h.rd.deletes(); !slices.Equal(got, []string{"R1"}) {
			t.Errorf("deleted %q", got)
		}
		if err := h.runtime.RemoveLibraryItem(t.Context(), hash, "again"); !errors.Is(err, runtime.ErrNoLibraryItem) {
			t.Errorf("removing it again reported %v", err)
		}
	})
}

func TestAnItemAGrabStillNeedsIsNotRemoved(t *testing.T) {
	t.Parallel()
	simulate(t, nil, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		after(time.Second)
		h.expect(id, grab.PhaseComplete)
		file := h.item(hash).Files[0].ID
		if err := h.runtime.RemoveLibraryItem(t.Context(), hash, "early"); !errors.Is(err, runtime.ErrItemInUse) {
			t.Errorf("removing the item reported %v", err)
		}
		if err := h.runtime.RemoveLibraryFile(t.Context(), hash, file, "early"); !errors.Is(err, runtime.ErrItemInUse) {
			t.Errorf("removing a file reported %v", err)
		}
		h.item(hash)
	})
}

func TestAnItemIsRemovedTogetherWithItsGrabs(t *testing.T) {
	t.Parallel()
	simulate(t, nil, func(t *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		after(time.Second)
		h.expect(id, grab.PhaseComplete)
		if err := h.runtime.RemoveItemWithGrabs(t.Context(), hash, "deleted in the browser"); err != nil {
			t.Fatal(err)
		}
		after(time.Minute)
		h.noItem(hash)
		if left, err := h.runtime.Grabs(t.Context(), store.GrabFilter{}); err != nil || len(left) != 0 {
			t.Errorf("the grabs left are %+v, %v", left, err)
		}
		if got := slices.Compact(h.rd.deletes()); !slices.Equal(got, []string{"R1"}) {
			t.Errorf("deleted %q", got)
		}
		if err := h.runtime.RemoveItemWithGrabs(t.Context(), hash, "again"); !errors.Is(err, runtime.ErrNoLibraryItem) {
			t.Errorf("removing it again reported %v", err)
		}
	})
}

func TestRemovingTheLastFileRemovesTheItem(t *testing.T) {
	t.Parallel()
	simulate(t, nil, func(t *testing.T, h *harness) {
		files := h.library(hash).Files
		news, cancel := h.runtime.SubscribeLibraryChanges()
		defer cancel()
		if err := h.runtime.RemoveLibraryFile(t.Context(), hash, files[0].ID, "unwanted"); err != nil {
			t.Fatal(err)
		}
		if change := <-news; !slices.Equal(change.Changed, []string{hash}) {
			t.Errorf("announced %+v", change)
		}
		if left := h.item(hash).Files; !left[0].Deleted || left[1].Deleted {
			t.Errorf("the item holds %+v", left)
		}
		var missing *store.NotFoundError
		if err := h.runtime.RemoveLibraryFile(t.Context(), hash, files[0].ID, "again"); !errors.As(err, &missing) {
			t.Errorf("removing it again reported %v", err)
		}
		if err := h.runtime.RemoveLibraryFile(t.Context(), hash, files[1].ID, "unwanted"); err != nil {
			t.Fatal(err)
		}
		after(time.Second)
		h.noItem(hash)
		if got := h.rd.deletes(); !slices.Equal(got, []string{"R1"}) {
			t.Errorf("deleted %q", got)
		}
	})
}

func TestTheObserverSeesEveryPhase(t *testing.T) {
	t.Parallel()
	moves := make(chan string, 16)
	simulate(t, func(h *harness) {
		h.config.OnMove = func(from, to grab.State) { moves <- from.Phase.String() + ">" + to.Phase.String() }
	}, func(_ *testing.T, h *harness) {
		id := h.add(torrentOf(hash))
		after(time.Second)
		h.expect(id, grab.PhaseComplete)
	})
	close(moves)
	last := ""
	for move := range moves {
		last = move
	}
	if last != "acting>complete" {
		t.Errorf("the last move was %q", last)
	}
}

func TestProviderFilesAreMatchedToTheirLibraryFiles(t *testing.T) {
	t.Parallel()
	held := []store.LibraryFileSnapshot{
		{
			ID:        "a",
			Name:      "Show.S01E01.mkv",
			RelPath:   "Season 1/Show.S01E01.mkv",
			SizeBytes: 11,
		},
		{ID: "b", Name: "Renamed.srt", RelPath: "Renamed.srt", SizeBytes: 5},
	}
	matched, err := runtime.MatchFiles(filesJSON(t, releaseFiles()), held)
	if err != nil || len(matched) != 1 || matched["a"].Link != "one" {
		t.Errorf("matched %+v, %v", matched, err)
	}
	if _, err = runtime.MatchFiles("{", held); err == nil {
		t.Error("a broken file list was accepted")
	}
}
