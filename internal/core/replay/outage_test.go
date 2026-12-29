package replay_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/grab"
)

const (
	cloudflareDown = 520
	downtime       = 10 * time.Minute
	recovery       = time.Hour
)

// steady fails the test if the grab of hash ever failed or more than one torrent was added for it.
func (s *stack) steady(hash string) {
	s.tb.Helper()
	st := s.grabOf(hash).State
	if s.moves.visited(st.ID, grab.PhaseFailed) {
		t := s.tb
		t.Errorf("grab %s failed on the way: %+v", st.ID, st)
	}
	if ids := s.rd.idsOf(hash); len(ids) != 1 {
		s.tb.Errorf("Real-Debrid was handed %d torrents for one grab: %q", len(ids), ids)
	}
	s.noDeletes()
	s.noBlocklists()
}

func TestARealDebridOutageNeverDeletesTheTorrent(t *testing.T) {
	t.Parallel()
	t.Run("during the post-add check", func(t *testing.T) {
		t.Parallel()
		replay(t, nil, func(_ *testing.T, s *stack) {
			hash := infohash(1)
			s.rd.fail(routeSelect, http.StatusTooManyRequests, 2)
			s.rd.failUntil(routeInfo, cloudflareDown, time.Now().Add(downtime))
			s.submit(hash, showName, tvCategory)
			pass(downtime / 2)
			s.rd.fail(routeInfo, http.StatusTooManyRequests, 4)
			s.await("the grab completes", recovery, s.completes(hash))
			s.steady(hash)
		})
	})
	t.Run("during the status poll", func(t *testing.T) {
		t.Parallel()
		replay(t, nil, func(t *testing.T, s *stack) {
			hash := infohash(2)
			s.rd.script(hash, release{uncached: 8})
			s.submit(hash, showName, tvCategory)
			s.await("the torrent is accepted", time.Minute, func() bool {
				return s.phaseOf(hash) == grab.PhaseProvider
			})
			s.rd.fail(routeInfo, http.StatusTooManyRequests, 5)
			s.rd.failUntil(routeInfo, cloudflareDown, time.Now().Add(downtime))
			s.rd.failUntil(routeList, cloudflareDown, time.Now().Add(downtime))
			pass(downtime)
			if phase := s.phaseOf(hash); phase != grab.PhaseProvider {
				t.Errorf("the grab left the provider phase for %s during the outage", phase)
			}
			s.await("the grab completes", recovery, s.completes(hash))
			s.steady(hash)
		})
	})
}

func TestAFreshTorrentRealDebridCannotSeeYetKeepsPolling(t *testing.T) {
	t.Parallel()
	replay(t, nil, func(_ *testing.T, s *stack) {
		hash := infohash(1)
		s.rd.script(hash, release{hidden: 90 * time.Second})
		s.rd.failUntil(routeList, http.StatusFound, time.Now().Add(downtime))
		s.submit(hash, showName, tvCategory)
		s.await("the grab completes", recovery, s.completes(hash))
		s.steady(hash)
	})
}
