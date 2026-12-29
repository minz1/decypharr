package sabnzbd

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

const (
	kib = 1 << 10
	mib = 1 << 20
	gib = 1 << 30
	tib = 1 << 40

	percent  = 100
	actName  = "name"
	actValue = "value"

	deleteFailed = "failed"
)

type queueReply struct {
	Queue   queue  `json:"queue"`
	Status  bool   `json:"status"`
	Version string `json:"version"`
}

type queue struct {
	Version   string      `json:"version"`
	Paused    bool        `json:"paused"`
	NoOfSlots int         `json:"noofslots"`
	Start     int         `json:"start"`
	Limit     int         `json:"limit"`
	Slots     []queueSlot `json:"slots"`
}

type queueSlot struct {
	Status       string   `json:"status"`
	Index        int      `json:"index"`
	Password     string   `json:"password"`
	AvgAge       string   `json:"avg_age"`
	TimeAdded    int64    `json:"time_added"`
	Script       string   `json:"script"`
	DirectUnpack string   `json:"direct_unpack"`
	MB           string   `json:"mb"`
	MBLeft       string   `json:"mbleft"`
	MBMissing    string   `json:"mbmissing"`
	Size         string   `json:"size"`
	SizeLeft     string   `json:"sizeleft"`
	Filename     string   `json:"filename"`
	Labels       []string `json:"labels"`
	Priority     string   `json:"priority"`
	Cat          string   `json:"cat"`
	TimeLeft     string   `json:"timeleft"`
	Percentage   string   `json:"percentage"`
	NzoID        string   `json:"nzo_id"`
	Unpackopts   string   `json:"unpackopts"`
}

type historyReply struct {
	History history `json:"history"`
}

type history struct {
	Version   string        `json:"version"`
	Paused    bool          `json:"paused"`
	NoOfSlots int           `json:"noofslots"`
	Slots     []historySlot `json:"slots"`
}

type historySlot struct {
	Status      string `json:"status"`
	Name        string `json:"name"`
	NZBName     string `json:"nzb_name"`
	NzoID       string `json:"nzo_id"`
	Category    string `json:"category"`
	FailMessage string `json:"fail_message"`
	Bytes       int64  `json:"bytes"`
	Storage     string `json:"storage"`
}

func (h *handler) queue(w http.ResponseWriter, r *http.Request, c call) {
	switch strings.ToLower(c.value(actName)) {
	case "":
		h.listQueue(w, r, c)
	case "delete":
		h.delete(w, r, c)
	case "pause":
		h.command(w, r, c, h.config.Commander.Pause)
	case "resume":
		h.command(w, r, c, h.config.Commander.Resume)
	default:
		writeError(w, http.StatusBadRequest, "Unknown queue action")
	}
}

func (h *handler) history(w http.ResponseWriter, r *http.Request, c call) {
	switch strings.ToLower(c.value(actName)) {
	case "":
		h.listHistory(w, r, c)
	case "delete":
		h.delete(w, r, c)
	default:
		writeError(w, http.StatusBadRequest, "Unknown history action")
	}
}

func (h *handler) listed(ctx context.Context, c call) ([]store.GrabSnapshot, error) {
	snapshots, err := h.visible(ctx, c)
	if err != nil {
		return nil, err
	}
	wanted, name := list(c.value("nzo_ids")), c.category()
	return slices.DeleteFunc(snapshots, func(s store.GrabSnapshot) bool {
		if len(wanted) > 0 && !slices.Contains(wanted, s.State.ID) {
			return true
		}
		return name != "" && name != anyCategory && !strings.EqualFold(s.State.Admission.Category, name)
	}), nil
}

func (h *handler) visible(ctx context.Context, c call) ([]store.GrabSnapshot, error) {
	return api.Visible(ctx, h.config.Reader, grab.ProtocolNZB, c.grant.Scope)
}

func (h *handler) owned(ctx context.Context, c call, grabIDs []string) ([]string, error) {
	snapshots, err := h.visible(ctx, c)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, snapshot := range snapshots {
		if slices.Contains(grabIDs, snapshot.State.ID) {
			out = append(out, snapshot.State.ID)
		}
	}
	return out, nil
}

func list(value string) []string {
	var out []string
	for item := range strings.SplitSeq(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

type window struct {
	start int
	limit int
}

func readWindow(w http.ResponseWriter, c call) (window, bool) {
	var out window
	for _, field := range []struct {
		name string
		into *int
	}{{"start", &out.start}, {"limit", &out.limit}} {
		text := c.value(field.name)
		if text == "" {
			continue
		}
		value, err := strconv.Atoi(text)
		if err != nil {
			writeError(w, http.StatusBadRequest, "Invalid "+field.name+" parameter")
			return window{}, false
		}
		*field.into = max(value, 0)
	}
	return out, true
}

func (h *handler) listQueue(w http.ResponseWriter, r *http.Request, c call) {
	page, ok := readWindow(w, c)
	if !ok {
		return
	}
	snapshots, err := h.listed(r.Context(), c)
	if err != nil {
		h.fail(r.Context(), w, err)
		return
	}
	slots := make([]queueSlot, 0, len(snapshots))
	for _, snapshot := range snapshots {
		st := snapshot.State
		view := project(st.Phase, st.ProviderPhase, st.Progress)
		if view.listed && !view.history {
			slots = append(slots, renderQueueSlot(snapshot, view, len(slots)))
		}
	}
	api.WriteJSON(w, http.StatusOK, queueReply{
		Queue: queue{
			Version: version, NoOfSlots: len(slots), Start: page.start, Limit: page.limit,
			Slots: api.Page(slots, page.start, page.limit),
		},
		Status: true, Version: version,
	})
}

func renderQueueSlot(snapshot store.GrabSnapshot, view slot, index int) queueSlot {
	st := snapshot.State
	size := api.Size(snapshot)
	left := int64(float64(size) * (1 - view.progress))
	return queueSlot{
		Status: view.status, Index: index, AvgAge: "0d", TimeAdded: st.CreatedAt.Unix(), Script: noScript,
		MB: megabytes(size), MBLeft: megabytes(left), MBMissing: "0.0",
		Size: humanSize(size), SizeLeft: humanSize(left), Filename: st.ReleaseName, Labels: []string{},
		Priority: normalRank, Cat: st.Admission.Category, TimeLeft: "0:00:00",
		Percentage: strconv.FormatFloat(view.progress*percent, 'f', 0, 64), NzoID: st.ID, Unpackopts: postProcess,
	}
}

func megabytes(size int64) string { return strconv.FormatFloat(float64(size)/mib, 'f', 2, 64) }

func humanSize(size int64) string {
	for _, unit := range []struct {
		bytes int64
		name  string
	}{{tib, "T"}, {gib, "G"}, {mib, "M"}, {kib, "K"}} {
		if size >= unit.bytes {
			return fmt.Sprintf("%.2f %s", float64(size)/float64(unit.bytes), unit.name)
		}
	}
	return fmt.Sprintf("%d B", size)
}

func (h *handler) listHistory(w http.ResponseWriter, r *http.Request, c call) {
	page, ok := readWindow(w, c)
	if !ok {
		return
	}
	snapshots, err := h.listed(r.Context(), c)
	if err != nil {
		h.fail(r.Context(), w, err)
		return
	}
	finished := slices.DeleteFunc(snapshots, func(s store.GrabSnapshot) bool {
		return !project(s.State.Phase, s.State.ProviderPhase, s.State.Progress).history
	})
	slices.Reverse(finished)
	slices.SortStableFunc(finished, func(a, b store.GrabSnapshot) int {
		return b.State.PhaseSince.Compare(a.State.PhaseSince)
	})
	slots := make([]historySlot, 0, len(finished))
	for _, snapshot := range api.Page(finished, page.start, page.limit) {
		slots = append(slots, h.renderHistorySlot(snapshot))
	}
	api.WriteJSON(w, http.StatusOK, historyReply{
		History: history{Version: version, NoOfSlots: len(finished), Slots: slots},
	})
}

func (h *handler) renderHistorySlot(snapshot store.GrabSnapshot) historySlot {
	st := snapshot.State
	return historySlot{
		Status: project(st.Phase, st.ProviderPhase, st.Progress).status, Name: st.ReleaseName,
		NZBName: st.ReleaseName, NzoID: st.ID, Category: st.Admission.Category, FailMessage: h.messages.failure(st),
		Bytes: api.Size(snapshot), Storage: st.Admission.DownloadDir,
	}
}

func (h *handler) command(
	w http.ResponseWriter, r *http.Request, c call, run func(context.Context, string) error,
) {
	targets, err := h.owned(r.Context(), c, list(c.value(actValue)))
	if err != nil {
		h.fail(r.Context(), w, err)
		return
	}
	for _, grabID := range targets {
		if err = run(r.Context(), grabID); err != nil {
			h.fail(r.Context(), w, err)
			return
		}
	}
	api.WriteJSON(w, http.StatusOK, statusReply{Status: true})
}

type deleteTarget struct {
	id         string
	failureSeq int
}

func (h *handler) delete(w http.ResponseWriter, r *http.Request, c call) {
	value := c.value(actValue)
	if value == "" {
		writeError(w, http.StatusBadRequest, "No NZB IDs provided")
		return
	}
	targets, err := h.deleteTargets(r.Context(), c, value)
	if err != nil {
		h.fail(r.Context(), w, err)
		return
	}
	deleteFiles := c.value("del_files") == "1"
	var failed []string
	for _, target := range targets {
		options := api.DeleteOptions{DeleteFiles: deleteFiles}
		if value == deleteFailed {
			options.OnlyPhase = grab.PhaseFailed
			options.OnlyFailureSeq = target.failureSeq
		}
		if err = h.config.Commander.Delete(r.Context(), target.id, options); err != nil {
			h.config.Logger.ErrorContext(r.Context(), "the nzb was not deleted", "grab", target.id, "error", err)
			failed = append(failed, "Failed to delete "+target.id)
		}
	}
	reply := statusReply{Status: true, Error: strings.Join(failed, "; ")}
	status := http.StatusOK
	if len(failed) > 0 && len(failed) == len(targets) {
		reply.Status, status = false, http.StatusInternalServerError
	}
	api.WriteJSON(w, status, reply)
}

func (h *handler) deleteTargets(ctx context.Context, c call, value string) ([]deleteTarget, error) {
	snapshots, err := h.visible(ctx, c)
	if err != nil {
		return nil, err
	}
	wanted, name := list(value), c.category()
	var targets []deleteTarget
	for _, snapshot := range snapshots {
		st := snapshot.State
		chosen := slices.Contains(wanted, st.ID)
		if value == deleteFailed {
			chosen = st.Phase == grab.PhaseFailed &&
				(name == "" || name == anyCategory || strings.EqualFold(st.Admission.Category, name))
		}
		if chosen {
			targets = append(targets, deleteTarget{id: st.ID, failureSeq: st.FailureSeq})
		}
	}
	return targets, nil
}

type retryReply struct {
	Status bool   `json:"status"`
	NzoID  string `json:"nzo_id"`
}

func (h *handler) retry(w http.ResponseWriter, r *http.Request, c call) {
	grabID := c.value(actValue)
	targets, err := h.owned(r.Context(), c, []string{grabID})
	if err != nil {
		h.fail(r.Context(), w, err)
		return
	}
	retried := false
	if len(targets) == 1 {
		if retried, err = h.config.Commander.Retry(r.Context(), grabID); err != nil {
			h.fail(r.Context(), w, err)
			return
		}
	}
	api.WriteJSON(w, http.StatusOK, retryReply{Status: retried, NzoID: grabID})
}
