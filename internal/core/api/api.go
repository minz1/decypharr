package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

type Reader interface {
	GetGrab(ctx context.Context, grabID string) (store.GrabSnapshot, bool, error)
	ListGrabs(ctx context.Context, filter store.GrabFilter) ([]store.GrabSnapshot, error)
	FindGrabsByLookupKey(ctx context.Context, lookupKey string) ([]store.GrabSnapshot, error)
}

type Commander interface {
	Add(ctx context.Context, request AddRequest) (AddResult, error)
	Delete(ctx context.Context, grabID string, options DeleteOptions) error
	Pause(ctx context.Context, grabID string) error
	Resume(ctx context.Context, grabID string) error
	Recheck(ctx context.Context, grabID string) error
	Retry(ctx context.Context, grabID string) (bool, error)
}

type AddRequest struct {
	Protocol         grab.Protocol
	Category         string
	ReleaseName      string
	InfoHash         string
	Magnet           string
	Source           []byte
	Size             int64
	Password         string
	Provider         string
	DownloadAction   profile.DownloadAction
	DownloadUncached *bool
	Manual           bool
}

type AddStatus uint8

const (
	AddInvalid AddStatus = iota
	AddAccepted
	AddRefusedCategory
	AddRefusedDuplicate
	AddRefusedContent
	AddRefusedUnacknowledged
)

type AddResult struct {
	Status AddStatus
	Grab   store.GrabSnapshot
	Detail string
}

type DeleteOptions struct {
	DeleteFiles    bool
	OnlyPhase      grab.Phase
	OnlyFailureSeq int
}

type Payload struct {
	Magnet          string `json:"magnet,omitempty"`
	SourceFile      string `json:"source_file,omitempty"`
	Size            int64  `json:"size,omitempty"`
	ArchivePassword string `json:"archive_password,omitempty"`
	Provider        string `json:"provider,omitempty"`
}

func DecodePayload(snapshot store.GrabSnapshot) Payload {
	var payload Payload
	if err := json.Unmarshal([]byte(snapshot.PayloadJSON), &payload); err != nil {
		return Payload{}
	}
	return payload
}

func Files(snapshot store.GrabSnapshot) []provider.File {
	placement, ok := snapshot.ActivePlacement()
	if !ok {
		return nil
	}
	files, err := provider.DecodeFiles(placement.FilesJSON)
	if err != nil {
		return nil
	}
	return files
}

func Size(snapshot store.GrabSnapshot) int64 {
	var total int64
	for _, file := range Files(snapshot) {
		total += file.Size
	}
	if total > 0 {
		return total
	}
	return DecodePayload(snapshot).Size
}

func Visible(
	ctx context.Context, reader Reader, protocol grab.Protocol, scope []string,
) ([]store.GrabSnapshot, error) {
	phases := slices.DeleteFunc(grab.Phases(), func(p grab.Phase) bool { return p == grab.PhaseDeleting })
	snapshots, err := reader.ListGrabs(ctx, store.GrabFilter{Protocol: protocol, Phases: phases})
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(snapshots, func(s store.GrabSnapshot) bool {
		return !InScope(scope, s.State.Admission.Category)
	}), nil
}

func Progress(phase grab.Phase, reported float64) float64 {
	switch phase {
	case grab.PhaseProvider, grab.PhaseFailed:
		return fraction(reported)
	case grab.PhaseActing:
		if done := fraction(reported); done > 0 {
			return done
		}
		return 1
	case grab.PhaseAwaitingLinks, grab.PhaseComplete:
		return 1
	case grab.PhaseInvalid, grab.PhaseQueued, grab.PhaseThrottled, grab.PhaseSubmitting, grab.PhaseDeleting:
		return 0
	}
	return 0
}

func fraction(value float64) float64 {
	if value > 0 {
		return min(value, 1)
	}
	return 0
}

func Categories(names []string) []string {
	out := slices.DeleteFunc(slices.Clone(names), func(name string) bool { return name == "" || name == "*" })
	slices.SortStableFunc(out, func(a, b string) int {
		return strings.Compare(strings.ToLower(a), strings.ToLower(b))
	})
	return slices.CompactFunc(out, strings.EqualFold)
}

func InScope(scope []string, category string) bool {
	return len(scope) == 0 || slices.ContainsFunc(scope, func(s string) bool { return strings.EqualFold(s, category) })
}

func ScopedCategories(names, scope []string) []string {
	return slices.DeleteFunc(Categories(names), func(name string) bool { return !InScope(scope, name) })
}

func Page[T any](items []T, start, limit int) []T {
	if start < 0 {
		start = max(len(items)+start, 0)
	}
	items = items[min(start, len(items)):]
	if limit > 0 && limit < len(items) {
		items = items[:limit]
	}
	return items
}

func WriteJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if body == nil {
		return
	}
	_ = json.NewEncoder(w).Encode(body)
}
