package nntp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/internal/config"
)

func TestStatsRedactsIdentityAndTracksCumulativeDials(t *testing.T) {
	t.Parallel()
	pp := newTestPool(4)
	pp.config = config.UsenetProvider{
		Host:           "news.example.com",
		Port:           563,
		Username:       "secret-nntp-user-99",
		MaxConnections: 4,
		SSL:            true,
	}
	c := newAcquireTestClient(t, pp)
	c.totalCreated.Store(17)
	pp.slots <- struct{}{}

	raw, err := json.Marshal(c.Stats())
	if err != nil {
		t.Fatalf("marshal stats: %v", err)
	}
	if strings.Contains(string(raw), pp.config.Username) {
		t.Fatalf("Stats() leaked raw NNTP username in %s", raw)
	}

	pool, ok := c.Stats()["pool"].(map[string]any)
	if !ok {
		t.Fatalf("pool stats missing: %#v", c.Stats())
	}
	if got := pool["active"]; got != 1 {
		t.Errorf("pool.active = %#v, want the reserved slot", got)
	}
	if got := pool["open"]; got != 0 {
		t.Errorf("pool.open = %#v, want 0: a reservation is not an open connection", got)
	}
	if got := pool["total_created"]; got != uint64(17) {
		t.Errorf("pool.total_created = %#v, want 17", got)
	}
	if found := c.findProvider(pp.config.PublicID()); found == nil || found.ID() != pp.config.ID() {
		t.Errorf("findProvider(%q) = %+v, want %q", pp.config.PublicID(), found, pp.config.ID())
	}
}
