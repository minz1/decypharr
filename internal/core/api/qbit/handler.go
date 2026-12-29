package qbit

import (
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"path/filepath"
	"strings"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/profile"
)

const (
	defaultBodyLimit  = 256 << 20
	defaultFileLimit  = 32 << 20
	loginBodyLimit    = 64 << 10
	sessionCookie     = "SID"
	lowerCookie       = "sid"
	fieldCategory     = "category"
	fieldHashes       = "hashes"
	fieldHash         = "hash"
	apiPrefix         = "/api/v2"
	schemeHTTPS       = "https"
	unauthorizedReply = "unauthorized: invalid credentials"
	crossOriginReply  = "forbidden: the request comes from another site"
)

type Config struct {
	Reader             api.Reader
	Commander          api.Commander
	Profiles           profile.Registry
	Gate               api.Gate
	Sessions           api.Sessions
	Fetcher            api.Fetcher
	DownloadRoot       string
	MaxActiveDownloads int
	RemoveTrackers     bool
	Limits             api.Limits
	Logger             *slog.Logger
}

type handler struct {
	config Config
}

type call struct {
	form  api.Form
	grant api.Grant
}

func (c call) category() string { return strings.TrimSpace(c.form.Value(fieldCategory)) }

type action func(w http.ResponseWriter, r *http.Request, c call)

func New(config Config) (http.Handler, error) {
	if config.Reader == nil || config.Commander == nil || !config.Sessions.Ready() {
		return nil, errors.New("qbit: a reader, a commander and sessions are required")
	}
	if !filepath.IsAbs(config.DownloadRoot) {
		return nil, fmt.Errorf("qbit: the download root %q is not absolute", config.DownloadRoot)
	}
	if !config.Fetcher.Ready() {
		config.Fetcher = api.NewFetcher("")
	}
	if config.Limits.Body <= 0 {
		config.Limits.Body = defaultBodyLimit
	}
	if config.Limits.File <= 0 {
		config.Limits.File = defaultFileLimit
	}
	if config.Logger == nil {
		config.Logger = slog.New(slog.DiscardHandler)
	}
	h := &handler{config: config}
	return api.RefuseCrossOrigin(h.routes(), func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, crossOriginReply, http.StatusForbidden)
	}), nil
}

func (h *handler) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+apiPrefix+"/auth/login", h.login)
	mux.HandleFunc("GET "+apiPrefix+"/app/version", h.version)
	mux.HandleFunc("GET "+apiPrefix+"/app/webapiVersion", h.webAPIVersion)
	mux.HandleFunc("GET "+apiPrefix+"/app/buildInfo", h.buildInfo)
	mux.HandleFunc("GET "+apiPrefix+"/app/shutdown", h.accept)
	mux.HandleFunc("GET "+apiPrefix+"/app/preferences", h.guard(h.preferences))
	h.torrentRoutes(mux)
	return mux
}

func (h *handler) torrentRoutes(mux *http.ServeMux) {
	both := map[string]action{
		"info":       h.info,
		"categories": h.categories,
		"tags":       h.tags,
		"properties": h.properties,
		"files":      h.files,
	}
	for name, serve := range both {
		mux.HandleFunc("GET "+apiPrefix+"/torrents/"+name, h.guard(serve))
		mux.HandleFunc("POST "+apiPrefix+"/torrents/"+name, h.guard(serve))
	}
	posts := map[string]action{
		"pause":          h.command(h.config.Commander.Pause),
		"stop":           h.command(h.config.Commander.Pause),
		"resume":         h.command(h.config.Commander.Resume),
		"start":          h.command(h.config.Commander.Resume),
		"recheck":        h.command(h.config.Commander.Recheck),
		"add":            h.add,
		"delete":         h.delete,
		"createCategory": h.createCategory,
		"setCategory":    h.setCategory,
		"addTags":        h.acknowledge,
		"removeTags":     h.acknowledge,
		"createTags":     h.acknowledge,
	}
	for name, serve := range posts {
		mux.HandleFunc("POST "+apiPrefix+"/torrents/"+name, h.guard(serve))
	}
}

func (h *handler) guard(next action) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		username, password, fromCookie := h.credentials(r)
		grant := h.config.Gate.Check("", username, password)
		if !grant.Allowed {
			status := http.StatusUnauthorized
			if fromCookie {
				status = http.StatusForbidden
			}
			http.Error(w, unauthorizedReply, status)
			return
		}
		form, failure := api.ReadForm(w, r, h.config.Limits)
		if failure != nil {
			http.Error(w, failure.Reason, failure.Status)
			return
		}
		c := call{form: form, grant: grant}
		if h.outOfScope(grant, c.category()) {
			http.Error(w, unauthorizedReply, http.StatusUnauthorized)
			return
		}
		next(w, r, c)
	}
}

func (h *handler) outOfScope(grant api.Grant, category string) bool {
	return h.config.Gate.Required() && !grant.Global && category != "" && !api.InScope(grant.Scope, category)
}

func (h *handler) credentials(r *http.Request) (string, string, bool) {
	if username, password, ok := headerCredentials(r.Header.Get("Authorization")); ok {
		return username, password, false
	}
	cookie, err := r.Cookie(lowerCookie)
	if err != nil {
		cookie, err = r.Cookie(sessionCookie)
	}
	if err != nil {
		return "", "", false
	}
	username, password, ok := h.config.Sessions.Open(cookie.Value)
	if !ok {
		return "", "", true
	}
	return username, password, true
}

func headerCredentials(header string) (string, string, bool) {
	scheme, token, ok := strings.Cut(header, " ")
	if !ok {
		return "", "", false
	}
	if strings.EqualFold(scheme, "Bearer") {
		return "", token, token != ""
	}
	if !strings.EqualFold(scheme, "Basic") {
		return "", "", false
	}
	decoded, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		return "", "", false
	}
	username, password, ok := strings.CutLast(string(decoded), ":")
	username, password = strings.TrimSpace(username), strings.TrimSpace(password)
	return username, password, ok && username != "" && password != ""
}

func (h *handler) login(w http.ResponseWriter, r *http.Request) {
	form, failure := api.ReadForm(w, r, api.Limits{Body: loginBodyLimit, File: loginBodyLimit})
	if failure != nil {
		http.Error(w, failure.Reason, failure.Status)
		return
	}
	username, password := form.Value("username"), form.Value("password")
	category := strings.TrimSpace(form.Value(fieldCategory))
	if !h.config.Gate.Check(category, username, password).Allowed {
		http.Error(w, unauthorizedReply, http.StatusUnauthorized)
		return
	}
	token, err := h.config.Sessions.Seal(username, password)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	cookie := &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/", HttpOnly: true,
		MaxAge: int(h.config.Sessions.TTL() / time.Second),
		Secure: true, SameSite: http.SameSiteLaxMode,
	}
	cookie.Secure = overHTTPS(r)
	http.SetCookie(w, cookie)
	writeText(w, "Ok.")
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
	if !address.IsLoopback() && !address.IsPrivate() {
		return false
	}
	for _, value := range r.Header.Values("X-Forwarded-Proto") {
		for hop := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(hop), schemeHTTPS) {
				return true
			}
		}
	}
	return false
}

func (h *handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	h.config.Logger.ErrorContext(r.Context(), "the qbit request failed", "path", r.URL.Path, "error", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

func writeText(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(body))
}
