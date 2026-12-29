package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/pkg/library"
	"github.com/sirrobot01/decypharr/pkg/notifications"
)

const (
	inspectionRest = 10 * time.Minute

	statusSuccess = "success"
	statusWarning = "warning"
	statusError   = "error"
)

type inspections struct {
	mu   *sync.Mutex
	seen map[string]time.Time
}

func newInspections() inspections {
	return inspections{mu: &sync.Mutex{}, seen: map[string]time.Time{}}
}

func (i inspections) due(itemID string, now time.Time) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	for id, at := range i.seen {
		if now.Sub(at) >= inspectionRest {
			delete(i.seen, id)
		}
	}
	if _, resting := i.seen[itemID]; resting {
		return false
	}
	i.seen[itemID] = now
	return true
}

func (s *Service) inspect(itemID string) {
	if !s.booted.Repair.Enabled || !s.inspections.due(itemID, time.Now()) {
		return
	}
	s.behind("check a broken stream", func(ctx context.Context) error {
		_, err := s.Runtime.Repair(ctx, store.SightingStream, itemID)
		return err
	})
}

func (s *Service) openForExport(ctx context.Context, entry *library.Entry, filename string) (io.ReadCloser, error) {
	return s.Library.OpenStreamUntracked(ctx, entry, filename, 0)
}

func (s *Service) grabMoved(from, to grab.State) {
	if from.Phase == to.Phase {
		return
	}
	event := notifications.Event{Release: &notifications.Release{
		Hash: to.LookupKey, Name: to.ReleaseName, Category: to.Admission.Category, Provider: to.Active.Provider(),
		ContentPath: to.Admission.DownloadDir,
	}}
	switch to.Phase {
	case grab.PhaseComplete:
		event.Type, event.Status = config.EventDownloadComplete, statusSuccess
		event.Message = fmt.Sprintf("%s (%s) is complete", to.ReleaseName, to.Admission.Category)
	case grab.PhaseFailed:
		event.Type, event.Status = config.EventDownloadFailed, statusError
		event.Message = fmt.Sprintf("%s (%s) failed: %s", to.ReleaseName, to.Admission.Category, to.FailureReason)
	case grab.PhaseInvalid, grab.PhaseQueued, grab.PhaseThrottled, grab.PhaseSubmitting, grab.PhaseProvider,
		grab.PhaseAwaitingLinks, grab.PhaseActing, grab.PhaseDeleting:
		return
	}
	s.Notifications.Notify(event)
}

func (s *Service) repaired(source store.SightingSource, report runtime.RepairReport, err error) {
	s.repairs.finish(source, report, err, time.Now())
	if errors.Is(err, context.Canceled) {
		return
	}
	for _, bucket := range report.Tripped {
		s.Notifications.Notify(notifications.Event{
			Type: config.EventRepairBreaker, Status: statusWarning,
			Message: fmt.Sprintf("Too many items of %s broke at once. Nothing is replaced until that passes.", bucket),
		})
	}
	if err != nil {
		s.Notifications.Notify(notifications.Event{
			Type: config.EventRepairFailed, Status: statusError, Message: "The repair run had errors", Error: err,
		})
		return
	}
	found := len(report.Broken) + len(report.Switched) + len(report.Recovered)
	if found == 0 {
		return
	}
	s.Notifications.Notify(notifications.Event{
		Type: config.EventRepairComplete, Status: statusSuccess,
		Message: fmt.Sprintf("%d broken, %d switched to another provider, %d recovered",
			len(report.Broken), len(report.Switched), len(report.Recovered)),
	})
}
