package arr

import (
	"slices"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
)

func syncedService(configured []config.Arr, live ...Arr) *Service {
	service := New(config.NewStore(&config.Config{Arrs: configured}), nil, zerolog.Nop())
	for _, instance := range live {
		service.arrs[instance.Name] = instance
	}
	return service
}

func TestSyncToConfigKeepsTheConfiguredOrder(t *testing.T) {
	t.Parallel()
	configured := []config.Arr{
		{Name: "zeta", Host: "http://zeta.test", Token: "z"},
		{Name: "waiting", Host: "http://waiting.test"},
		{Name: "alpha", Host: "http://alpha.test", Token: "a"},
		{Name: "mid", Host: "http://mid.test", Token: "m"},
	}
	service := syncedService(configured,
		Arr{Name: "new-b", Host: "http://b.test", Token: "b"},
		Arr{Name: "new-a", Host: "http://a.test", Token: "a"},
		Arr{Name: "waiting", Host: "http://waiting.test", Token: "w"},
	)
	want := []string{"zeta", "waiting", "alpha", "mid", "new-a", "new-b"}
	for range 20 {
		var got []string
		for _, entry := range service.SyncToConfig() {
			got = append(got, entry.Name)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
}

func TestSyncToConfigNeverPairsAStoredTokenWithAMovedHost(t *testing.T) {
	t.Parallel()
	service := syncedService(
		[]config.Arr{{Name: "sonarr", Host: "http://old.test", Token: "stored"}},
		Arr{Name: "sonarr", Host: "http://new.test", Token: "live"},
	)
	got := service.SyncToConfig()
	if len(got) != 1 || got[0].Host != "http://new.test" || got[0].Token != "live" {
		t.Fatalf("arrs = %+v, want the live host with its own token", got)
	}
}
