package stats

import (
	"testing"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/pkg/library/librarytest"
	"github.com/sirrobot01/decypharr/pkg/service/servicetest"
)

func TestSnapshotCountsTheLibraryAndTheArrs(t *testing.T) {
	t.Parallel()
	svc := servicetest.New(t, func(cfg *config.Config) {
		cfg.Profiles = []profile.Profile{
			{Name: "manual", Category: "manual", DownloadAction: profile.ActionNone},
			{Name: "sonarr", Category: "sonarr", DownloadAction: profile.ActionSymlink, Arr: &profile.ArrConfig{
				Type: profile.ArrSonarr, Host: "http://sonarr.test", APIKey: "key",
			}},
		}
	}, librarytest.Item("0123456789abcdef0123456789abcdef01234567", "Movie", librarytest.File("movie.mkv", 5)))

	got := (&Collector{service: svc}).collect(t.Context())

	if got.Storage.TotalEntries != 1 || got.Storage.DBSize == 0 {
		t.Errorf("Storage = %+v, want one entry in a database", got.Storage)
	}
	if got.Arrs.Count != 1 || got.Arrs.Names[0] != "sonarr" {
		t.Errorf("Arrs = %+v, want only the profile with an Arr", got.Arrs)
	}
	if got.Repair.Health[HealthGood] != 1 || got.Repair.Health[HealthBad] != 0 || got.Repair.LastRun != nil {
		t.Errorf("Repair = %+v, want one healthy entry and no run", got.Repair)
	}
}
