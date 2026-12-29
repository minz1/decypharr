package sabnzbd

import (
	"net/http"
	"path/filepath"

	"github.com/sirrobot01/decypharr/internal/core/api"
)

const (
	version       = "4.5.0"
	anyCategory   = "*"
	noScript      = "None"
	postProcess   = "3"
	normalRank    = "0"
	retentionKeep = "all"
)

type versionReply struct {
	Version string `json:"version"`
}

type categoriesReply struct {
	Categories []string `json:"categories"`
}

type statusDirs struct {
	CompletedDir string `json:"completed_dir"`
	CompleteDir  string `json:"completedir"`
}

type fullStatusReply struct {
	Status statusDirs `json:"status"`
}

type configReply struct {
	Config settings `json:"config"`
}

type settings struct {
	Misc       misc       `json:"misc"`
	Categories []category `json:"categories"`
	Servers    []string   `json:"servers"`
	Sorters    []string   `json:"sorters"`
}

type misc struct {
	CompleteDir            string   `json:"complete_dir"`
	DownloadDir            string   `json:"download_dir"`
	Language               string   `json:"language"`
	RefreshRate            string   `json:"refresh_rate"`
	QueueComplete          string   `json:"queue_complete"`
	ConfigLock             string   `json:"config_lock"`
	PreCheck               bool     `json:"pre_check"`
	HistoryRetention       string   `json:"history_retention"`
	HistoryRetentionOption string   `json:"history_retention_option"`
	HistoryRetentionNumber int      `json:"history_retention_number"`
	TVCategories           []string `json:"tv_categories"`
	EnableTVSorting        bool     `json:"enable_tv_sorting"`
	MovieCategories        []string `json:"movie_categories"`
	EnableMovieSorting     bool     `json:"enable_movie_sorting"`
	DateCategories         []string `json:"date_categories"`
	EnableDateSorting      bool     `json:"enable_date_sorting"`
}

type category struct {
	Name     string `json:"name"`
	Order    int    `json:"order"`
	PP       string `json:"pp"`
	Script   string `json:"script"`
	Dir      string `json:"dir"`
	Newzbin  string `json:"newzbin"`
	Priority string `json:"priority"`
}

func (h *handler) version(w http.ResponseWriter, _ *http.Request, _ call) {
	api.WriteJSON(w, http.StatusOK, versionReply{Version: version})
}

func (h *handler) getScripts(w http.ResponseWriter, _ *http.Request, _ call) {
	api.WriteJSON(w, http.StatusOK, []string{noScript})
}

func (h *handler) status(w http.ResponseWriter, _ *http.Request, _ call) {
	root := h.config.DownloadRoot
	api.WriteJSON(w, http.StatusOK, fullStatusReply{Status: statusDirs{CompletedDir: root, CompleteDir: root}})
}

func (h *handler) categoryNames(c call) []string {
	return api.ScopedCategories(h.config.Profiles.Categories(), c.grant.Scope)
}

func (h *handler) getCategories(w http.ResponseWriter, _ *http.Request, c call) {
	api.WriteJSON(w, http.StatusOK, categoriesReply{
		Categories: append([]string{anyCategory}, h.categoryNames(c)...),
	})
}

func (h *handler) getConfig(w http.ResponseWriter, _ *http.Request, c call) {
	names := h.categoryNames(c)
	categories := make([]category, 0, len(names))
	for index, name := range names {
		categories = append(categories, category{
			Name: name, Order: index + 1, PP: postProcess, Script: noScript,
			Dir: filepath.Join(h.config.DownloadRoot, name), Priority: normalRank,
		})
	}
	api.WriteJSON(w, http.StatusOK, configReply{Config: settings{
		Misc: misc{
			CompleteDir: h.config.DownloadRoot, DownloadDir: h.config.DownloadRoot,
			Language: "en", RefreshRate: "1", QueueComplete: "0", ConfigLock: "0",
			HistoryRetentionOption: retentionKeep,
			TVCategories:           []string{}, MovieCategories: []string{}, DateCategories: []string{},
		},
		Categories: categories, Servers: []string{}, Sorters: []string{},
	}})
}
