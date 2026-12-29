package sabnzbd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/profile"
)

const (
	defaultBodyLimit    = 256 << 20
	defaultFileLimit    = 128 << 20
	credentialBodyLimit = 64 << 10
	apiPath             = "/api"
	modeVersion         = "version"
	unauthorizedReply   = "unauthorized: invalid credentials"
)

type Config struct {
	Reader       api.Reader
	Commander    api.Commander
	Profiles     profile.Registry
	Gate         api.Gate
	Fetcher      api.Fetcher
	DownloadRoot string
	Limits       api.Limits
	Logger       *slog.Logger
}

type handler struct {
	config   Config
	messages messages
}

type call struct {
	form  api.Form
	grant api.Grant
	post  bool
}

func (c call) value(key string) string { return strings.TrimSpace(c.form.Value(key)) }

func (c call) category() string {
	if name := c.value("category"); name != "" {
		return name
	}
	return c.value("cat")
}

type mode func(w http.ResponseWriter, r *http.Request, c call)

func New(config Config) (http.Handler, error) {
	if config.Reader == nil || config.Commander == nil {
		return nil, errors.New("sabnzbd: a reader and a commander are required")
	}
	if !filepath.IsAbs(config.DownloadRoot) {
		return nil, fmt.Errorf("sabnzbd: the download root %q is not absolute", config.DownloadRoot)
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
	h := &handler{config: config, messages: newMessages()}
	mux := http.NewServeMux()
	for _, path := range []string{apiPath, apiPath + "/{$}"} {
		mux.HandleFunc("GET "+path, h.serve)
		mux.HandleFunc("POST "+path, h.serve)
	}
	return mux, nil
}

func (h *handler) modes() map[string]mode {
	return map[string]mode{
		"queue":       h.queue,
		"history":     h.history,
		"config":      h.getConfig,
		"get_config":  h.getConfig,
		"get_cats":    h.getCategories,
		"get_scripts": h.getScripts,
		"status":      h.status,
		"fullstatus":  h.status,
		modeVersion:   h.version,
		"addfile":     h.addFile,
		"addurl":      h.addURL,
		"retry":       h.retry,
		"pause":       h.acknowledge,
		"resume":      h.acknowledge,
	}
}

func (h *handler) serve(w http.ResponseWriter, r *http.Request) {
	var check func(api.Form) bool
	if !h.authorize(r, call{form: api.Form{Values: r.URL.Query()}}).Allowed {
		check = func(form api.Form) bool {
			return h.authorize(r, call{form: form, post: r.Method == http.MethodPost}).Allowed
		}
	}
	preAuth := api.Limits{Body: credentialBodyLimit, File: credentialBodyLimit}
	form, failure := api.ReadFormGuarded(w, r, h.config.Limits, preAuth, check)
	if failure != nil {
		http.Error(w, failure.Reason, failure.Status)
		return
	}
	c := call{form: form, post: r.Method == http.MethodPost}
	c.grant = h.authorize(r, c)
	if !c.grant.Allowed {
		http.Error(w, unauthorizedReply, http.StatusUnauthorized)
		return
	}
	run, known := h.modes()[c.value("mode")]
	if !known {
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}
	run(w, r, c)
}

func (h *handler) keyGrant(key string, header http.Header) api.Grant {
	if key == "" {
		key = header.Get("X-Api-Key")
	}
	if scheme, token, ok := strings.Cut(header.Get("Authorization"), " "); ok && key == "" {
		if strings.EqualFold(scheme, "Bearer") {
			key = token
		}
	}
	if h.config.Gate.Token(key) {
		return api.Grant{Allowed: true, Global: true}
	}
	return api.Grant{}
}

func (h *handler) authorize(r *http.Request, c call) api.Grant {
	if grant := h.keyGrant(c.value("apikey"), r.Header); grant.Allowed {
		return grant
	}
	username := c.value("ma_username")
	grant := h.config.Gate.Check(c.category(), username, c.value("ma_password"))
	if h.config.Gate.Required() && !grant.Global && username == "" {
		return api.Grant{}
	}
	return grant
}

func (h *handler) fail(ctx context.Context, w http.ResponseWriter, err error) {
	h.config.Logger.ErrorContext(ctx, "the sabnzbd request failed", "error", err)
	writeError(w, http.StatusInternalServerError, "internal error")
}

type statusReply struct {
	Status bool   `json:"status"`
	Error  string `json:"error,omitempty"`
}

func writeError(w http.ResponseWriter, status int, reason string) {
	api.WriteJSON(w, status, statusReply{Error: reason})
}

func (h *handler) acknowledge(w http.ResponseWriter, _ *http.Request, _ call) {
	api.WriteJSON(w, http.StatusOK, statusReply{Status: true})
}
