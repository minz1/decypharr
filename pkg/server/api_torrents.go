package server

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/api/qbit"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/library"
	"github.com/sirrobot01/decypharr/pkg/service"
)

const reasonUserDelete = "deleted in the web UI"

type torrentView struct {
	ID               string       `json:"id"`
	InfoHash         string       `json:"info_hash"`
	Name             string       `json:"name"`
	OriginalFilename string       `json:"original_filename"`
	Size             int64        `json:"size"`
	Progress         float64      `json:"progress"`
	Category         string       `json:"category"`
	Protocol         string       `json:"protocol"`
	ActiveProvider   string       `json:"active_provider"`
	State            string       `json:"state"`
	Phase            string       `json:"phase"`
	Label            string       `json:"label"`
	Bad              bool         `json:"bad"`
	ContentPath      string       `json:"content_path"`
	AddedOn          time.Time    `json:"added_on"`
	PhaseSince       time.Time    `json:"phase_since"`
	StalledSince     time.Time    `json:"stalled_since,omitzero"`
	FailureReason    string       `json:"failure_reason,omitempty"`
	ArrFail          *arrFailView `json:"arr_fail,omitempty"`
}

type arrFailView struct {
	Arr       string            `json:"arr"`
	State     store.IntentState `json:"state"`
	Attempts  int               `json:"attempts"`
	LastError string            `json:"last_error,omitempty"`
	NextRetry time.Time         `json:"next_retry,omitzero"`
}

func phaseLabel(phase grab.Phase) string {
	switch phase {
	case grab.PhaseQueued:
		return "Queued"
	case grab.PhaseThrottled:
		return "Waiting"
	case grab.PhaseSubmitting:
		return "Submitting"
	case grab.PhaseProvider:
		return "Downloading"
	case grab.PhaseAwaitingLinks:
		return "Waiting for links"
	case grab.PhaseActing:
		return "Linking"
	case grab.PhaseComplete:
		return "Completed"
	case grab.PhaseFailed:
		return "Failed"
	case grab.PhaseDeleting:
		return "Deleting"
	case grab.PhaseInvalid:
	}
	return "Unknown"
}

func newTorrentView(snapshot store.GrabSnapshot, held *library.Entry, told map[string]store.OutboxIntent) torrentView {
	st := snapshot.State
	view := torrentView{
		ID:               st.ID,
		InfoHash:         st.LookupKey,
		Name:             st.ReleaseName,
		OriginalFilename: st.ReleaseName,
		Size:             api.Size(snapshot),
		Progress:         api.Progress(st.Phase, st.Progress),
		Category:         st.Admission.Category,
		Protocol:         string(st.Protocol),
		ActiveProvider:   st.Active.Provider(),
		State:            qbit.StateName(st),
		Phase:            st.Phase.String(),
		Label:            phaseLabel(st.Phase),
		ContentPath:      st.Admission.DownloadDir,
		AddedOn:          st.CreatedAt,
		PhaseSince:       st.PhaseSince,
		StalledSince:     st.StalledSince,
		FailureReason:    st.FailureReason,
	}
	if held != nil {
		view.Bad = held.Bad
	}
	if owed, found := told[st.ID]; found && st.Phase == grab.PhaseFailed && owed.Intent.FailureSeq == st.FailureSeq {
		view.ArrFail = &arrFailView{
			Arr: owed.Intent.Arr, State: owed.State, Attempts: owed.Attempts, LastError: owed.LastError,
		}
		if owed.State == store.IntentPending {
			view.ArrFail.NextRetry = owed.NextAttemptAt
		}
	}
	return view
}

func (s *Server) torrentViews(ctx context.Context) ([]torrentView, error) {
	grabs, err := s.service.Runtime.Grabs(ctx, store.GrabFilter{})
	if err != nil {
		return nil, err
	}
	owed, err := s.service.Runtime.OutboxIntents(ctx, store.OutboxFilter{Kinds: []grab.IntentKind{grab.IntentArrFail}})
	if err != nil {
		return nil, err
	}
	told := make(map[string]store.OutboxIntent, len(owed))
	for _, intent := range owed {
		told[intent.Intent.GrabID] = intent
	}
	views := make([]torrentView, 0, len(grabs))
	for _, snapshot := range grabs {
		held, _ := s.service.Library.Entry(snapshot.State.LookupKey)
		views = append(views, newTorrentView(snapshot, held, told))
	}
	return views, nil
}

func (s *Server) handleGetTorrents(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	page, limit := pageParams(query, defaultQueuePageLimit)
	search := strings.ToLower(strings.TrimSpace(query.Get("search")))
	category := strings.TrimSpace(query.Get("category"))
	phase := strings.TrimSpace(query.Get("state"))
	views, err := s.torrentViews(r.Context())
	if err != nil {
		s.logger.Error().Err(err).Msg("Failed to list the queue")
		http.Error(w, "Failed to list the queue", http.StatusInternalServerError)
		return
	}
	categories := map[string]struct{}{}
	for _, view := range views {
		categories[view.Category] = struct{}{}
	}
	wanted := slices.DeleteFunc(views, func(view torrentView) bool {
		return search != "" && !strings.Contains(strings.ToLower(view.Name+" "+view.InfoHash), search) ||
			category != "" && view.Category != category || phase != "" && view.Phase != phase
	})
	sortTorrents(wanted, strings.TrimSpace(query.Get("sort_by")), strings.TrimSpace(query.Get("sort_order")))
	shown, totalPages := paginate(wanted, page, limit)
	utils.JSONResponse(w, map[string]any{
		"torrents":    shown,
		"total":       len(wanted),
		"page":        page,
		"limit":       limit,
		"total_pages": totalPages,
		"has_prev":    page > 1,
		"has_next":    page < totalPages,
		"categories":  slices.Sorted(maps.Keys(categories)),
	}, http.StatusOK)
}

func sortTorrents(views []torrentView, sortBy, sortOrder string) {
	compare := func(a, b torrentView) int {
		switch sortBy {
		case sortByName:
			return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
		case sortBySize:
			return cmp.Compare(a.Size, b.Size)
		case "progress":
			return cmp.Compare(a.Progress, b.Progress)
		case "category":
			return strings.Compare(strings.ToLower(a.Category), strings.ToLower(b.Category))
		case "state":
			return strings.Compare(a.Phase, b.Phase)
		default:
			return a.AddedOn.Compare(b.AddedOn)
		}
	}
	slices.SortStableFunc(views, func(a, b torrentView) int {
		order := cmp.Or(compare(a, b), strings.Compare(a.ID, b.ID))
		if cmp.Or(sortOrder, sortDesc) == sortDesc {
			return -order
		}
		return order
	})
}

func (s *Server) handleDeleteTorrent(w http.ResponseWriter, r *http.Request) {
	s.deleteTorrents(w, r, []string{chi.URLParam(r, "id")})
}

func (s *Server) handleDeleteTorrents(w http.ResponseWriter, r *http.Request) {
	ids := strings.FieldsFunc(r.URL.Query().Get("ids"), func(c rune) bool { return c == ',' })
	if len(ids) == 0 {
		http.Error(w, "No ids provided", http.StatusBadRequest)
		return
	}
	s.deleteTorrents(w, r, ids)
}

func (s *Server) deleteTorrents(w http.ResponseWriter, r *http.Request, ids []string) {
	withItem := boolOr(queryBool(r.URL.Query(), "removeFromLibrary"), false)
	var errs []error
	for _, id := range ids {
		errs = append(errs, s.service.DeleteGrab(r.Context(), id, withItem, reasonUserDelete))
	}
	if err := errors.Join(errs...); err != nil {
		s.logger.Error().Err(err).Strs("ids", ids).Msg("Failed to delete from the queue")
		http.Error(w, "Failed to delete from the queue: "+err.Error(), deleteStatus(err))
		return
	}
	w.WriteHeader(http.StatusOK)
}

func deleteStatus(err error) int {
	switch {
	case errors.Is(err, service.ErrNoGrab), errors.Is(err, service.ErrNoItem), errors.Is(err, runtime.ErrNoLibraryItem):
		return http.StatusNotFound
	case errors.Is(err, runtime.ErrItemInUse):
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}
