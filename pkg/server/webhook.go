package server

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/sirrobot01/decypharr/pkg/service"
)

const maxWebhookBody = 1 << 20

func (s *Server) handleTautulli(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Topic string `json:"topic"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxWebhookBody)).Decode(&payload); err != nil {
		s.sendJSONError(w, "Failed to parse webhook body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if payload.Topic != "tautulli" {
		s.sendJSONError(w, "Invalid topic", http.StatusBadRequest)
		return
	}
	runID, err := s.service.StartRepair()
	if err != nil && !errors.Is(err, service.ErrRepairRunning) {
		s.sendRepairError(w, err)
		return
	}
	s.logger.Info().Str("run_id", runID).Msg("Tautulli asked for a repair run")
	w.WriteHeader(http.StatusOK)
}

func (s *Server) importWebhooks() (map[string]http.Handler, error) {
	out := map[string]http.Handler{}
	for _, held := range s.service.Profiles.Profiles() {
		if held.Arr == nil || !held.Arr.ImportWebhook {
			continue
		}
		receiver, err := s.service.Runtime.ImportWebhook(held.Name, func(r *http.Request) bool {
			return !s.config.Get().UseAuth || s.isAuthenticated(r)
		})
		if err != nil {
			return nil, err
		}
		out[held.Name] = receiver
	}
	return out, nil
}

func (s *Server) handleImportWebhook(receivers map[string]http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		held, known := s.service.Profiles.ByName(chi.URLParam(r, "name"))
		receiver, takes := receivers[held.Name]
		if !known || !takes {
			s.sendJSONError(w, "import webhook is not enabled for this profile", http.StatusNotFound)
			return
		}
		receiver.ServeHTTP(w, r)
	}
}
