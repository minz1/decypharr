package qbit

import (
	"bytes"
	"context"
	"errors"
	"mime"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/anacrolix/torrent/metainfo"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/profile"
)

const (
	magnetPrefix     = "magnet:"
	codeBadTorrent   = "invalid_torrent"
	codeBadCategory  = "invalid_category"
	codeDuplicate    = "duplicate_torrent"
	codeAwaitingArr  = "failed_torrent_pending"
	codeFetch        = "fetch_failed"
	codeInternal     = "internal_error"
	fieldURLs        = "urls"
	fieldTorrents    = "torrents"
	torrentExtension = ".torrent"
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
			name := path.Base(upload.Filename)
			if strings.EqualFold(path.Ext(name), torrentExtension) {
				name = name[:len(name)-len(torrentExtension)]
			}
			if text := strings.TrimSpace(string(upload.Content)); strings.HasPrefix(text, magnetPrefix) {
				first, _, _ := strings.Cut(text, "\n")
				return fromMagnet(strings.TrimSpace(first), options)
			}
			return fromTorrent(upload.Content, name, options)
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
	if strings.HasPrefix(link, magnetPrefix) {
		return fromMagnet(link, options)
	}
	if !strings.HasPrefix(link, "http://") && !strings.HasPrefix(link, "https://") {
		return api.AddRequest{}, permanent(http.StatusBadRequest, codeBadTorrent, "not a magnet or http link")
	}
	fetched, err := h.config.Fetcher.Get(ctx, link, h.config.Limits.File)
	if err != nil {
		return api.AddRequest{}, transient(http.StatusBadGateway, codeFetch, err.Error())
	}
	if fetched.Magnet != "" {
		return fromMagnet(fetched.Magnet, options)
	}
	return fromTorrent(fetched.Content, "", options)
}

func fromMagnet(uri string, options addOptions) (api.AddRequest, *addFailure) {
	magnet, err := metainfo.ParseMagnetUri(uri)
	if err != nil {
		return api.AddRequest{}, permanent(http.StatusBadRequest, codeBadTorrent, "the magnet link is invalid")
	}
	if options.strip {
		magnet.Trackers = nil
		uri = magnet.String()
	}
	request := options.base
	request.InfoHash, request.Magnet = magnet.InfoHash.HexString(), uri
	request.ReleaseName = strings.TrimSpace(magnet.DisplayName)
	if request.ReleaseName == "" {
		request.ReleaseName = request.InfoHash
	}
	return request, nil
}

func fromTorrent(content []byte, name string, options addOptions) (api.AddRequest, *addFailure) {
	meta, info, err := parseTorrent(content)
	if err != nil {
		return api.AddRequest{}, permanent(http.StatusBadRequest, codeBadTorrent, "the torrent file is invalid")
	}
	if options.strip {
		meta.Announce, meta.AnnounceList = "", nil
		var rewritten bytes.Buffer
		if err = meta.Write(&rewritten); err != nil {
			return api.AddRequest{}, permanent(http.StatusBadRequest, codeBadTorrent, "the torrent file is invalid")
		}
		content = rewritten.Bytes()
	}
	hash := meta.HashInfoBytes()
	request := options.base
	request.InfoHash, request.Source = hash.HexString(), content
	request.Magnet = metainfo.Magnet{
		InfoHash: hash, DisplayName: info.BestName(), Trackers: slices.Concat(meta.UpvertedAnnounceList()...),
	}.String()
	request.Size = info.TotalLength()
	request.ReleaseName = strings.TrimSpace(name)
	if request.ReleaseName == "" {
		request.ReleaseName = strings.TrimSpace(info.BestName())
	}
	return request, nil
}

func parseTorrent(content []byte) (*metainfo.MetaInfo, metainfo.Info, error) {
	meta, err := metainfo.Load(bytes.NewReader(content))
	if err != nil {
		return nil, metainfo.Info{}, err
	}
	info, err := meta.UnmarshalInfo()
	if err != nil {
		return nil, metainfo.Info{}, err
	}
	if !info.HasV1() {
		return nil, metainfo.Info{}, errors.New("not a v1 torrent")
	}
	return meta, info, nil
}
