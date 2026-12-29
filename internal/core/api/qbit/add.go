package qbit

import (
	"context"
	"mime"
	"net/http"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/profile"
)

const (
	codeBadTorrent  = "invalid_torrent"
	codeBadCategory = "invalid_category"
	codeDuplicate   = "duplicate_torrent"
	codeAwaitingArr = "failed_torrent_pending"
	codeFetch       = "fetch_failed"
	codeInternal    = "internal_error"
	fieldURLs       = "urls"
	fieldTorrents   = "torrents"
)

type addFailure struct {
	status    int
	Error     string `json:"error"`
	Code      string `json:"code"`
	Retryable bool   `json:"retryable"`
	Permanent bool   `json:"permanent"`
}

func permanent(status int, code, reason string) *addFailure {
	return &addFailure{status: status, Code: code, Error: reason, Permanent: true}
}

func transient(status int, code, reason string) *addFailure {
	return &addFailure{status: status, Code: code, Error: reason, Retryable: true}
}

type addOptions struct {
	base  api.AddRequest
	strip bool
}

type source func(ctx context.Context) (api.AddRequest, *addFailure)

func (h *handler) add(w http.ResponseWriter, r *http.Request, c call) {
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || (contentType != "multipart/form-data" && contentType != "application/x-www-form-urlencoded") {
		http.Error(w, "invalid content type", http.StatusBadRequest)
		return
	}
	options := h.addOptions(c)
	sources := h.sources(c, options)
	if len(sources) == 0 {
		http.Error(w, "No valid URLs or torrents provided", http.StatusBadRequest)
		return
	}
	for _, read := range sources {
		if failure := h.admit(r.Context(), read); failure != nil {
			api.WriteJSON(w, failure.status, failure)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (h *handler) addOptions(c call) addOptions {
	options := addOptions{
		base: api.AddRequest{
			Protocol: grab.ProtocolTorrent, Category: c.category(),
			Provider: strings.TrimSpace(c.form.Value("debrid")),
		},
		strip: h.config.RemoveTrackers || strings.EqualFold(c.form.Value("firstLastPiecePrio"), "true"),
	}
	if strings.EqualFold(c.form.Value("sequentialDownload"), "true") {
		options.base.DownloadAction = profile.ActionDownload
	}
	return options
}

func (h *handler) sources(c call, options addOptions) []source {
	var out []source
	for line := range strings.SplitSeq(c.form.Value(fieldURLs), "\n") {
		if link := strings.TrimSpace(line); link != "" {
			out = append(out, func(ctx context.Context) (api.AddRequest, *addFailure) {
				return h.fromURL(ctx, link, options)
			})
		}
	}
	for _, upload := range c.form.Files(fieldTorrents) {
		out = append(out, func(context.Context) (api.AddRequest, *addFailure) {
			return badTorrent(options.base.WithTorrentUpload(upload.Filename, upload.Content, options.strip))
		})
	}
	return out
}

func (h *handler) admit(ctx context.Context, read source) *addFailure {
	request, failure := read(ctx)
	if failure != nil {
		return failure
	}
	result, err := h.config.Commander.Add(ctx, request)
	if err != nil {
		h.config.Logger.ErrorContext(ctx, "the torrent was not added", "release", request.ReleaseName, "error", err)
		return transient(http.StatusInternalServerError, codeInternal, "the torrent was not added")
	}
	switch result.Status {
	case api.AddAccepted:
		return nil
	case api.AddRefusedCategory:
		return permanent(http.StatusBadRequest, codeBadCategory, result.Detail)
	case api.AddRefusedDuplicate:
		return permanent(http.StatusConflict, codeDuplicate, result.Detail)
	case api.AddRefusedUnacknowledged:
		return transient(http.StatusConflict, codeAwaitingArr, result.Detail)
	case api.AddRefusedContent:
		return permanent(http.StatusBadRequest, codeBadTorrent, result.Detail)
	case api.AddInvalid:
	}
	return transient(http.StatusInternalServerError, codeInternal, "the torrent was not added")
}

func (h *handler) fromURL(ctx context.Context, link string, options addOptions) (api.AddRequest, *addFailure) {
	if strings.HasPrefix(link, api.MagnetPrefix) {
		return badTorrent(options.base.WithMagnet(link, options.strip))
	}
	if !strings.HasPrefix(link, "http://") && !strings.HasPrefix(link, "https://") {
		return api.AddRequest{}, permanent(http.StatusBadRequest, codeBadTorrent, "not a magnet or http link")
	}
	fetched, err := h.config.Fetcher.Get(ctx, link, h.config.Limits.File)
	if err != nil {
		return api.AddRequest{}, transient(http.StatusBadGateway, codeFetch, err.Error())
	}
	if fetched.Magnet != "" {
		return badTorrent(options.base.WithMagnet(fetched.Magnet, options.strip))
	}
	return badTorrent(options.base.WithTorrent("", fetched.Content, options.strip))
}

func badTorrent(request api.AddRequest, err error) (api.AddRequest, *addFailure) {
	if err != nil {
		return api.AddRequest{}, permanent(http.StatusBadRequest, codeBadTorrent, err.Error())
	}
	return request, nil
}
