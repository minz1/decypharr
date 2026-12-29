package runtime_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

type repairEnd struct {
	run    runtime.RepairRun
	report runtime.RepairReport
	err    error
}

func announcedRepair(t *testing.T, cancelled bool) (string, []repairEnd) {
	t.Helper()
	var ended []repairEnd
	var id string
	simulate(t, func(h *harness) {
		everyProvider(h)
		h.config.OnRepair = func(run runtime.RepairRun, report runtime.RepairReport, err error) {
			ended = append(ended, repairEnd{run: run, report: report, err: err})
		}
	}, func(t *testing.T, h *harness) {
		h.library(hash)
		reserved, err := h.runtime.ReserveRepair(store.SightingManual)
		if err != nil {
			t.Fatal(err)
		}
		id = reserved.ID()
		if cancelled && !h.runtime.CancelRepair() {
			t.Error("a reserved run cannot be cancelled")
		}
		if _, err = reserved.Run(t.Context()); errors.Is(err, context.Canceled) != cancelled {
			t.Errorf("the run ended with %v", err)
		}
		if h.runtime.CancelRepair() {
			t.Error("an ended run was cancelled")
		}
	})
	return id, ended
}

func TestARepairRunIsAnnouncedAndCanBeStopped(t *testing.T) {
	t.Parallel()
	for name, cancelled := range map[string]bool{"finishes": false, "stopped": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			id, ended := announcedRepair(t, cancelled)
			if len(ended) != 1 {
				t.Fatalf("ended %+v", ended)
			}
			end := ended[0]
			if end.run.Source != store.SightingManual || end.run.ID != id || end.report.RunID != id ||
				errors.Is(end.err, context.Canceled) != cancelled {
				t.Errorf("announced %+v", end)
			}
		})
	}
}

func TestAScheduledRepairNeverTakesOverAManualOne(t *testing.T) {
	t.Parallel()
	var order []store.SightingSource
	simulate(t, func(h *harness) {
		everyProvider(h)
		h.config.OnRepair = func(run runtime.RepairRun, _ runtime.RepairReport, _ error) {
			order = append(order, run.Source)
		}
	}, func(t *testing.T, h *harness) {
		h.library(hash)
		manual, err := h.runtime.ReserveRepair(store.SightingManual)
		if err != nil {
			t.Fatal(err)
		}
		swept := make(chan error, 1)
		go func() {
			_, sweepErr := h.runtime.Repair(t.Context(), store.SightingSweep)
			swept <- sweepErr
		}()
		impatient, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err = h.runtime.Repair(impatient, store.SightingStream); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("a run that gave up waiting ended with %v", err)
		}
		if _, err = h.runtime.ReserveRepair(store.SightingManual); !errors.Is(err, runtime.ErrRepairRunning) {
			t.Errorf("a second manual run = %v, want ErrRepairRunning", err)
		}
		if active, running := h.runtime.ActiveRepair(); !running || active.ID != manual.ID() {
			t.Errorf("the active run is %+v, %t, want the manual one", active, running)
		}
		if _, err = manual.Run(t.Context()); err != nil {
			t.Error(err)
		}
		manual.Release()
		if err = <-swept; err != nil {
			t.Error(err)
		}
		if active, running := h.runtime.ActiveRepair(); running {
			t.Errorf("%+v is still active", active)
		}
	})
	if !slices.Equal(order, []store.SightingSource{store.SightingManual, store.SightingSweep}) {
		t.Errorf("the runs ended in the order %q", order)
	}
}

func TestAPruneRunIsAnnounced(t *testing.T) {
	t.Parallel()
	var marked [][]string
	simulate(t, func(h *harness) {
		h.config.Timing.PruneRetention, h.config.Timing.PruneInterval = 48*time.Hour, 24*365*time.Hour
		h.config.OnPrune = func(report runtime.PruneReport, err error) {
			if err != nil {
				t.Errorf("the prune run ended with %v", err)
			}
			marked = append(marked, report.Marked)
		}
	}, func(_ *testing.T, h *harness) {
		h.library(hash)
		h.references.set(hash, runtime.Unreferenced)
		h.prune()
	})
	if len(marked) == 0 || !slices.Equal(marked[len(marked)-1], []string{hash}) {
		t.Errorf("announced %q", marked)
	}
}

func TestDownloadsShareOneLimit(t *testing.T) {
	t.Parallel()
	var now, most atomic.Int64
	simulate(t, func(h *harness) {
		h.config.Limits.Downloads = 1
		h.links.answer = func(_ context.Context, request runtime.DownloadRequest, into io.Writer) error {
			most.Store(max(most.Load(), now.Add(1)))
			defer now.Add(-1)
			<-time.After(time.Second)
			_, err := into.Write(bytes.Repeat([]byte("x"), int(request.File.SizeBytes)))
			return err
		}
	}, func(_ *testing.T, h *harness) {
		ids := make([]string, 0, 2)
		for _, infoHash := range []string{hash, otherHash} {
			request := torrentOf(infoHash)
			request.DownloadAction = profile.ActionDownload
			ids = append(ids, h.add(request))
		}
		after(time.Minute)
		for _, id := range ids {
			h.expect(id, grab.PhaseComplete)
		}
	})
	if most.Load() != 1 {
		t.Errorf("%d downloads ran at once", most.Load())
	}
}

func TestTheDownloadLimitHoldsBackOnlyFileCopies(t *testing.T) {
	t.Parallel()
	const linked = "cccccccccccccccccccccccccccccccccccccccc"
	var release chan struct{}
	simulate(t, func(h *harness) {
		release = make(chan struct{})
		h.config.Limits.Downloads = 1
		h.links.answer = func(_ context.Context, request runtime.DownloadRequest, into io.Writer) error {
			<-release
			_, err := into.Write(bytes.Repeat([]byte("x"), int(request.File.SizeBytes)))
			return err
		}
	}, func(_ *testing.T, h *harness) {
		copied := make([]string, 0, 2)
		for _, infoHash := range []string{hash, otherHash} {
			request := torrentOf(infoHash)
			request.DownloadAction = profile.ActionDownload
			copied = append(copied, h.add(request))
		}
		symlink := h.add(torrentOf(linked))
		document := h.add(nzbOf(h.site.post("Show.S01E05.mkv", video(partSize))))
		after(5 * time.Second)
		for _, id := range copied {
			h.expect(id, grab.PhaseActing)
		}
		h.expect(symlink, grab.PhaseComplete)
		h.expect(document, grab.PhaseComplete)
		close(release)
		after(time.Minute)
		for _, id := range copied {
			h.expect(id, grab.PhaseComplete)
		}
	})
}

func TestWaitNeedsARunningRuntime(t *testing.T) {
	t.Parallel()
	built, err := runtime.New(newHarness(t).config)
	if err != nil {
		t.Fatal(err)
	}
	if err = built.Wait(t.Context()); err == nil {
		t.Error("waiting for a runtime that never started reported no error")
	}
}
