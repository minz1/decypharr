package runtime_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/core/usenet"
)

func nzbOf(source []byte) api.AddRequest {
	return api.AddRequest{
		Protocol: grab.ProtocolNZB, Category: "tv", ReleaseName: "Show.S01E02", Source: source, Password: "secret",
	}
}

type watchedPipeline struct {
	runtime.UsenetPipeline

	before func(request usenet.Request)
	after  func(request usenet.Request, result usenet.PipelineResult) usenet.PipelineResult
}

func (w *watchedPipeline) Run(ctx context.Context, request usenet.Request) usenet.PipelineResult {
	if w.before != nil {
		w.before(request)
	}
	result := w.UsenetPipeline.Run(ctx, request)
	if w.after != nil {
		return w.after(request, result)
	}
	return result
}

func TestAGoodReleaseIsStoredThenPublished(t *testing.T) {
	t.Parallel()
	var seen []usenet.Request
	simulate(t, func(h *harness) {
		h.config.Usenet = &watchedPipeline{
			UsenetPipeline: h.config.Usenet,
			after: func(request usenet.Request, result usenet.PipelineResult) usenet.PipelineResult {
				seen = append(seen, request)
				written, err := h.manifests.Exists(result.NZBMetaID)
				if held := h.grab(request.ID).State; err != nil || !written || held.Phase != grab.PhaseSubmitting {
					t.Errorf("the manifest exists: %v, %v, while the grab is %s", written, err, held.Phase)
				}
				return result
			},
		}
	}, func(t *testing.T, h *harness) {
		id := h.add(nzbOf(h.site.post("Show.S01E02.mkv", video(2*partSize))))
		after(time.Second)
		held := h.expect(id, grab.PhaseComplete)
		if held.State.NZBMetaID == "" || len(seen) != 1 || seen[0].Password != "secret" ||
			len(seen[0].Rules.Allowed) == 0 {
			t.Errorf("the manifest is %q, the pipeline saw %+v", held.State.NZBMetaID, seen)
		}
		item := h.item(id)
		if item.NZBMetaID != held.State.NZBMetaID || len(item.Files) != 1 || item.Files[0].SizeBytes != 2*partSize {
			t.Errorf("published %+v", item)
		}
		target, err := os.Readlink(filepath.Join(held.State.Admission.DownloadDir, item.Files[0].RelPath))
		if err != nil || target != filepath.Join(item.MountPath, item.Files[0].Name) {
			t.Errorf("linked to %q, %v", target, err)
		}
	})
}

func TestADeadReleaseIsBlocklisted(t *testing.T) {
	t.Parallel()
	simulate(t, nil, func(t *testing.T, h *harness) {
		document := h.site.post("Show.S01E02.mkv", video(2*partSize))
		h.site.source.set(func() { clear(h.site.source.articles) })
		id := h.add(nzbOf(document))
		after(5 * time.Second)
		if st := h.expect(id, grab.PhaseFailed).State; st.FailureVerdict.Kind() != outcome.VerdictArticlesMissing {
			t.Errorf("the verdict is %s: %s", st.FailureVerdict, st.FailureReason)
		}
		h.wantIntents(store.OutboxFilter{}, "arr_fail done")
		h.noItem(id)
	})
}

func TestAReleaseTheServersCannotJudgeFailsPlainly(t *testing.T) {
	t.Parallel()
	simulate(t, nil, func(t *testing.T, h *harness) {
		document := h.site.post("Show.S01E02.mkv", video(2*partSize))
		h.site.source.set(func() { h.site.source.broken = true })
		id := h.add(nzbOf(document))
		after(12 * time.Second)
		h.expect(id, grab.PhaseQueued)
		h.wantIntents(store.OutboxFilter{})
		after(5 * time.Minute)
		if st := h.expect(id, grab.PhaseFailed).State; st.FailureVerdict.Kind() != outcome.VerdictNone {
			t.Errorf("the verdict is %s", st.FailureVerdict)
		}
		h.wantIntents(store.OutboxFilter{}, "arr_fail cancelled")
		if failed, _ := h.arr.counts(); failed != 0 {
			t.Errorf("the arr was told of %d failures", failed)
		}
	})
}

func TestAnUnreadableReleaseFailsPlainly(t *testing.T) {
	t.Parallel()
	simulate(t, nil, func(t *testing.T, h *harness) {
		id := h.add(nzbOf([]byte("not an nzb")))
		after(2 * time.Second)
		if st := h.expect(id, grab.PhaseFailed).State; st.FailureVerdict.Kind() != outcome.VerdictNone {
			t.Errorf("the verdict is %s", st.FailureVerdict)
		}
	})
}

func TestAReadyReleaseWithoutAManifestIsNotCommitted(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.config.Usenet = &watchedPipeline{
			UsenetPipeline: h.config.Usenet,
			after: func(_ usenet.Request, result usenet.PipelineResult) usenet.PipelineResult {
				if err := h.manifests.Delete(result.NZBMetaID); err != nil {
					t.Error(err)
				}
				return result
			},
		}
	}, func(t *testing.T, h *harness) {
		id := h.add(nzbOf(h.site.post("Show.S01E02.mkv", video(partSize))))
		after(2 * time.Second)
		if st := h.grab(id).State; st.NZBMetaID != "" || st.Phase != grab.PhaseQueued {
			t.Errorf("the grab is %s with the manifest %q", st.Phase, st.NZBMetaID)
		}
	})
}

func TestDeletingAReleaseStopsReadingIt(t *testing.T) {
	t.Parallel()
	simulate(
		t,
		func(h *harness) { h.config.Timing.Deadlines.Preparing = 24 * time.Hour },
		func(t *testing.T, h *harness) {
			document := h.site.post("Show.S01E02.mkv", video(partSize))
			h.site.source.set(func() { h.site.source.hang = true })
			id := h.add(nzbOf(document))
			after(time.Hour)
			h.expect(id, grab.PhaseSubmitting)
			h.remove(id, true)
			after(5 * time.Second)
			if !h.gone(id) {
				t.Errorf("the grab is still %s\n%s", h.grab(id).State.Phase, h.logs)
			}
		},
	)
}

func TestAnNZBIsDownloadedByTheUsenetDownloader(t *testing.T) {
	t.Parallel()
	simulate(t, nil, func(t *testing.T, h *harness) {
		request := nzbOf(h.site.post("Show.S01E02.mkv", video(partSize)))
		request.DownloadAction = profile.ActionDownload
		id := h.add(request)
		after(2 * time.Second)
		held := h.expect(id, grab.PhaseComplete)
		asked := h.articles.requests()
		if len(asked) != 1 || asked[0].NZBMetaID != held.State.NZBMetaID || len(h.links.requests()) != 0 {
			t.Fatalf("asked for %+v", asked)
		}
		if got := h.tree(held.State.Admission.DownloadDir); !slices.Equal(got, []string{asked[0].File.RelPath}) {
			t.Errorf("wrote %q", got)
		}
	})
}
