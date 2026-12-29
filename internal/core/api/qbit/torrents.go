package qbit

import (
	"context"
	"net/http"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

const (
	allHashes      = "all"
	createdBy      = "Provider Blackhole <https://github.com/sirrobot01/decypharr>"
	seeds          = 100
	connections    = 100
	shareRatio     = 100
	totalPeers     = 2
	seedingSeconds = 1
)

type category struct {
	Name     string `json:"name"`
	SavePath string `json:"savePath"`
}

type properties struct {
	AdditionDate       int64  `json:"addition_date"`
	Comment            string `json:"comment"`
	CompletionDate     int64  `json:"completion_date,omitempty"`
	CreatedBy          string `json:"created_by"`
	CreationDate       int64  `json:"creation_date"`
	DlLimit            int    `json:"dl_limit"`
	UpLimit            int    `json:"up_limit"`
	LastSeen           int64  `json:"last_seen"`
	NbConnectionsLimit int    `json:"nb_connections_limit"`
	Peers              int    `json:"peers"`
	PeersTotal         int    `json:"peers_total"`
	SavePath           string `json:"save_path"`
	SeedingTime        int    `json:"seeding_time"`
	Seeds              int    `json:"seeds"`
	ShareRatio         int    `json:"share_ratio"`
	TotalDownloaded    int64  `json:"total_downloaded"`
	TotalSize          int64  `json:"total_size"`
	TotalUploaded      int64  `json:"total_uploaded"`
}

func (h *handler) info(w http.ResponseWriter, r *http.Request, c call) {
	snapshots, err := h.visible(r.Context())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	wanted, inFilter := hashes(c), filtered(strings.TrimSpace(c.form.Value("filter")))
	out := make([]torrent, 0, len(snapshots))
	for _, snapshot := range snapshots {
		st := snapshot.State
		entry, listed := render(snapshot)
		switch {
		case !listed || !inFilter(st.Phase):
		case c.category() != "" && !strings.EqualFold(st.Admission.Category, c.category()):
		case len(wanted) > 0 && !named(st, wanted):
		default:
			out = append(out, entry)
		}
	}
	api.WriteJSON(w, http.StatusOK, out)
}

func filtered(filter string) func(grab.Phase) bool {
	in := func(phases ...grab.Phase) func(grab.Phase) bool {
		return func(phase grab.Phase) bool { return slices.Contains(phases, phase) }
	}
	moving := []grab.Phase{grab.PhaseProvider, grab.PhaseAwaitingLinks, grab.PhaseActing}
	waiting := []grab.Phase{grab.PhaseQueued, grab.PhaseThrottled, grab.PhaseSubmitting}
	switch filter {
	case "downloading", "resumed", "running":
		return in(slices.Concat(waiting, moving)...)
	case "completed", "paused", "stopped":
		return in(grab.PhaseComplete)
	case "active":
		return in(moving...)
	case "inactive":
		return in(slices.Concat(waiting, []grab.Phase{grab.PhaseComplete, grab.PhaseFailed})...)
	case "errored":
		return in(grab.PhaseFailed)
	case "seeding", "stalled", "stalled_uploading", "stalled_downloading", "checking", "moving":
		return in()
	}
	return func(grab.Phase) bool { return true }
}

func (h *handler) visible(ctx context.Context) ([]store.GrabSnapshot, error) {
	return api.Visible(ctx, h.config.Reader, grab.ProtocolTorrent)
}

func (h *handler) selected(ctx context.Context, c call) ([]store.GrabSnapshot, error) {
	wanted := hashes(c)
	if len(wanted) == 0 {
		return nil, nil
	}
	snapshots, err := h.visible(ctx)
	if err != nil {
		return nil, err
	}
	bulk := len(wanted) == 1 && strings.EqualFold(wanted[0], allHashes)
	return slices.DeleteFunc(snapshots, func(s store.GrabSnapshot) bool {
		if bulk {
			return !api.InScope(c.grant.Scope, s.State.Admission.Category)
		}
		return !named(s.State, wanted)
	}), nil
}

func hashes(c call) []string {
	var out []string
	for _, value := range c.form.Values[fieldHashes] {
		for hash := range strings.SplitSeq(value, "|") {
			if hash = strings.TrimSpace(hash); hash != "" {
				out = append(out, hash)
			}
		}
	}
	return out
}

func named(st grab.State, wanted []string) bool {
	return slices.ContainsFunc(wanted, func(hash string) bool {
		return strings.EqualFold(hash, st.LookupKey) || hash == st.ID
	})
}

func (h *handler) lookup(w http.ResponseWriter, r *http.Request, c call) (store.GrabSnapshot, bool) {
	snapshots, err := h.visible(r.Context())
	if err != nil {
		h.fail(w, r, err)
		return store.GrabSnapshot{}, false
	}
	hash := strings.TrimSpace(c.form.Value(fieldHash))
	index := slices.IndexFunc(snapshots, func(s store.GrabSnapshot) bool {
		return named(s.State, []string{hash})
	})
	if index < 0 {
		http.Error(w, "Entry not found", http.StatusNotFound)
		return store.GrabSnapshot{}, false
	}
	return snapshots[index], true
}

func (h *handler) properties(w http.ResponseWriter, r *http.Request, c call) {
	snapshot, ok := h.lookup(w, r, c)
	if !ok {
		return
	}
	entry, _ := render(snapshot)
	api.WriteJSON(w, http.StatusOK, properties{
		AdditionDate: entry.AddedOn, Comment: createdBy, CompletionDate: entry.CompletionOn,
		CreatedBy: createdBy, CreationDate: entry.AddedOn, DlLimit: noLimit, UpLimit: noLimit,
		LastSeen: snapshot.State.UpdatedAt.Unix(), NbConnectionsLimit: connections, PeersTotal: totalPeers,
		SavePath: entry.SavePath, SeedingTime: seedingSeconds, Seeds: seeds, ShareRatio: shareRatio,
		TotalDownloaded: entry.Downloaded, TotalSize: entry.Size,
	})
}

func (h *handler) files(w http.ResponseWriter, r *http.Request, c call) {
	snapshot, ok := h.lookup(w, r, c)
	if !ok {
		return
	}
	entry, _ := render(snapshot)
	api.WriteJSON(w, http.StatusOK, entry.Files)
}

func (h *handler) categories(w http.ResponseWriter, _ *http.Request, _ call) {
	out := make(map[string]category)
	for _, name := range api.Categories(h.config.Profiles.Categories()) {
		out[name] = category{Name: name, SavePath: filepath.Join(h.config.DownloadRoot, name)}
	}
	api.WriteJSON(w, http.StatusOK, out)
}

func (h *handler) createCategory(w http.ResponseWriter, _ *http.Request, c call) {
	name := c.category()
	if name == "" {
		http.Error(w, "No name provided", http.StatusBadRequest)
		return
	}
	if _, ok := h.config.Profiles.ByCategory(name); !ok {
		http.Error(w, "No profile has this category; add a profile for it", http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *handler) setCategory(w http.ResponseWriter, r *http.Request, c call) {
	if len(hashes(c)) == 0 {
		http.Error(w, "No hashes provided", http.StatusBadRequest)
		return
	}
	snapshots, err := h.selected(r.Context(), c)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	for _, snapshot := range snapshots {
		if !strings.EqualFold(snapshot.State.Admission.Category, c.category()) {
			http.Error(w, "The category is fixed when a torrent is added", http.StatusConflict)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (h *handler) tags(w http.ResponseWriter, _ *http.Request, _ call) {
	api.WriteJSON(w, http.StatusOK, []string{})
}

func (h *handler) acknowledge(w http.ResponseWriter, _ *http.Request, _ call) {
	w.WriteHeader(http.StatusOK)
}

func (h *handler) command(run func(context.Context, string) error) action {
	return func(w http.ResponseWriter, r *http.Request, c call) {
		snapshots, err := h.selected(r.Context(), c)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		for _, snapshot := range snapshots {
			if failure := run(r.Context(), snapshot.State.ID); failure != nil {
				h.fail(w, r, failure)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
	}
}

func (h *handler) delete(w http.ResponseWriter, r *http.Request, c call) {
	if len(hashes(c)) == 0 {
		http.Error(w, "No hashes provided", http.StatusBadRequest)
		return
	}
	options := api.DeleteOptions{DeleteFiles: strings.EqualFold(c.form.Value("deleteFiles"), "true")}
	h.command(func(ctx context.Context, grabID string) error {
		return h.config.Commander.Delete(ctx, grabID, options)
	})(w, r, c)
}
