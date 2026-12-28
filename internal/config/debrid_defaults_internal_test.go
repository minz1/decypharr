package config

import "testing"

func TestUpdateDebridAppliesProviderDefaults(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		debrid    Debrid
		rateLimit string
		refresh   string
	}{
		{Debrid{Provider: "torbox"}, "300/minute", "30m"},
		{Debrid{Name: "torbox"}, "300/minute", "30m"},
		{Debrid{Provider: "alldebrid"}, "600/minute", DefaultTorrentsRefreshInterval},
		{Debrid{Provider: "realdebrid"}, DefaultRateLimit, DefaultTorrentsRefreshInterval},
		{Debrid{Provider: "debridlink"}, DefaultRateLimit, DefaultTorrentsRefreshInterval},
		{Debrid{Provider: "premiumize"}, DefaultRateLimit, DefaultTorrentsRefreshInterval},
		{Debrid{Provider: "torbox", RateLimit: "10/second", TorrentsRefreshInterval: "1h"}, "10/second", "1h"},
	} {
		got := new(Config).updateDebrid(tc.debrid)
		if got.RateLimit != tc.rateLimit || got.TorrentsRefreshInterval != tc.refresh {
			t.Errorf("%+v: rate limit %q refresh %q, want %q and %q",
				tc.debrid, got.RateLimit, got.TorrentsRefreshInterval, tc.rateLimit, tc.refresh)
		}
	}
}
