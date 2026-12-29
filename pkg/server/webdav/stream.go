package webdav

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/strm"
)

// StreamRoutes returns the identity-addressed stream router mounted at
// /stream. It serves the URLs written into .strm files and is independent of
// the WebDAV surface: GET/HEAD only, no WebDAV middleware.
func (h *Handler) StreamRoutes() chi.Router {
	r := chi.NewRouter()
	r.Get("/{itemID}/{fileID}/{name}", h.handleStream)
	r.Head("/{itemID}/{fileID}/{name}", h.handleStream)
	return r
}

func (h *Handler) handleStream(w http.ResponseWriter, r *http.Request) {
	cfg := h.config.Get()
	itemID := chi.URLParam(r, "itemID")
	fileID := chi.URLParam(r, "fileID")

	// While WebDAV auth is on the route stays authenticated via the URL
	// signature; Basic auth is accepted as a curl/debug fallback. Signatures
	// are always written, so enabling auth later breaks nothing.
	if cfg.UseAuth && cfg.EnableWebdavAuth &&
		!strm.Verify(cfg.Strm.Secret, itemID, fileID, r.URL.Query().Get("s")) {
		if user, pass, ok := r.BasicAuth(); !ok || !h.config.Get().VerifyAuth(user, pass) {
			w.Header().Set("WWW-Authenticate", `Basic realm="Restricted"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
	}

	entry, found := h.library.Entry(itemID)
	if !found {
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}
	file, found := entry.FileByID(fileID)
	if !found {
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}

	// Identity + size: stable across restarts and renames.
	etag := fmt.Sprintf("\"%s-%s-%d\"", itemID, fileID, file.SizeBytes)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("ETag", etag)
	w.Header().Set("Content-Type", utils.GetContentType(file.Name))
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Last-Modified", entry.CreatedAt.UTC().Format(http.TimeFormat))

	// ffprobe opens a file several times before playback; HEAD answers from
	// storage alone and must never trigger upstream work.
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.FormatInt(file.SizeBytes, 10))
		w.WriteHeader(http.StatusOK)
		return
	}

	// Redirect mode hands the player the provider link so bytes bypass us
	// entirely. Usenet entries have no upstream URL and always proxy; a link
	// failure falls back to proxying this request.
	if cfg.Strm.DeliveryMode == config.StrmDeliveryRedirect && !entry.IsNZB() {
		direct, err := h.library.DownloadURL(r.Context(), entry, file.Name)
		if err == nil {
			err = sendToProvider(w, direct)
		}
		if err == nil {
			return
		}
		h.logger.Rate(itemID+"/"+fileID).Warn().Err(err).
			Msgf("stream redirect link failed, proxying: %s", file.Name)
	}

	if streamResponseErr := h.StreamResponse(entry, file.Name, file.SizeBytes, w, r); streamResponseErr != nil {
		h.writeStreamError(fmt.Sprintf("%s/%s", itemID, file.Name), streamResponseErr, w)
	}
}

func sendToProvider(w http.ResponseWriter, link string) error {
	target, err := url.Parse(link)
	if err != nil {
		return err
	}
	if target.Host == "" || target.Scheme != "https" && target.Scheme != "http" {
		return errors.New("the provider link is not an http address")
	}
	w.Header().Set("Location", target.String())
	w.WriteHeader(http.StatusFound)
	return nil
}
