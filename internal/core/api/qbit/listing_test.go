package qbit_test

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/api/apitest"
	"github.com/sirrobot01/decypharr/internal/core/api/qbit"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/store"
)

type fixed struct {
	api.Reader

	snapshots []store.GrabSnapshot
}

func (f fixed) ListGrabs(context.Context, store.GrabFilter) ([]store.GrabSnapshot, error) {
	return slices.Clone(f.snapshots), nil
}

func oneOfEveryState() []store.GrabSnapshot {
	states := []grab.State{
		{ReleaseName: "g", Phase: grab.PhaseQueued},
		{ReleaseName: "c", Phase: grab.PhaseProvider, ProviderPhase: grab.ProviderDownloading, Progress: 0.5},
		{ReleaseName: "e", Phase: grab.PhaseProvider, ProviderPhase: grab.ProviderQueued},
		{ReleaseName: "a", Phase: grab.PhaseAwaitingLinks},
		{ReleaseName: "f", Phase: grab.PhaseActing, Progress: 0.75},
		{ReleaseName: "B", Phase: grab.PhaseComplete},
		{ReleaseName: "d", Phase: grab.PhaseFailed, Progress: 0.25},
	}
	out := make([]store.GrabSnapshot, 0, len(states))
	for index, st := range states {
		st.ID, st.LookupKey = "id"+strconv.Itoa(index), "hash"+strconv.Itoa(index)
		st.Admission = profile.Admission{Category: "tv", DownloadDir: "/data/downloads/tv/" + st.ID}
		st.CreatedAt = time.Unix(int64(100+index), 0)
		out = append(out, store.GrabSnapshot{State: st})
	}
	return out
}

func names(t *testing.T, c client, query string) string {
	t.Helper()
	got := c.do(t, apitest.Request{Target: "torrents/info" + query})
	var entries []listed
	if err := json.Unmarshal(got.Body.Bytes(), &entries); err != nil || entries == nil {
		t.Fatalf("%s: %d %s", query, got.Code, got.Body)
	}
	var out strings.Builder
	for _, entry := range entries {
		out.WriteString(entry.Name)
	}
	return out.String()
}

func listingClient(t *testing.T) client {
	t.Helper()
	return newClient(t, func(config *qbit.Config) {
		config.Reader = fixed{Reader: config.Reader, snapshots: oneOfEveryState()}
	})
}

func TestInfoFiltersByTheStateItReports(t *testing.T) {
	t.Parallel()
	c := listingClient(t)
	for filter, want := range map[string]string{
		"": "gceafBd", "all": "gceafBd", "downloading": "gcea", "moving": "f", "completed": "B", "paused": "B",
		"stopped": "B", "resumed": "gceafd", "running": "gceafd", "active": "caf", "inactive": "geBd",
		"errored": "d", "seeding": "", "stalled": "", "stalled_uploading": "", "stalled_downloading": "",
		"checking": "", "unheard_of": "gceafBd",
	} {
		if got := names(t, c, "?filter="+filter); got != want {
			t.Errorf("filter %q: %q, want %q", filter, got, want)
		}
	}
}

func TestInfoSortsAndPages(t *testing.T) {
	t.Parallel()
	c := listingClient(t)
	for query, want := range map[string]string{
		"?sort=name":                                     "aBcdefg",
		"?sort=name&reverse=true":                        "gfedcBa",
		"?sort=added_on&reverse=TRUE":                    "dBfaecg",
		"?sort=progress":                                 "gedcfaB",
		"?sort=state":                                    "cadfBge",
		"?sort=nonsense&reverse=true":                    "gceafBd",
		"?reverse=true":                                  "gceafBd",
		"?sort=name&limit=2":                             "aB",
		"?sort=name&limit=2&offset=2":                    "cd",
		"?sort=name&offset=5":                            "fg",
		"?sort=name&offset=-2":                           "fg",
		"?sort=name&offset=-50&limit=1":                  "a",
		"?sort=name&offset=50":                           "",
		"?sort=name&limit=0&offset=nonsense":             "aBcdefg",
		"?filter=downloading&sort=name&limit=1&offset=1": "c",
	} {
		if got := names(t, c, query); got != want {
			t.Errorf("%s: %q, want %q", query, got, want)
		}
	}
}
