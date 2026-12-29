package qbit

import (
	"path"
	"path/filepath"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

const (
	stateQueued      = "queuedDL"
	stateDownloading = "downloading"
	stateMoving      = "moving"
	stateCompleted   = "pausedUP"
	stateError       = "error"

	infiniteETA = 8640000
	noLimit     = -1
	seedRatio   = 1
	stubTracker = "udp://tracker.opentrackr.org:1337"
)

type projection struct {
	state    string
	progress float64
	listed   bool
}

func project(phase grab.Phase, provider grab.ProviderPhase, progress float64) projection {
	view := projection{progress: api.Progress(phase, progress), listed: true}
	switch phase {
	case grab.PhaseQueued, grab.PhaseThrottled, grab.PhaseSubmitting:
		view.state = stateQueued
	case grab.PhaseProvider:
		view.state = providerState(provider)
	case grab.PhaseAwaitingLinks:
		view.state = stateDownloading
	case grab.PhaseActing:
		view.state = stateMoving
	case grab.PhaseComplete:
		view.state = stateCompleted
	case grab.PhaseFailed:
		view.state = stateError
	case grab.PhaseDeleting, grab.PhaseInvalid:
		return projection{}
	}
	return view
}

func StateName(st grab.State) string { return project(st.Phase, st.ProviderPhase, st.Progress).state }

func providerState(provider grab.ProviderPhase) string {
	switch provider {
	case grab.ProviderQueued:
		return stateQueued
	case grab.ProviderUnknown, grab.ProviderDownloading, grab.ProviderFinalizing, grab.ProviderReady:
		return stateDownloading
	}
	return stateDownloading
}

type torrent struct {
	Hash         string        `json:"hash"`
	Name         string        `json:"name"`
	Size         int64         `json:"size"`
	Progress     float64       `json:"progress"`
	Dlspeed      int64         `json:"dlspeed"`
	Eta          int64         `json:"eta"`
	NumSeeds     int           `json:"num_seeds"`
	State        string        `json:"state"`
	Category     string        `json:"category"`
	SavePath     string        `json:"save_path"`
	ContentPath  string        `json:"content_path"`
	AddedOn      int64         `json:"added_on"`
	CompletionOn int64         `json:"completion_on"`
	Debrid       string        `json:"debrid"`
	DebridID     string        `json:"debrid_id"`
	AmountLeft   int64         `json:"amount_left"`
	Downloaded   int64         `json:"downloaded"`
	MagnetURI    string        `json:"magnet_uri"`
	Files        []torrentFile `json:"files"`
	Ratio        int           `json:"ratio"`
	RatioLimit   int           `json:"ratio_limit"`
	UpLimit      int           `json:"up_limit"`
	DlLimit      int           `json:"dl_limit"`
	AutoTmm      bool          `json:"auto_tmm"`
	Tracker      string        `json:"tracker"`
}

type torrentFile struct {
	Index    int     `json:"index"`
	Name     string  `json:"name"`
	Size     int64   `json:"size"`
	Progress float64 `json:"progress"`
	Priority int     `json:"priority"`
}

func render(snapshot store.GrabSnapshot) (torrent, bool) {
	st := snapshot.State
	view := project(st.Phase, st.ProviderPhase, st.Progress)
	size := api.Size(snapshot)
	left := max(int64(float64(size)*(1-view.progress)), 0)
	eta := int64(infiniteETA)
	if view.progress >= 1 {
		eta = 0
	}
	var completed int64
	if st.Phase == grab.PhaseComplete {
		completed = st.PhaseSince.Unix()
	}
	return torrent{
		Hash: st.LookupKey, Name: st.ReleaseName, Size: size, Progress: view.progress, Eta: eta,
		State: view.state, Category: st.Admission.Category,
		SavePath: savePath(st), ContentPath: st.Admission.DownloadDir,
		AddedOn: st.CreatedAt.Unix(), CompletionOn: completed, Debrid: st.Active.Provider(),
		AmountLeft: left, Downloaded: size - left, MagnetURI: api.DecodePayload(snapshot).Magnet,
		Files: renderFiles(snapshot, view.progress),
		Ratio: seedRatio, RatioLimit: seedRatio, UpLimit: noLimit, DlLimit: noLimit, Tracker: stubTracker,
	}, view.listed
}

func savePath(st grab.State) string { return filepath.Dir(st.Admission.DownloadDir) }

func renderFiles(snapshot store.GrabSnapshot, progress float64) []torrentFile {
	files := api.Files(snapshot)
	out := make([]torrentFile, 0, len(files))
	for index, file := range files {
		name := file.Path
		if name == "" {
			name = path.Base(file.Name)
		}
		out = append(out, torrentFile{Index: index, Name: name, Size: file.Size, Progress: progress, Priority: 1})
	}
	return out
}
