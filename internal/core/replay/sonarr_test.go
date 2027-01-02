package replay_test

import (
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const (
	arrHost      = "sonarr.test:80"
	arrURL       = "http://sonarr.test"
	arrKey       = "sonarr-secret"
	eventGrabbed = "grabbed"
	eventFailed  = "downloadFailed"
	historyRoute = "/api/v3/history"
	failedRoute  = "/api/v3/history/failed/"
	firstEpisode = 101

	eventImported    = "downloadFolderImported"
	episodeRoute     = "/api/v3/episode"
	monitorRoute     = "/api/v3/episode/monitor"
	episodeFileRoute = "/api/v3/episodefile/"
	commandRoute     = "/api/v3/command"
)

type arrRecord struct {
	ID         int               `json:"id"`
	DownloadID string            `json:"downloadId"`
	EventType  string            `json:"eventType"`
	EpisodeID  int               `json:"episodeId"`
	Data       map[string]string `json:"data,omitempty"`
}

type arrPage struct {
	TotalRecords int         `json:"totalRecords"`
	Records      []arrRecord `json:"records"`
}

// sonarr is a fake Sonarr: it remembers which downloads it grabbed and which it was told failed.
type sonarr struct {
	mu       sync.Mutex
	records  []arrRecord
	failures map[string]int
	answers  []int
	answered int
	route    string
	held     chan struct{}
	waiting  chan struct{}
	removed  []string
	searches int
}

func newSonarr() *sonarr { return &sonarr{failures: map[string]int{}} }

// grabbed records that Sonarr grabbed the download, as it does before it hands the torrent to the client.
func (s *sonarr) grabbed(downloadID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, arrRecord{
		ID: len(s.records) + 1, DownloadID: strings.ToUpper(downloadID), EventType: eventGrabbed,
		EpisodeID: firstEpisode + len(s.records),
	})
}

func (s *sonarr) imported(downloadID string, fileID int, droppedPath string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, arrRecord{
		ID: len(s.records) + 1, DownloadID: strings.ToUpper(downloadID), EventType: eventImported,
		EpisodeID: firstEpisode, Data: map[string]string{"fileId": strconv.Itoa(fileID), "droppedPath": droppedPath},
	})
}

func (s *sonarr) reacquired() ([]string, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.removed), s.searches
}

func (s *sonarr) repair(w http.ResponseWriter, r *http.Request) bool {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == episodeRoute:
		replyJSON(w, []map[string]any{{"id": firstEpisode, "monitored": true}})
	case r.Method == http.MethodPut && r.URL.Path == monitorRoute:
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, episodeFileRoute):
		s.mu.Lock()
		s.removed = append(s.removed, path.Base(r.URL.Path))
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet && r.URL.Path == commandRoute:
		replyJSON(w, []any{})
	case r.Method == http.MethodPost && r.URL.Path == commandRoute:
		s.mu.Lock()
		s.searches++
		s.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	default:
		return false
	}
	return true
}

// answer makes Sonarr reply with these statuses to its next requests.
func (s *sonarr) answer(statuses ...int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answers = append(s.answers, statuses...)
}

// hold makes requests below route hang until release is called or the caller gives up; a failure report is
// recorded before it hangs, so only its reply is lost. The returned channel is closed once a request hangs.
func (s *sonarr) hold(route string) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.route, s.held, s.waiting = route, make(chan struct{}), make(chan struct{})
	return s.waiting
}

func (s *sonarr) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held != nil {
		close(s.held)
		s.held, s.waiting = nil, nil
	}
}

func (s *sonarr) consumedAnswers() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.answered
}

func (s *sonarr) failed(downloadID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failures[strings.ToUpper(downloadID)]
}

func (s *sonarr) allFailed() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]int, len(s.failures))
	for id, count := range s.failures {
		out[strings.ToLower(id)] = count
	}
	return out
}

func (s *sonarr) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Api-Key") != arrKey {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	s.mu.Lock()
	if len(s.answers) > 0 {
		status := s.answers[0]
		s.answers = s.answers[1:]
		if status != http.StatusOK {
			s.answered++
			s.mu.Unlock()
			w.WriteHeader(status)
			return
		}
	}
	var held chan struct{}
	shouldHold := s.held != nil && strings.HasPrefix(r.URL.Path, s.route)
	if shouldHold {
		held = s.held
	}
	s.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == historyRoute:
		if shouldHold {
			s.signalHeld()
		}
		if hang(r, held) {
			s.history(w, r.URL.Query().Get("downloadId"))
		}
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, failedRoute):
		status := s.markFailed(path.Base(r.URL.Path))
		if shouldHold {
			s.signalHeld()
		}
		if hang(r, held) {
			w.WriteHeader(status)
		}
	default:
		if !s.repair(w, r) {
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func (s *sonarr) signalHeld() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waiting != nil {
		close(s.waiting)
		s.waiting = nil
	}
}

// hang waits until held is closed, and reports false if the caller gave up first.
func hang(r *http.Request, held <-chan struct{}) bool {
	if held == nil {
		return r.Context().Err() == nil
	}
	if r.Context().Err() != nil {
		return false
	}
	select {
	case <-r.Context().Done():
		return false
	case <-held:
		return r.Context().Err() == nil
	}
}

func (s *sonarr) history(w http.ResponseWriter, downloadID string) {
	s.mu.Lock()
	page := arrPage{Records: []arrRecord{}}
	for _, record := range s.records {
		if strings.EqualFold(record.DownloadID, downloadID) {
			page.Records = append(page.Records, record)
		}
	}
	s.mu.Unlock()
	page.TotalRecords = len(page.Records)
	replyJSON(w, page)
}

func (s *sonarr) markFailed(historyID string) int {
	id, err := strconv.Atoi(historyID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil || id < 1 || id > len(s.records) || s.records[id-1].EventType != eventGrabbed {
		return http.StatusNotFound
	}
	grabbed := s.records[id-1]
	s.records = append(s.records, arrRecord{
		ID: len(s.records) + 1, DownloadID: grabbed.DownloadID, EventType: eventFailed, EpisodeID: grabbed.EpisodeID,
	})
	s.failures[grabbed.DownloadID]++
	return http.StatusOK
}
