package qbit

import (
	"encoding/json"
	"net/http"
	"path/filepath"

	"github.com/sirrobot01/decypharr/internal/core/api"
)

const (
	appVersion       = "v4.3.2"
	webAPIVersion    = "2.7"
	reportedBitness  = 64
	preferencesStock = `{
		"alt_dl_limit": 10240,
		"alt_up_limit": 10240,
		"announce_to_all_tiers": true,
		"async_io_threads": 4,
		"checking_memory_use": 32,
		"create_subfolder_enabled": true,
		"dht": true,
		"disk_cache": -1,
		"disk_cache_ttl": 60,
		"listen_port": 31193,
		"locale": "en",
		"lsd": true,
		"max_active_uploads": 3,
		"max_connec": 500,
		"max_connec_per_torrent": 100,
		"max_ratio": -1,
		"max_ratio_act": 0,
		"max_ratio_enabled": false,
		"max_seeding_time": -1,
		"max_seeding_time_enabled": false,
		"max_uploads": -1,
		"max_uploads_per_torrent": -1,
		"pex": true,
		"queueing_enabled": false,
		"temp_path_enabled": false,
		"web_ui_port": 8080
	}`
)

type buildInfo struct {
	Libtorrent string `json:"libtorrent"`
	Bitness    int    `json:"bitness"`
	Boost      string `json:"boost"`
	Openssl    string `json:"openssl"`
	Qt         string `json:"qt"`
	Zlib       string `json:"zlib"`
}

func (h *handler) version(w http.ResponseWriter, _ *http.Request) { writeText(w, appVersion) }

func (h *handler) webAPIVersion(w http.ResponseWriter, _ *http.Request) { writeText(w, webAPIVersion) }

func (h *handler) accept(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }

func (h *handler) buildInfo(w http.ResponseWriter, _ *http.Request) {
	api.WriteJSON(w, http.StatusOK, buildInfo{
		Bitness: reportedBitness, Boost: "1.75.0", Libtorrent: "1.2.11.0",
		Openssl: "1.1.1i", Qt: "5.15.2", Zlib: "1.2.11",
	})
}

func (h *handler) preferences(w http.ResponseWriter, r *http.Request, _ call) {
	var preferences map[string]any
	if err := json.Unmarshal([]byte(preferencesStock), &preferences); err != nil {
		h.fail(w, r, err)
		return
	}
	preferences["save_path"] = h.config.DownloadRoot
	preferences["temp_path"] = filepath.Join(h.config.DownloadRoot, "temp")
	preferences["max_active_downloads"] = h.config.MaxActiveDownloads
	preferences["max_active_torrents"] = h.config.MaxActiveDownloads
	api.WriteJSON(w, http.StatusOK, preferences)
}
