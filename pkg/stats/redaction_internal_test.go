package stats

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/config"
	debridTypes "github.com/sirrobot01/decypharr/pkg/debrid/types"
	"github.com/sirrobot01/decypharr/pkg/service/servicetest"
)

func TestStatsRedactsDebridEmailsAndNNTPUsernames(t *testing.T) {
	t.Parallel()
	const (
		rawEmail = "private-operator@example.com"
		rawUser  = "secret-usenet-account-42"
	)
	svc := servicetest.New(t, func(cfg *config.Config) {
		cfg.Debrids = []config.Debrid{{
			Name:     "torbox",
			Provider: "torbox",
			APIKey:   "tb-secret-api-key-123456",
		}}
		cfg.Usenet.Providers = []config.UsenetProvider{{
			Host:           "news.example.com",
			Port:           563,
			Username:       rawUser,
			Password:       "secret-nntp-password",
			MaxConnections: 4,
			SSL:            true,
		}}
	})
	collector := &Collector{
		service:        svc,
		profileTTL:     time.Hour,
		profileFetched: time.Now(),
		profileCache: map[string]*debridTypes.Profile{
			"torbox": {
				Name:     "torbox",
				Username: rawEmail,
				Email:    rawEmail,
				Type:     "essential",
			},
		},
	}

	got := collector.collect(t.Context())
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal stats: %v", err)
	}
	payload := string(raw)
	if strings.Contains(payload, rawEmail) {
		t.Errorf("stats payload leaked raw debrid email: %s", payload)
	}
	if strings.Contains(payload, rawUser) {
		t.Errorf("stats payload leaked raw NNTP username: %s", payload)
	}
	if len(got.Debrids) != 1 || got.Debrids[0].Profile == nil {
		t.Fatalf("Debrids = %+v, want 1 profile", got.Debrids)
	}
	if got.Debrids[0].Profile.Email != "p***r@example.com" {
		t.Errorf("masked email = %q, want p***r@example.com", got.Debrids[0].Profile.Email)
	}
	if got.Debrids[0].Profile.Username != "p***r@example.com" {
		t.Errorf("masked username = %q, want p***r@example.com", got.Debrids[0].Profile.Username)
	}
}
