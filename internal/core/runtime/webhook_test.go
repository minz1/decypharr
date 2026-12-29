package runtime_test

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

func (h *harness) imported() {
	h.tb.Helper()
	handler, err := h.runtime.ImportWebhook("Sonarr", func(*http.Request) bool { return true })
	if err != nil {
		h.tb.Fatal(err)
	}
	body := strings.NewReader(`{"eventType":"Download","downloadId":"` + strings.ToUpper(hash) + `"}`)
	answer := httptest.NewRecorder()
	handler.ServeHTTP(answer, httptest.NewRequestWithContext(h.tb.Context(), http.MethodPost, "/", body))
	if answer.Code != http.StatusOK {
		h.tb.Errorf("the arr got %d", answer.Code)
	}
	settle()
}

func (h *harness) unreferenced(itemID string) {
	h.tb.Helper()
	if _, err := h.store.MarkUnreferenced(h.tb.Context(), itemID, time.Now()); err != nil {
		h.tb.Fatal(err)
	}
}

func TestAnImportReachesTheItemOfAReapedGrab(t *testing.T) {
	t.Parallel()
	simulate(t, pruning, func(t *testing.T, h *harness) {
		h.library(hash)
		h.unreferenced(hash)
		news, cancel := h.runtime.SubscribeLibraryChanges()
		defer cancel()
		h.imported()
		if got := h.ledger(); len(got) != 0 {
			t.Errorf("the import left %q unreferenced", got)
		}
		select {
		case change := <-news:
			if !slices.Equal(change.Changed, []string{hash}) {
				t.Errorf("announced %+v", change)
			}
		default:
			t.Error("the import was not announced")
		}
	})
}

func TestAnImportSaysNothingAboutAnotherCategory(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		pruning(h)
		h.rd.onDelete = func(placement outcome.PlacementContext) outcome.Observation {
			return outcome.TransientError(placement, "status 520")
		}
	}, func(t *testing.T, h *harness) {
		old := h.add(torrentOf(hash))
		settle()
		h.expect(old, grab.PhaseComplete)
		item := h.item(hash)
		published := store.PublishLibraryItemParams{
			ID: item.ID, Protocol: item.Protocol, Name: item.Name, Category: "manual", MountPath: item.MountPath,
			Active: item.Active, PublishedAt: time.Now(), ExpectedUpdatedAt: item.UpdatedAt,
		}
		for _, file := range item.Files {
			published.Files = append(published.Files, store.LibraryFile{
				ID: file.ID, Name: file.Name, RelPath: file.RelPath, SizeBytes: file.SizeBytes,
			})
		}
		for _, placement := range item.Placements {
			published.Placements = append(published.Placements, placement.LibraryPlacement)
		}
		if _, err := h.store.PublishLibraryItem(t.Context(), published); err != nil {
			t.Fatal(err)
		}
		h.unreferenced(hash)
		news, cancel := h.runtime.SubscribeLibraryChanges()
		defer cancel()
		h.imported()
		if got := h.ledger(); !slices.Equal(got, []string{hash}) || len(news) != 0 {
			t.Errorf("an import by another profile left the ledger with %q and announced %d changes", got, len(news))
		}
	})
}

func TestRepeatedImportsDoNotCutTheBackoffShort(t *testing.T) {
	t.Parallel()
	simulate(t, func(h *harness) {
		h.config.Timing.Poll, h.config.Timing.RetryBase, h.config.Timing.RetryMax = time.Hour, time.Hour, time.Hour
		h.rd.onSubmit = acceptedQueued
		h.rd.onPoll = downloading(0.5)
	}, func(t *testing.T, h *harness) {
		h.add(torrentOf(hash))
		settle()
		first := h.rd.polls()
		for range 5 {
			h.imported()
		}
		if got := h.rd.polls() - first; got != 1 {
			t.Errorf("five imports polled the provider %d times, want once", got)
		}
		h.rd.script(func() {
			h.rd.onPoll = func(placement outcome.PlacementContext) provider.PollResult {
				return provider.PollResult{Observation: outcome.TransientError(placement, "status 520")}
			}
		})
		after(time.Hour)
		failing := h.rd.polls()
		for range 5 {
			h.imported()
		}
		if got := h.rd.polls() - failing; got != 0 || failing != first+2 {
			t.Errorf("a failing provider was polled %d times by imports, %d before", got, failing)
		}
	})
}
