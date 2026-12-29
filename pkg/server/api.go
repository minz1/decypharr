package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/version"
)

type mountCacheCleaner interface {
	CleanupCache() (map[string]any, error)
}

type mountCachePurger interface {
	PurgeCache() (map[string]any, error)
}

type profileView struct {
	Name             string                 `json:"name"`
	Category         string                 `json:"category"`
	DownloadAction   profile.DownloadAction `json:"download_action"`
	DownloadUncached bool                   `json:"download_uncached"`
	ArrType          profile.ArrType        `json:"arr_type,omitempty"`
	ArrHost          string                 `json:"arr_host,omitempty"`
	ImportWebhook    bool                   `json:"import_webhook"`
}

func (s *Server) handleGetProfiles(w http.ResponseWriter, _ *http.Request) {
	held := s.service.Profiles.Profiles()
	views := make([]profileView, 0, len(held))
	for _, p := range held {
		view := profileView{
			Name: p.Name, Category: p.Category, DownloadAction: p.DownloadAction, DownloadUncached: p.DownloadUncached,
		}
		if p.Arr != nil {
			view.ArrType, view.ArrHost, view.ImportWebhook = p.Arr.Type, redactURL(p.Arr.Host), p.Arr.ImportWebhook
		}
		views = append(views, view)
	}
	utils.JSONResponse(w, views, http.StatusOK)
}

func (s *Server) handleGetVersion(w http.ResponseWriter, _ *http.Request) {
	v := version.GetInfo()
	utils.JSONResponse(w, v, http.StatusOK)
}

func (s *Server) handleRunMountCacheCleanup(w http.ResponseWriter, r *http.Request) {
	mountMgr := s.service.Mount()
	if !mountMgr.IsReady() {
		http.Error(w, "Mount is not ready", http.StatusServiceUnavailable)
		return
	}

	cleaner, ok := mountMgr.(mountCacheCleaner)
	if !ok {
		http.Error(w, "Manual cache cleanup is only available for DFS mounts", http.StatusBadRequest)
		return
	}

	cleanupStats, err := cleaner.CleanupCache()
	if err != nil {
		s.logger.Error().Err(err).Msg("Failed to run mount cache cleanup")
		http.Error(w, "Failed to run mount cache cleanup", http.StatusInternalServerError)
		return
	}

	if s.stats != nil {
		s.stats.Refresh(r.Context())
	}

	utils.JSONResponse(w, map[string]any{
		keyStatus: keySuccess,
		"cache":   cleanupStats,
	}, http.StatusOK)
}

func (s *Server) handlePurgeMountCache(w http.ResponseWriter, r *http.Request) {
	mountMgr := s.service.Mount()
	if !mountMgr.IsReady() {
		http.Error(w, "Mount is not ready", http.StatusServiceUnavailable)
		return
	}

	purger, ok := mountMgr.(mountCachePurger)
	if !ok {
		http.Error(w, "Cache purge is only available for DFS mounts", http.StatusBadRequest)
		return
	}

	purgeStats, err := purger.PurgeCache()
	if err != nil {
		s.logger.Error().Err(err).Msg("Failed to purge mount cache")
		http.Error(w, "Failed to purge mount cache", http.StatusInternalServerError)
		return
	}

	if s.stats != nil {
		s.stats.Refresh(r.Context())
	}

	utils.JSONResponse(w, map[string]any{
		keyStatus: keySuccess,
		"cache":   purgeStats,
	}, http.StatusOK)
}

type configResponseBody struct {
	*config.Config

	APIToken      string `json:"api_token,omitempty"`
	AuthUsername  string `json:"auth_username,omitempty"`
	AuthTokenOnly bool   `json:"auth_token_only"`

	OmitDiscordWebhook *struct{} `json:"discord_webhook_url,omitempty"`
	OmitCallbackURL    *struct{} `json:"callback_url,omitempty"`
}

func configResponse(cfg config.Config) configResponseBody {
	redactConfig(&cfg)
	response := configResponseBody{Config: &cfg}
	if auth := cfg.GetAuth(); auth != nil {
		if auth.APIToken != "" {
			response.APIToken = redactedSecret
		}
		response.AuthUsername = auth.Username
		response.AuthTokenOnly = auth.TokenOnly
	}
	return response
}

type configGetBody struct {
	configResponseBody

	// Restart says whether the saved configuration has reached the running
	// services: "none", "pending" (a restart is on its way) or "failed" (it
	// could not be requested; the next save retries).
	Restart string `json:"restart"`
}

func (s *Server) handleGetConfig(w http.ResponseWriter, _ *http.Request) {
	body := configGetBody{
		configResponseBody: configResponse(*s.config.Get()),
		Restart:            s.config.Pending().String(),
	}
	utils.JSONResponse(w, body, http.StatusOK)
}

// requestRestart asks the generation for a restart once a saved setting needs
// one and records in the store whether the request could be made. It returns
// the resulting state; a state of failed carries the cause in the store.
func (s *Server) requestRestart() config.Pending {
	s.config.RestartRequested() // a retry after a failed request
	if err := s.Restart(); err != nil {
		s.logger.Error().Err(err).Msg("Restart could not be requested")
		s.config.MarkRestartFailed(err)
	}
	return s.config.Pending()
}

func (s *Server) handleUpdateConfig(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	var before config.Config
	invalid := false
	updated, err := s.config.Update(func(current *config.Config) error {
		next, prepareErr := prepareConfigUpdate(current, body)
		if prepareErr != nil {
			invalid = true
			return prepareErr
		}
		before = *current
		*current = next
		return nil
	})
	if err != nil {
		status := http.StatusInternalServerError
		if invalid {
			status = http.StatusBadRequest
		}
		s.logger.Error().Err(err).Msg("Failed to update config")
		http.Error(w, err.Error(), status)
		return
	}
	// The store compares with the snapshot the services run, so an earlier
	// save that still needs a restart keeps this one pending as well.
	pending := s.config.Pending()
	if pending != config.PendingNone {
		pending = s.requestRestart()
	} else if applyErr := s.applyLiveConfig(&before, updated); applyErr != nil {
		s.logger.Error().Err(applyErr).Msg("Failed to apply virtual folders")
		http.Error(
			w,
			"Configuration was saved, but virtual folders could not be applied: "+applyErr.Error(),
			http.StatusInternalServerError,
		)
		return
	}
	response := map[string]any{
		keyStatus:   keySuccess,
		"restarted": pending == config.PendingRestart,
		"restart":   pending.String(),
	}
	if cause := s.config.RestartError(); pending == config.PendingFailed && cause != nil {
		// The configuration is saved; the next save retries the restart.
		response["restart_error"] = cause.Error()
	}
	var warnings []string
	if locked := webdavAuthWarnings(updated); len(locked) > 0 {
		warnings = append(warnings, locked...)
		s.logger.Warn().Strs("warnings", locked).Msg("WebDAV auth locks out its clients")
	}
	if len(warnings) > 0 {
		response["warnings"] = warnings
	}
	status := http.StatusOK
	if pending == config.PendingRestart {
		status = http.StatusAccepted
	}
	utils.JSONResponse(w, response, status)
}

func webdavAuthWarnings(cfg *config.Config) []string {
	if cfg.DisableWebDav || !cfg.UseAuth || !cfg.EnableWebdavAuth {
		return nil
	}
	var warnings []string
	if auth := cfg.GetAuth(); auth != nil && auth.TokenOnly {
		warnings = append(
			warnings,
			"WebDAV auth is on but token-only auth has no credential WebDAV accepts — turn it off, or WebDAV clients will be rejected",
		)
	}
	if cfg.Mount.Type == config.MountTypeRclone {
		warnings = append(
			warnings,
			"WebDAV auth is on but the built-in rclone mount connects without credentials — it will be rejected",
		)
	}
	return warnings
}

// prepareConfigUpdate merges body onto current and validates it.
// Credentials, use_auth and secrets are never taken from the request.
func prepareConfigUpdate(current *config.Config, body []byte) (config.Config, error) {
	next, err := mergeConfigUpdate(current, bytes.NewReader(body))
	if err != nil {
		return config.Config{}, fmt.Errorf("invalid request body: %w", err)
	}
	next.MigrateVirtualFolders()
	if validateErr := next.ValidateVirtualFolders(); validateErr != nil {
		return config.Config{}, fmt.Errorf("invalid virtual folders: %w", validateErr)
	}
	next.Auth = current.Auth
	next.SessionSecret = current.SessionSecret
	next.UseAuth = current.UseAuth
	if retireErr := retireLegacyCredentials(current, &next); retireErr != nil {
		return config.Config{}, retireErr
	}
	if checkErr := next.CheckLoadable(); checkErr != nil {
		return config.Config{}, checkErr
	}
	return next, nil
}

// applyLiveConfig pushes a saved config that needs no restart into the
// running services. Only a virtual-folder failure is reported.
func (s *Server) applyLiveConfig(before, updated *config.Config) error {
	s.service.Bandwidth.SetLimitFrom(func() int64 { return s.config.Get().GetMaxDownloadSpeed() })
	if before.AppURL != updated.AppURL || !before.Strm.Equal(updated.Strm) {
		s.service.Exporter.SweepAsync("config_change")
	}
	return s.service.ApplyVirtualFolders(updated.VirtualFolders)
}

func mergeConfigUpdate(current *config.Config, update io.Reader) (config.Config, error) {
	if current == nil {
		return config.Config{}, fmt.Errorf("current config is unavailable")
	}

	merged, err := current.Clone()
	if err != nil {
		return config.Config{}, fmt.Errorf("copy current config: %w", err)
	}
	body, err := io.ReadAll(update)
	if err != nil {
		return config.Config{}, err
	}
	if decodeErr := json.Unmarshal(body, merged); decodeErr != nil {
		return config.Config{}, decodeErr
	}
	held := current
	if movedFrom(merged.Mount.ExternalRclone.RCUrl, current.Mount.ExternalRclone.RCUrl) {
		if held, merged, err = decodeWithoutRCPassword(current, body); err != nil {
			return config.Config{}, err
		}
	}
	if restoreErr := restoreRefs(globalSecrets(merged), globalSecrets(held)); restoreErr != nil {
		return config.Config{}, restoreErr
	}
	// encoding/json decodes an array into a slice's existing elements by
	// index, so an item that moved would keep fields it omits from the item
	// that used to be there. Merge the keyed lists by key instead.
	var lists struct {
		Debrids  json.RawMessage `json:"debrids"`
		Profiles json.RawMessage `json:"profiles"`
		Usenet   struct {
			Providers json.RawMessage `json:"providers"`
		} `json:"usenet"`
	}
	if decodeErr := json.Unmarshal(body, &lists); decodeErr != nil {
		return config.Config{}, decodeErr
	}
	stored, err := current.Clone()
	if err != nil {
		return config.Config{}, fmt.Errorf("copy current config: %w", err)
	}
	// Items are decoded over copies of the old ones; take them from a deep
	// copy so their nested lists never alias the published snapshot.
	base, err := stored.Clone()
	if err != nil {
		return config.Config{}, fmt.Errorf("copy current config: %w", err)
	}
	if merged.Debrids, err = mergeKeyed(stored.Debrids, base.Debrids, lists.Debrids, merged.Debrids,
		debridRules()); err != nil {
		return config.Config{}, err
	}
	if merged.Profiles, err = mergeKeyed(stored.Profiles, base.Profiles, lists.Profiles, merged.Profiles,
		profileRules()); err != nil {
		return config.Config{}, err
	}
	if merged.Usenet.Providers, err = mergeKeyed(stored.Usenet.Providers, base.Usenet.Providers,
		lists.Usenet.Providers, merged.Usenet.Providers, providerRules()); err != nil {
		return config.Config{}, err
	}
	return *merged, nil
}

func decodeWithoutRCPassword(current *config.Config, body []byte) (*config.Config, *config.Config, error) {
	held, err := current.Clone()
	if err != nil {
		return nil, nil, fmt.Errorf("copy current config: %w", err)
	}
	held.Mount.ExternalRclone.RCPassword = ""
	merged, err := held.Clone()
	if err != nil {
		return nil, nil, fmt.Errorf("copy current config: %w", err)
	}
	if err = json.Unmarshal(body, merged); err != nil {
		return nil, nil, err
	}
	return held, merged, nil
}

// mergeKeyed merges the JSON array raw onto base: each item starts from a
// copy of the old element it matches (an unmatched item starts empty) and
// the item's fields are decoded over it, so fields it omits keep that
// element's values. Redacted secrets are then taken back from stored, which
// is index-aligned with base. When raw is absent the list is unchanged (decoded).
func mergeKeyed[T any](stored, base []T, raw json.RawMessage, decoded []T, rules itemRules[T]) ([]T, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return decoded, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	submitted := make([]T, len(items))
	for i, item := range items {
		if err := json.Unmarshal(item, &submitted[i]); err != nil {
			return nil, err
		}
	}
	matched := matchItems(stored, submitted, rules)
	merged := make([]T, len(items))
	for i, item := range items {
		var previous T
		j := matched[i]
		if j >= 0 {
			next, err := overlay(stored[j], item)
			if err != nil {
				return nil, err
			}
			merged[i], previous = base[j], stored[j]
			rules.unbind(next, &merged[i])
			rules.unbind(next, &previous)
		}
		if err := json.Unmarshal(item, &merged[i]); err != nil {
			return nil, err
		}
		if err := rules.restore(&merged[i], &previous); err != nil {
			return nil, err
		}
		if j >= 0 && rules.lost(merged[i], stored[j]) {
			return nil, fmt.Errorf("item %d: %w", i+1, movedSecret())
		}
	}
	return merged, nil
}

func overlay[T any](old T, item json.RawMessage) (T, error) {
	var next T
	data, err := json.Marshal(old)
	if err == nil {
		err = json.Unmarshal(data, &next)
	}
	if err == nil {
		err = json.Unmarshal(item, &next)
	}
	return next, err
}

func (s *Server) handlePreviewVirtualFolder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Folder config.VirtualFolder `json:"folder"`
		Limit  int                  `json:"limit"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	config.NormalizeVirtualFolder(&req.Folder)
	if err := config.ValidateVirtualFolder(req.Folder, nil); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	total, samples, err := s.service.Library.PreviewVirtualFolder(req.Folder, req.Limit)
	if err != nil {
		s.logger.Error().Err(err).Msg("Failed to preview virtual folder")
		http.Error(w, "Failed to preview virtual folder: "+err.Error(), http.StatusInternalServerError)
		return
	}
	utils.JSONResponse(w, map[string]any{
		"total":   total,
		"samples": samples,
	}, http.StatusOK)
}

func (s *Server) handleStrmRegenerate(w http.ResponseWriter, _ *http.Request) {
	if !s.config.Get().Strm.Active() {
		http.Error(w, "STRM is disabled or has no path configured", http.StatusBadRequest)
		return
	}
	s.service.Exporter.SweepAsync("regenerate")
	utils.JSONResponse(w, map[string]string{keyStatus: "started"}, http.StatusAccepted)
}

// queryBool parses a lenient boolean query value; nil when absent or
// unrecognized.
func queryBool(q url.Values, key string) *bool {
	switch strings.ToLower(strings.TrimSpace(q.Get(key))) {
	case "1", "true", "yes", "on":
		return new(true)
	case "0", "false", "no", "off":
		return new(false)
	}
	return nil
}

func boolOr(v *bool, fallback bool) bool {
	if v != nil {
		return *v
	}
	return fallback
}

func (s *Server) handleRefreshAPIToken(w http.ResponseWriter, _ *http.Request) {
	token, err := s.refreshAPIToken()
	if err != nil {
		s.logger.Error().Err(err).Msg("Failed to refresh API token")
		http.Error(w, "Failed to refresh token: "+err.Error(), http.StatusInternalServerError)
		return
	}

	utils.JSONResponse(w, map[string]any{
		"token":    token,
		keyMessage: "API token refreshed successfully",
	}, http.StatusOK)
}

// validateNewCredentials returns a client-facing message, or "".
func validateNewCredentials(username, password, confirm string) string {
	switch {
	case username == "":
		return "Username is required"
	case password == "":
		return "Password is required"
	case password != confirm:
		return "Passwords do not match"
	}
	return ""
}

// clearPasswordAuth drops the username/password: token-only mode keeps the
// API token, otherwise auth is disabled and the token removed too.
func clearPasswordAuth(next *config.Config, tokenOnly bool) error {
	auth := next.GetAuth()
	if auth == nil {
		auth = &config.Auth{}
	}
	next.UseAuth = tokenOnly
	auth.Username, auth.Password = "", ""
	auth.TokenOnly = tokenOnly
	if !tokenOnly {
		auth.APIToken = ""
	}
	return next.SaveAuth(auth)
}

func (s *Server) handleUpdateAuth(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username        string `json:"username"`
		Password        string `json:"password"`
		ConfirmPassword string `json:"confirm_password"`
		TokenOnly       bool   `json:"token_only"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	disable := !req.TokenOnly && req.Username == "" && req.Password == ""
	setPassword := !req.TokenOnly && !disable
	if setPassword {
		if msg := validateNewCredentials(req.Username, req.Password, req.ConfirmPassword); msg != "" {
			http.Error(w, msg, http.StatusBadRequest)
			return
		}
	}
	cfg, err := s.config.Update(func(next *config.Config) error {
		if setPassword {
			return next.SetCredentials(req.Username, req.Password)
		}
		return clearPasswordAuth(next, req.TokenOnly)
	})
	if err != nil {
		s.logger.Error().Err(err).Msg("Failed to update authentication")
		http.Error(w, "Failed to save authentication settings", http.StatusInternalServerError)
		return
	}
	message := "Authentication settings updated successfully"
	if disable {
		message = "Authentication disabled successfully"
	}
	response := map[string]any{}
	if req.TokenOnly {
		message = "Token-only authentication enabled"
		if auth := cfg.GetAuth(); auth != nil {
			response["token"] = auth.APIToken
		}
	}
	if warnings := webdavAuthWarnings(cfg); len(warnings) > 0 {
		message += ". " + strings.Join(warnings, ". ")
		response["warnings"] = warnings
		s.logger.Warn().Strs("warnings", warnings).Msg("WebDAV auth locks out its clients")
	}
	response[keyMessage] = message
	utils.JSONResponse(w, response, http.StatusOK)
}
