package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/service"
)

type repairRunRequest struct {
	Protocol       string   `json:"protocol,omitempty"`
	Names          []string `json:"names,omitempty"`
	AutoRepair     *bool    `json:"auto_repair,omitempty"`
	UnrestrictLink bool     `json:"unrestrict_link,omitempty"`
}

type repairRunResponse struct {
	RunID string `json:"run_id"`
}

func repairErrStatus(err error) int {
	switch {
	case errors.Is(err, service.ErrRepairRunning), errors.Is(err, service.ErrNoRepairRunning):
		return http.StatusConflict
	case errors.Is(err, service.ErrNoItem):
		return http.StatusNotFound
	}
	return http.StatusInternalServerError
}

func (s *Server) sendRepairError(w http.ResponseWriter, err error) {
	status := repairErrStatus(err)
	if status == http.StatusInternalServerError {
		s.logger.Error().Err(err).Msg("A repair request failed")
	}
	s.sendJSONError(w, err.Error(), status)
}

func (s *Server) handleRepairStatus(w http.ResponseWriter, _ *http.Request) {
	utils.JSONResponse(w, s.service.RepairStatus(), http.StatusOK)
}

func (s *Server) handleListRepairRuns(w http.ResponseWriter, _ *http.Request) {
	runs := s.service.RepairRuns()
	if runs == nil {
		runs = []service.RepairRun{}
	}
	utils.JSONResponse(w, runs, http.StatusOK)
}

func (s *Server) handleRunRepair(w http.ResponseWriter, r *http.Request) {
	var req repairRunRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		s.sendJSONError(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if !boolOr(req.AutoRepair, true) {
		s.sendJSONError(w, "auto_repair cannot be off: a run repairs what it finds broken", http.StatusBadRequest)
		return
	}
	ids, all, problem := s.repairTargets(req)
	if problem != "" {
		s.sendJSONError(w, problem, http.StatusBadRequest)
		return
	}
	if !all && len(ids) == 0 {
		s.sendJSONError(w, "The library has nothing to check", http.StatusNotFound)
		return
	}
	runID, err := s.service.StartRepair(ids...)
	if err != nil {
		s.sendRepairError(w, err)
		return
	}
	utils.JSONResponse(w, repairRunResponse{RunID: runID}, http.StatusOK)
}

func (s *Server) repairTargets(req repairRunRequest) ([]string, bool, string) {
	protocol := grab.Protocol(strings.ToLower(strings.TrimSpace(req.Protocol)))
	if protocol == "all" {
		protocol = ""
	}
	if protocol != "" && !protocol.Valid() {
		return nil, false, "Invalid protocol; expected all, torrent, or nzb"
	}
	if len(req.Names) > 0 {
		ids := make([]string, 0, len(req.Names))
		for _, name := range req.Names {
			entry, found := s.service.FindItem(name)
			if !found {
				return nil, false, "The library has no item named " + name
			}
			ids = append(ids, entry.ID)
		}
		return ids, false, ""
	}
	if protocol == "" {
		return nil, true, ""
	}
	var ids []string
	for _, entry := range s.service.Library.All() {
		if entry.Protocol == protocol {
			ids = append(ids, entry.ID)
		}
	}
	return ids, false, ""
}

func (s *Server) handleStopRepair(w http.ResponseWriter, _ *http.Request) {
	if err := s.service.StopRepair(); err != nil {
		s.sendRepairError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleListEntryHealth(w http.ResponseWriter, r *http.Request) {
	health, err := s.service.Health(r.Context(), strings.TrimSpace(r.URL.Query().Get("status")))
	if err != nil {
		s.sendRepairError(w, err)
		return
	}
	utils.JSONResponse(w, health, http.StatusOK)
}

func (s *Server) handleGetEntryHealth(w http.ResponseWriter, r *http.Request) {
	health, err := s.service.ItemHealth(r.Context(), utils.PathUnescape(chi.URLParam(r, "name")))
	if err != nil {
		s.sendRepairError(w, err)
		return
	}
	utils.JSONResponse(w, health, http.StatusOK)
}

func (s *Server) handleCheckEntry(w http.ResponseWriter, r *http.Request) {
	health, err := s.service.CheckItem(r.Context(), utils.PathUnescape(chi.URLParam(r, "name")))
	if err != nil {
		s.sendRepairError(w, err)
		return
	}
	utils.JSONResponse(w, health, http.StatusOK)
}
