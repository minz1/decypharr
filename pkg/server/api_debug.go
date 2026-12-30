package server

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/task/keyed"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/service"
)

const (
	defaultOutboxLimit = 100
	maxOutboxLimit     = 500
)

type debugTask struct {
	Path    string    `json:"path"`
	Started time.Time `json:"started"`
}

// handleDebugTasks lists the tasks the running generation owns, sorted by
// path: what the process is doing and since when. The actors field lists the
// keyed runners with each key's mailbox depth and the age of its oldest
// message. The refused_moves field counts, by state machine, the moves each
// refused (rclone.mount also counts moves dropped under contention): any
// count above zero is worth a look.
func (s *Server) handleDebugTasks(w http.ResponseWriter, _ *http.Request) {
	tasks := []debugTask{}
	if s.tasks != nil {
		for _, info := range s.tasks() {
			tasks = append(tasks, debugTask{Path: info.Path, Started: info.Started})
		}
	}
	actors := []keyed.Info{}
	if s.actors != nil {
		actors = append(actors, s.actors()...)
	}
	refused := map[string]uint64{}
	if s.refusals != nil {
		refused = s.refusals()
	}
	utils.JSONResponse(w, map[string]any{"tasks": tasks, "actors": actors, "refused_moves": refused}, http.StatusOK)
}

type ingestView struct {
	Name     string `json:"name"`
	Hash     string `json:"hash"`
	Size     int64  `json:"size"`
	Provider string `json:"provider"`
}

func (s *Server) handleIngests(w http.ResponseWriter, _ *http.Request) {
	utils.JSONResponse(w, s.ingests(""), http.StatusOK)
}

func (s *Server) handleIngestsByDebrid(w http.ResponseWriter, r *http.Request) {
	utils.JSONResponse(w, s.ingests(chi.URLParam(r, "debrid")), http.StatusOK)
}

func (s *Server) ingests(provider string) []ingestView {
	out := []ingestView{}
	for _, entry := range s.service.Library.All() {
		held := provider == "" || slices.ContainsFunc(entry.Placements, func(p store.LibraryPlacementSnapshot) bool {
			return p.Key.Provider == provider
		})
		if held {
			out = append(out, ingestView{
				Name: entry.Name, Hash: entry.ID, Size: entry.Size, Provider: entry.Active.Provider,
			})
		}
	}
	slices.SortFunc(out, func(a, b ingestView) int { return strings.Compare(a.Hash, b.Hash) })
	return out
}

type outboxView struct {
	ID        int64             `json:"id"`
	Kind      grab.IntentKind   `json:"kind"`
	State     store.IntentState `json:"state"`
	GrabID    string            `json:"grab_id,omitempty"`
	ItemID    string            `json:"item_id,omitempty"`
	Arr       string            `json:"arr,omitempty"`
	Provider  string            `json:"provider,omitempty"`
	Reason    string            `json:"reason"`
	Attempts  int               `json:"attempts"`
	NextAt    time.Time         `json:"next_attempt_at,omitzero"`
	LastError string            `json:"last_error,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
	UpdatedAt time.Time         `json:"updated_at"`
}

func parseOutboxFilter(r *http.Request) (store.OutboxFilter, string) {
	query := r.URL.Query()
	filter := store.OutboxFilter{
		GrabID: query.Get("grab_id"),
		ItemID: query.Get("item_id"),
		Limit:  defaultOutboxLimit,
	}
	for state := range strings.FieldsSeq(query.Get("state")) {
		filter.States = append(filter.States, store.IntentState(state))
	}
	for kind := range strings.FieldsSeq(query.Get("kind")) {
		filter.Kinds = append(filter.Kinds, grab.IntentKind(kind))
	}
	if rawLimit := strings.TrimSpace(query.Get("limit")); rawLimit != "" {
		limit, err := strconv.Atoi(rawLimit)
		if err != nil || limit <= 0 {
			return store.OutboxFilter{}, "limit must be a positive integer"
		}
		filter.Limit = min(limit, maxOutboxLimit)
	}
	if rawOffset := strings.TrimSpace(query.Get("offset")); rawOffset != "" {
		offset, err := strconv.Atoi(rawOffset)
		if err != nil || offset < 0 {
			return store.OutboxFilter{}, "offset must be a non-negative integer"
		}
		filter.Offset = offset
	}
	return filter, ""
}

func (s *Server) handleDebugOutbox(w http.ResponseWriter, r *http.Request) {
	filter, badParam := parseOutboxFilter(r)
	if badParam != "" {
		s.sendJSONError(w, badParam, http.StatusBadRequest)
		return
	}
	held, total, err := s.service.Runtime.OutboxIntentsPage(r.Context(), filter)
	if err != nil {
		s.sendJSONError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := make([]outboxView, 0, len(held))
	for _, owed := range held {
		intent := owed.Intent
		out = append(out, outboxView{
			ID: owed.ID, Kind: intent.Kind, State: owed.State, GrabID: intent.GrabID, ItemID: intent.ItemID,
			Arr: intent.Arr, Provider: intent.Provider, Reason: intent.Reason, Attempts: owed.Attempts,
			NextAt: owed.NextAttemptAt, LastError: owed.LastError, CreatedAt: owed.CreatedAt, UpdatedAt: owed.UpdatedAt,
		})
	}
	w.Header().Set("X-Total-Count", strconv.Itoa(total))
	w.Header().Set("X-Limit", strconv.Itoa(filter.Limit))
	w.Header().Set("X-Offset", strconv.Itoa(filter.Offset))
	utils.JSONResponse(w, out, http.StatusOK)
}

// handleSpeedTest runs a speed test for a specific provider.
func (s *Server) handleSpeedTest(w http.ResponseWriter, r *http.Request) {
	var req service.SpeedTestRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	if req.Protocol == "" {
		http.Error(w, "protocol is required", http.StatusBadRequest)
		return
	}
	if req.Provider == "" {
		http.Error(w, "provider is required", http.StatusBadRequest)
		return
	}

	result := s.service.SpeedTest(r.Context(), req)
	utils.JSONResponse(w, result, http.StatusOK)
}
