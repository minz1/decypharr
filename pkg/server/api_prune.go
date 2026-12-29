package server

import (
	"context"
	"errors"
	"net/http"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/service"
)

type pruneView struct {
	service.PruneStatus

	Mode       config.PruneMode         `json:"mode"`
	Candidates []service.PruneCandidate `json:"candidates"`
}

func (s *Server) pruneView(ctx context.Context) (pruneView, error) {
	status, candidates, err := s.service.PruneStatus(ctx)
	return pruneView{PruneStatus: status, Mode: s.config.Get().Prune.Mode, Candidates: candidates}, err
}

func (s *Server) handlePruneStatus(w http.ResponseWriter, r *http.Request) {
	view, err := s.pruneView(r.Context())
	if err != nil {
		s.sendJSONError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	utils.JSONResponse(w, view, http.StatusOK)
}

func (s *Server) handlePruneRun(w http.ResponseWriter, r *http.Request) {
	status, err := s.service.Prune(r.Context(), r.URL.Query().Get("accept_baseline") == "true")
	if errors.Is(err, service.ErrPruneDisabled) {
		s.sendJSONError(w, err.Error(), http.StatusConflict)
		return
	}
	if err != nil && status.Aborted == "" {
		s.sendJSONError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.handlePruneStatus(w, r)
}
