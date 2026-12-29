package runtime_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/usenet"
	"github.com/sirrobot01/decypharr/internal/task"
)

func TestAStopEndsARunNobodyCancelled(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		built, err := runtime.New(h.config)
		if err != nil {
			t.Fatal(err)
		}
		ended := make(chan error, 1)
		var running sync.WaitGroup
		defer running.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		running.Go(func() { ended <- built.Run(ctx) })
		settle()
		if err = built.Stop(t.Context()); err != nil {
			t.Error(err)
		}
		settle()
		select {
		case err = <-ended:
			if err != nil {
				t.Errorf("Run = %v", err)
			}
		default:
			t.Error("Run is still waiting for its context")
		}
	})
}

func TestAStopDuringAStartWaitsForItAndEndsIt(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		var (
			built    *runtime.Runtime
			stopping sync.WaitGroup
			once     sync.Once
			armed    bool
			stopped  error
			returned bool
		)
		h.config.Now = func() time.Time {
			if armed {
				once.Do(func() {
					stopping.Go(func() { stopped, returned = built.Stop(t.Context()), true })
					synctest.Wait()
					if returned {
						t.Error("Stop returned while the runtime was starting")
					}
				})
			}
			return time.Now()
		}
		var err error
		if built, err = runtime.New(h.config); err != nil {
			t.Fatal(err)
		}
		armed = true
		if err = built.Start(t.Context()); err == nil {
			t.Error("a runtime that was stopped reports that it started")
		}
		stopping.Wait()
		if stopped != nil {
			t.Errorf("Stop = %v", stopped)
		}
		if err = built.Start(t.Context()); err == nil {
			t.Error("a stopped runtime started again")
		}
	})
}

func TestARuntimeRefusesALinkedDownloadRoot(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		elsewhere := filepath.Join(h.dir, "elsewhere")
		if err := os.Mkdir(elsewhere, 0o770); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(elsewhere, h.downloads); err != nil {
			t.Fatal(err)
		}
		built, err := runtime.New(h.config)
		if err != nil {
			t.Fatal(err)
		}
		if err = built.Start(t.Context()); err == nil {
			t.Error("started on a download root that cleanup refuses")
		}
	})
}

func TestAStuckReleaseIsGivenUpAtItsDeadline(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.config.Timing.Deadlines.Preparing = time.Minute
		h.config.Limits.UsenetRuns, h.config.Limits.UsenetAttempts = 1, 2
	}, func(t *testing.T, h *harness) {
		stuck, waiting := h.site.post(
			"Show.S01E02.mkv",
			video(partSize),
		), h.site.post(
			"Show.S01E03.mkv",
			video(partSize),
		)
		h.site.source.set(func() { h.site.source.hang = true })
		id := h.add(nzbOf(stuck))
		after(50 * time.Second)
		h.expect(id, grab.PhaseSubmitting)
		next := h.add(nzbOf(waiting))
		after(8 * time.Second)
		h.expect(next, grab.PhaseQueued)
		h.site.source.set(func() { h.site.source.hang = false })
		after(3 * time.Second)
		h.expect(next, grab.PhaseComplete)
		h.site.source.set(func() { h.site.source.hang = true })
		after(3 * time.Minute)
		if st := h.grab(id).State; st.Phase != grab.PhaseFailed && st.Phase != grab.PhaseComplete ||
			st.FailureVerdict.Kind() != outcome.VerdictNone {
			t.Errorf("the grab is %s with the verdict %s", st.Phase, st.FailureVerdict)
		}
	})
}

type sulkingPipeline struct {
	runs int
}

func (p *sulkingPipeline) Run(ctx context.Context, _ usenet.Request) usenet.PipelineResult {
	p.runs++
	<-ctx.Done()
	return usenet.PipelineResult{FailureReason: "the release is no good"}
}

type deafPipeline struct {
	entered chan struct{}
	release chan struct{}
}

func (p *deafPipeline) Run(context.Context, usenet.Request) usenet.PipelineResult {
	close(p.entered)
	<-p.release
	return usenet.PipelineResult{}
}

func TestWaitReturnsOnlyOnceEveryActorHas(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		deaf := &deafPipeline{entered: make(chan struct{}), release: make(chan struct{})}
		h.config.Usenet, h.config.Timing.StopTimeout = deaf, time.Second
		built, err := runtime.New(h.config)
		if err != nil {
			t.Fatal(err)
		}
		h.runtime = built
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ended := make(chan error, 1)
		var running sync.WaitGroup
		defer running.Wait()
		running.Go(func() { ended <- built.Run(ctx) })
		settle()
		h.add(nzbOf(h.site.post("Show.S01E02.mkv", video(partSize))))
		<-deaf.entered
		cancel()
		after(time.Minute)
		select {
		case err = <-ended:
			t.Errorf("Run returned %v while an actor was still running", err)
		default:
		}
		close(deaf.release)
		if err = <-ended; !errors.Is(err, task.ErrStopTimeout) {
			t.Errorf("Run = %v, want ErrStopTimeout", err)
		}
	})
}

func TestAJudgementAfterTheDeadlineIsNotBelieved(t *testing.T) {
	t.Parallel()
	pipeline := &sulkingPipeline{}
	simulate(t, func(h *harness) {
		h.config.Timing.Deadlines.Preparing, h.config.Limits.UsenetAttempts = time.Minute, 2
		h.config.Usenet = pipeline
	}, func(t *testing.T, h *harness) {
		id := h.add(nzbOf(h.site.post("Show.S01E02.mkv", video(partSize))))
		after(90 * time.Second)
		h.expect(id, grab.PhaseSubmitting)
		if pipeline.runs != 2 {
			t.Errorf("read %d times", pipeline.runs)
		}
	})
}

func TestAReleaseThatNeverAnswersFailsPlainly(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.config.Timing.Deadlines.Preparing, h.config.Limits.UsenetAttempts = time.Minute, 2
	}, func(t *testing.T, h *harness) {
		document := h.site.post("Show.S01E02.mkv", video(partSize))
		h.site.source.set(func() { h.site.source.hang = true })
		id := h.add(nzbOf(document))
		after(5 * time.Minute)
		if st := h.expect(id, grab.PhaseFailed).State; st.FailureVerdict.Kind() != outcome.VerdictNone {
			t.Errorf("the verdict is %s", st.FailureVerdict)
		}
		if failed, _ := h.arr.counts(); failed != 0 {
			t.Errorf("the arr was told of %d failures", failed)
		}
	})
}
