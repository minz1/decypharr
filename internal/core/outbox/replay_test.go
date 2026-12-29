package outbox_test

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outbox"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

type statefulSonarr struct {
	mu                    sync.Mutex
	monitored             bool
	deleted               bool
	monitorFailures       int
	commands              []string
	seen                  []string
	afterDelete, onSearch func()
}

const (
	sonarrDelete  = "DELETE /api/v3/episodefile/31"
	sonarrMonitor = "PUT /api/v3/episode/monitor"
	sonarrSearch  = "POST /api/v3/command"
)

func (s *statefulSonarr) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	route := r.Method + " " + r.URL.Path
	s.seen = append(s.seen, route)
	switch route {
	case "GET /api/v3/history":
		_, _ = io.WriteString(w, `{"totalRecords":1,"records":[{"id":7,"downloadId":"C0FFEE",`+
			`"eventType":"downloadFolderImported","episodeId":101,`+
			`"data":{"fileId":"31","droppedPath":"/downloads/tv/g/e01.mkv"}}]}`)
	case "GET /api/v3/episode":
		state := "false"
		if s.monitored {
			state = "true"
		}
		_, _ = io.WriteString(w, `[{"id":101,"monitored":`+state+`}]`)
	case sonarrDelete:
		s.deleteFile(w)
	case sonarrMonitor:
		if s.monitorFailures > 0 {
			s.monitorFailures--
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		s.monitored = true
	case sonarrSearch:
		id := strconv.Itoa(len(s.commands) + 1)
		s.commands = append(s.commands, `{"id":`+id+`,"name":"EpisodeSearch","status":"queued","queued":"`+
			time.Now().UTC().Format(time.RFC3339)+`","body":{"episodeIds":[101]}}`)
		if hook := s.onSearch; hook != nil {
			s.onSearch = nil
			hook()
		}
	case "GET /api/v3/command":
		_, _ = io.WriteString(w, "["+strings.Join(s.commands, ",")+"]")
	}
}

func (s *statefulSonarr) deleteFile(w http.ResponseWriter) {
	if s.deleted {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	s.deleted, s.monitored = true, false
	if hook := s.afterDelete; hook != nil {
		s.afterDelete = nil
		hook()
	}
}

func (s *statefulSonarr) count(route string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, seen := range s.seen {
		if seen == route {
			n++
		}
	}
	return n
}

func (h *harness) sonarrExecutor(remote *statefulSonarr) *outbox.Executor {
	h.tb.Helper()
	return h.executor(func(c *outbox.Config) {
		c.Arrs = map[string]outbox.ArrClient{sonarr: arrClient(h.tb, "http://sonarr", inProcess{remote})}
	})
}

func (h *harness) crash() {
	h.tb.Helper()
	if err := h.store.Close(); err != nil {
		h.tb.Error(err)
	}
}

func (h *harness) replay(remote *statefulSonarr) {
	h.tb.Helper()
	if err := h.sonarrExecutor(remote).Drain(h.tb.Context()); err == nil {
		h.tb.Fatal("the drain survived the crash")
	}
	h.reopen()
	restarted := h.sonarrExecutor(remote)
	if err := restarted.Recover(h.tb.Context()); err != nil {
		h.tb.Fatal(err)
	}
	h.drain(restarted)
}

func repairing(tb testing.TB) (*harness, *statefulSonarr) {
	tb.Helper()
	h := newHarness(tb)
	h.publish(itemID, episode("f1", "e01.mkv"))
	h.enqueue(reacquireOf("f1"))
	return h, &statefulSonarr{monitored: true}
}

func (h *harness) expectRepaired(remote *statefulSonarr) {
	h.tb.Helper()
	h.expectState(grab.IntentArrReacquire, store.IntentDone)
	if searches := remote.count(sonarrSearch); !remote.deleted || !remote.monitored || searches != 1 {
		h.tb.Errorf("deleted %v, monitored %v, %d searches", remote.deleted, remote.monitored, searches)
	}
}

func TestACrashAfterTheDeleteStillRestoresMonitoring(t *testing.T) {
	t.Parallel()
	h, remote := repairing(t)
	remote.afterDelete = h.crash
	h.replay(remote)
	h.expectRepaired(remote)
	if got := remote.count(sonarrDelete); got != 2 {
		t.Errorf("deletes = %d, want the replay to find the file gone", got)
	}
}

func TestAFailedMonitorRestoreIsRetriedBeforeTheSearch(t *testing.T) {
	t.Parallel()
	h, remote := repairing(t)
	remote.monitorFailures = 1
	e := h.sonarrExecutor(remote)
	h.drain(e)
	h.expectState(grab.IntentArrReacquire, store.IntentPending)
	if got := remote.count(sonarrSearch); got != 0 {
		t.Fatalf("searched %d times before monitoring was restored", got)
	}
	h.clock.Advance(time.Hour)
	h.drain(e)
	h.expectRepaired(remote)
	if got := remote.count(sonarrDelete); got != 1 {
		t.Errorf("deletes = %d", got)
	}
}

func TestACrashAfterTheSearchDoesNotSearchAgain(t *testing.T) {
	t.Parallel()
	h, remote := repairing(t)
	remote.onSearch = h.crash
	h.replay(remote)
	h.expectRepaired(remote)
}
