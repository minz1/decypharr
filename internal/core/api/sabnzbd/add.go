package sabnzbd

import (
	"context"
	"net/http"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/profile"
)

const fieldUpload = "name"

type addReply struct {
	Status bool     `json:"status"`
	NzoIDs []string `json:"nzo_ids"`
	Error  string   `json:"error,omitempty"`
}

type document struct {
	filename string
	content  []byte
}

type loader func(ctx context.Context) (document, string)

func (h *handler) addFile(w http.ResponseWriter, r *http.Request, c call) {
	if !c.post {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	var loaders []loader
	for _, upload := range c.form.Files(fieldUpload) {
		loaders = append(loaders, func(context.Context) (document, string) {
			return document{filename: upload.Filename, content: upload.Content}, ""
		})
	}
	if len(loaders) == 0 {
		writeError(w, http.StatusBadRequest, "No files uploaded")
		return
	}
	h.enqueue(w, r, c, loaders)
}

func (h *handler) addURL(w http.ResponseWriter, r *http.Request, c call) {
	if !c.post {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	var loaders []loader
	for line := range strings.SplitSeq(c.value(fieldUpload), "\n") {
		if link := strings.TrimSpace(line); link != "" {
			loaders = append(loaders, func(ctx context.Context) (document, string) {
				return h.download(ctx, link)
			})
		}
	}
	if len(loaders) == 0 {
		writeError(w, http.StatusBadRequest, "URL is required")
		return
	}
	h.enqueue(w, r, c, loaders)
}

func (h *handler) download(ctx context.Context, link string) (document, string) {
	fetched, err := h.config.Fetcher.Get(ctx, link, h.config.Limits.File)
	switch {
	case err != nil:
		return document{}, err.Error()
	case fetched.Magnet != "":
		return document{}, "the link is a magnet, not an nzb"
	}
	return document{filename: fetched.Name, content: fetched.Content}, ""
}

func (h *handler) enqueue(w http.ResponseWriter, r *http.Request, c call, loaders []loader) {
	reply := addReply{NzoIDs: []string{}}
	var refused []string
	for _, load := range loaders {
		grabID, problem := h.admit(r.Context(), c, load)
		if problem != "" {
			refused = append(refused, problem)
			continue
		}
		reply.NzoIDs = append(reply.NzoIDs, grabID)
	}
	reply.Status = len(reply.NzoIDs) > 0
	reply.Error = strings.Join(refused, "; ")
	if reply.Status && reply.Error != "" {
		reply.Error = "Partial success: " + reply.Error
	}
	api.WriteJSON(w, http.StatusOK, reply)
}

func (h *handler) admit(ctx context.Context, c call, load loader) (string, string) {
	doc, problem := load(ctx)
	if problem != "" {
		return "", problem
	}
	base := api.AddRequest{Category: c.category(), Password: c.form.Value("password")}
	request, err := base.WithNZB(doc.filename, doc.content)
	if err != nil {
		return "", doc.filename + ": " + err.Error()
	}
	name := request.ReleaseName
	if requested := profile.DownloadAction(c.value("action")); requested.Valid() {
		request.DownloadAction = requested
	}
	result, err := h.config.Commander.Add(ctx, request)
	switch {
	case err != nil:
		h.config.Logger.ErrorContext(ctx, "the nzb was not added", "release", name, "error", err)
		return "", name + ": the nzb was not added"
	case result.Status != api.AddAccepted:
		return "", name + ": " + result.Detail
	}
	return result.Grab.State.ID, ""
}
