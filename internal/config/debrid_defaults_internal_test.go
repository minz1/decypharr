package config

import "testing"

func TestUpdateDebridAppliesProviderDefaults(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		debrid    Debrid
		rateLimit string
	}{
		{Debrid{Provider: "torbox"}, "300/minute"},
		{Debrid{Name: "torbox"}, "300/minute"},
		{Debrid{Provider: "alldebrid"}, "600/minute"},
		{Debrid{Provider: "realdebrid"}, DefaultRateLimit},
		{Debrid{Provider: "debridlink"}, DefaultRateLimit},
		{Debrid{Provider: "premiumize"}, DefaultRateLimit},
		{Debrid{Provider: "torbox", RateLimit: "10/second"}, "10/second"},
	} {
		got := new(Config).updateDebrid(tc.debrid)
		if got.RateLimit != tc.rateLimit {
			t.Errorf("%+v: rate limit %q, want %q",
				tc.debrid, got.RateLimit, tc.rateLimit)
		}
	}
}
