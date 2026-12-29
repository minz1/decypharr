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
	source store.SightingSource
	report runtime.RepairReport
	err    error
}

func TestARepairRunIsAnnouncedAndCanBeStopped(t *testing.T) {
	t.Parallel()
	for name, cancelled := range map[string]bool{"finishes": false, "stopped": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var started []string
			var ended []repairEnd
			simulate(t, func(h *harness) {
				everyProvider(h)
				h.config.OnRepairStart = func(_ store.SightingSource, runID string, stop context.CancelFunc) {
					started = append(started, runID)
					if cancelled {
						stop()
					}
				}
				h.config.OnRepair = func(source store.SightingSource, report runtime.RepairReport, err error) {
					ended = append(ended, repairEnd{source: source, report: report, err: err})
				}
			}, func(t *testing.T, h *harness) {
				h.library(hash)
				_, err := h.runtime.RepairAs(t.Context(), "run", store.SightingManual)
				if errors.Is(err, context.Canceled) != cancelled {
					t.Errorf("the run ended with %v", err)
				}
			})
			if !slices.Equal(started, []string{"run"}) || len(ended) != 1 {
				t.Fatalf("started %q, ended %+v", started, ended)
			}
			end := ended[0]
			if end.source != store.SightingManual || end.report.RunID != "run" ||
				errors.Is(end.err, context.Canceled) != cancelled {
				t.Errorf("announced %+v", end)
			}
		})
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
