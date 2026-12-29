package qbit

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/arr"
	"github.com/sirrobot01/decypharr/pkg/manager"
	"github.com/sirrobot01/decypharr/pkg/manager/grab"
)

func (q *QBit) handleLogin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	username := r.FormValue("username")
	password := r.FormValue("password")
	_, err := q.authenticate(ctx, getCategory(ctx), username, password)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	cookie := &http.Cookie{
		Name:     "SID",
		Value:    createSID(q.config.Get().SecretKey(), username, password),
		Path:     "/",
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	}
	cookie.Secure = overHTTPS(r)
	http.SetCookie(w, cookie)
	_, _ = w.Write([]byte("Ok."))
}

func overHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	address := peer.Addr().Unmap()
	values := r.Header.Values("X-Forwarded-Proto")
	if len(values) == 0 || !address.IsLoopback() && !address.IsPrivate() {
		return false
	}
	for _, value := range values {
		for hop := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(hop), "https") {
				return true
			}
		}
	}
	return false
}

func (q *QBit) handleVersion(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte("v4.3.2"))
}

func (q *QBit) handleWebAPIVersion(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte("2.7"))
}

func (q *QBit) handlePreferences(w http.ResponseWriter, _ *http.Request) {
	preferences := getAppPreferences(q.config.Get().MaxActiveDownloads)

	preferences.SavePath = q.downloadFolder
	preferences.TempPath = filepath.Join(q.downloadFolder, "temp")

	utils.JSONResponse(w, preferences, http.StatusOK)
}

// reportedBitness is the build bitness the fake qBittorrent reports.
const reportedBitness = 64

func (q *QBit) handleBuildInfo(w http.ResponseWriter, _ *http.Request) {
	res := BuildInfo{
		Bitness:    reportedBitness,
		Boost:      "1.75.0",
		Libtorrent: "1.2.11.0",
		Openssl:    "1.1.1i",
		Qt:         "5.15.2",
		Zlib:       "1.2.11",
	}
	utils.JSONResponse(w, res, http.StatusOK)
}

func (q *QBit) handleShutdown(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
}

func (q *QBit) handleTorrentsInfo(w http.ResponseWriter, r *http.Request) {
	// log all url params
	ctx := r.Context()
	category := getCategory(ctx)
	hashes := getHashes(ctx)

	torrents := q.manager.Queue().ListFilter(manager.ListQuery{
		Category: category, Protocol: config.ProtocolTorrent, Hashes: hashes,
		Phases: manager.QBitFilter(strings.TrimSpace(r.URL.Query().Get("filter"))),
	}, "added_on", false)
	q.manager.ArrSeen(torrents)
	qbitTorrents := make([]Torrent, len(torrents))
	for i, t := range torrents {
		qbitTorrents[i] = convertToQBitTorrentTorrent(t, q.config.Get().FolderNaming)
	}
	utils.JSONResponse(w, qbitTorrents, http.StatusOK)
}

// multipartMemory is how much of a multipart form is held in memory before
// spilling to temp files; the body itself is capped at maxRequestBody.
const multipartMemory = 32 << 20

func parseAddForm(w http.ResponseWriter, r *http.Request) error {
	contentType := r.Header.Get("Content-Type")
	switch {
	case strings.Contains(contentType, "multipart/form-data"):
		return utils.ParseBoundedMultipartForm(w, r, maxRequestBody, multipartMemory)
	case strings.Contains(contentType, "application/x-www-form-urlencoded"):
		return r.ParseForm()
	default:
		return errors.New("invalid content type")
	}
}

func (q *QBit) handleTorrentsAdd(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := parseAddForm(w, r); err != nil {
		q.logger.Error().Err(err).Msg("Error parsing torrent add form")
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	cfg := q.config.Get()
	rmTrackerUrls := q.alwaysRemoveTrackerURLS || strings.EqualFold(r.FormValue("firstLastPiecePrio"), "true")
	debridName := r.FormValue("debrid")
	instance := getArrFromContext(ctx)
	if instance.Name == "" {
		instance = arr.Arr{Name: r.FormValue("category")}
	}
	action := cfg.DownloadActionFor(instance.Name)
	if strings.EqualFold(r.FormValue("sequentialDownload"), "true") {
		action = config.DownloadActionDownload
	}
	callbackURL := cfg.Notifications.CallbackURL

	var sources []func() error
	if urls := r.FormValue("urls"); urls != "" {
		for u := range strings.SplitSeq(urls, "\n") {
			sources = append(sources, func() error {
				return q.addMagnet(
					ctx,
					strings.TrimSpace(u),
					instance,
					debridName,
					action,
					callbackURL,
					rmTrackerUrls,
				)
			})
		}
	}
	if r.MultipartForm != nil {
		for _, fileHeader := range r.MultipartForm.File["torrents"] {
			sources = append(sources, func() error {
				return q.addTorrent(
					ctx,
					fileHeader,
					instance,
					debridName,
					action,
					callbackURL,
					rmTrackerUrls,
				)
			})
		}
	}
	if len(sources) == 0 {
		http.Error(w, "No valid URLs or torrents provided", http.StatusBadRequest)
		return
	}
	for _, add := range sources {
		if err := add(); err != nil {
			q.logger.Debug().Err(err).Msg("Error adding torrent")
			writeTorrentAddError(w, err)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

type torrentAddErrorResponse struct {
	Error     string `json:"error"`
	Code      string `json:"code"`
	Retryable bool   `json:"retryable"`
	Permanent bool   `json:"permanent"`
}

func writeTorrentAddError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	response := torrentAddErrorResponse{
		Error:     err.Error(),
		Code:      "provider_error",
		Retryable: true,
	}

	if typed, ok := errors.AsType[*customerror.Error](err); ok {
		status = typed.StatusCode()
		response.Code = typed.Code
		response.Retryable = typed.IsRetryable()
		response.Permanent = typed.IsPermanent()
	}

	utils.JSONResponse(w, response, status)
}

func (q *QBit) handleTorrentsDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	hashes := getHashes(ctx)
	deleteFiles := strings.EqualFold(r.FormValue("deleteFiles"), "true")

	if len(hashes) == 0 {
		http.Error(w, "No hashes provided", http.StatusBadRequest)
		return
	}
	if namesAll(hashes) {
		hashes = nil
		for _, t := range q.namedTorrents(ctx) {
			hashes = append(hashes, t.Entry.InfoHash)
		}
	}
	for _, hash := range hashes {
		if err := q.manager.DeleteQueued(
			ctx,
			hash,
			grab.Cleanup{DeleteFiles: deleteFiles, ReleaseDelete: true},
		); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}

	w.WriteHeader(http.StatusOK)
}

// handleTorrentsNoop answers pause/resume/recheck: debrid-backed entries have
// no local transfer to act on, so these always succeed.
func (q *QBit) handleTorrentsNoop(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
}

func (q *QBit) handleCategories(w http.ResponseWriter, _ *http.Request) {
	q.mu.Lock()
	names := slices.Clone(q.categories)
	q.mu.Unlock()
	categories := make(map[string]TorrentCategory, len(names))
	for _, cat := range names {
		path := filepath.Join(q.downloadFolder, cat)
		categories[cat] = TorrentCategory{
			Name:     cat,
			SavePath: path,
		}
	}
	utils.JSONResponse(w, categories, http.StatusOK)
}

func (q *QBit) handleCreateCategory(w http.ResponseWriter, r *http.Request) {
	err := r.ParseForm()
	if err != nil {
		http.Error(w, "Failed to parse form data", http.StatusBadRequest)
		return
	}

	name := r.Form.Get("category")
	if name == "" {
		http.Error(w, "No name provided", http.StatusBadRequest)
		return
	}

	q.mu.Lock()
	q.categories = append(q.categories, name)
	q.mu.Unlock()

	utils.JSONResponse(w, nil, http.StatusOK)
}

func (q *QBit) handleTorrentProperties(w http.ResponseWriter, r *http.Request) {
	hash := r.URL.Query().Get("hash")
	torrent, err := q.manager.Queue().GetTorrent(hash)
	if err != nil {
		http.Error(w, "Entry not found", http.StatusNotFound)
		return
	}

	properties := q.GetTorrentProperties(torrent)
	utils.JSONResponse(w, properties, http.StatusOK)
}

func (q *QBit) handleTorrentFiles(w http.ResponseWriter, r *http.Request) {
	hash := r.URL.Query().Get("hash")
	torrent, err := q.manager.Queue().GetTorrent(hash)
	if err != nil {
		http.Error(w, "Entry not found", http.StatusNotFound)
		return
	}
	utils.JSONResponse(w, getTorrentFiles(torrent), http.StatusOK)
}

func (q *QBit) handleSetCategory(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	category := getCategory(ctx)
	hashes := getHashes(ctx)
	if len(hashes) == 0 {
		// Without hashes the queue filter matches everything; recategorizing
		// the whole queue is never what a client asked for.
		http.Error(w, "No hashes provided", http.StatusBadRequest)
		return
	}
	var errs []error
	for _, t := range q.namedTorrents(ctx) {
		if t.Entry.Category != category {
			errs = append(errs, q.manager.SetCategory(ctx, t.Entry.InfoHash, category))
		}
	}
	if err := errors.Join(errs...); err != nil {
		q.logger.Warn().Err(err).Msgf("Error setting torrent category")
		http.Error(w, "Failed to update torrents", http.StatusInternalServerError)
		return
	}
	utils.JSONResponse(w, nil, http.StatusOK)
}

func (q *QBit) handleAddTorrentTags(w http.ResponseWriter, r *http.Request) {
	err := r.ParseForm()
	if err != nil {
		http.Error(w, "Failed to parse form data", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	tags := strings.Split(r.FormValue("tags"), ",")
	for i, tag := range tags {
		tags[i] = strings.TrimSpace(tag)
	}
	for _, t := range q.namedTorrents(ctx) {
		q.setTorrentTags(ctx, &t.Entry, tags)
	}
	utils.JSONResponse(w, nil, http.StatusOK)
}

func (q *QBit) handleRemoveTorrentTags(w http.ResponseWriter, r *http.Request) {
	err := r.ParseForm()
	if err != nil {
		http.Error(w, "Failed to parse form data", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	tags := strings.Split(r.FormValue("tags"), ",")
	for i, tag := range tags {
		tags[i] = strings.TrimSpace(tag)
	}
	for _, torrent := range q.namedTorrents(ctx) {
		q.removeTorrentTags(ctx, &torrent.Entry, tags)
	}
	utils.JSONResponse(w, nil, http.StatusOK)
}

func (q *QBit) namedTorrents(ctx context.Context) []manager.GrabView {
	hashes := getHashes(ctx)
	torrents := q.manager.Queue().
		ListFilter(manager.ListQuery{Protocol: config.ProtocolTorrent, Hashes: hashes}, "", false)
	scope := getArrScope(ctx)
	if scope == nil || len(hashes) > 0 && !namesAll(hashes) {
		return torrents
	}
	return slices.DeleteFunc(torrents, func(v manager.GrabView) bool {
		return !slices.Contains(scope, v.Entry.Category)
	})
}

func namesAll(hashes []string) bool {
	return len(hashes) == 1 && strings.EqualFold(hashes[0], "all")
}

func (q *QBit) handleGetTags(w http.ResponseWriter, _ *http.Request) {
	q.mu.Lock()
	tags := slices.Clone(q.tags)
	q.mu.Unlock()
	utils.JSONResponse(w, tags, http.StatusOK)
}

func (q *QBit) handleCreateTags(w http.ResponseWriter, r *http.Request) {
	err := r.ParseForm()
	if err != nil {
		http.Error(w, "Failed to parse form data", http.StatusBadRequest)
		return
	}
	tags := strings.Split(r.FormValue("tags"), ",")
	for i, tag := range tags {
		tags[i] = strings.TrimSpace(tag)
	}
	q.addTags(tags)
	utils.JSONResponse(w, nil, http.StatusOK)
}
