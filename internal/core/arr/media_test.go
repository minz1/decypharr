package arr_test

import (
	"net/http"
	"slices"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/arr"
	"github.com/sirrobot01/decypharr/internal/core/profile"
)

type mediaContract struct {
	base    string
	file    string
	command string
	event   string
	mediaID string
}

func mediaContracts() map[profile.ArrType]mediaContract {
	return map[profile.ArrType]mediaContract{
		profile.ArrSonarr: {
			"/api/v3", "episodefile", `{"episodeIds":[11,12],"name":"EpisodeSearch"}`,
			"downloadFolderImported", "episodeId",
		},
		profile.ArrRadarr: {
			"/api/v3", "moviefile", `{"movieIds":[11,12],"name":"MoviesSearch"}`,
			"downloadFolderImported", "movieId",
		},
		profile.ArrLidarr: {
			"/api/v1", "trackfile", `{"albumIds":[11,12],"name":"AlbumSearch"}`,
			"trackFileImported", "albumId",
		},
		profile.ArrReadarr: {
			"/api/v1", "bookfile", `{"bookIds":[11,12],"name":"BookSearch"}`,
			"bookFileImported", "bookId",
		},
	}
}

func reacquireRequest() arr.ReacquireRequest {
	return arr.ReacquireRequest{FileID: 3, MediaIDs: []int{12, 11, 12}}
}

func (c mediaContract) routes(deleteReply, commandReply reply) map[string]reply {
	return map[string]reply{
		"GET " + c.base + "/episode":                  ok(`[{"id":11,"monitored":true},{"id":12,"monitored":false}]`),
		"PUT " + c.base + "/episode/monitor":          status(http.StatusAccepted),
		"DELETE " + c.base + "/" + c.file + "/3":      deleteReply,
		"POST " + c.base + "/command":                 commandReply,
		"GET " + c.base + "/history":                  history(),
		"POST " + c.base + "/history/failed/anything": status(http.StatusOK),
	}
}

func TestReacquireDeletesTheFileAndSearches(t *testing.T) {
	t.Parallel()
	for kind, contract := range mediaContracts() {
		for name, deleted := range map[string]reply{
			"deleted": status(http.StatusOK), "already gone": status(http.StatusNotFound),
		} {
			t.Run(string(kind)+" "+name, func(t *testing.T) {
				t.Parallel()
				wire := serve(t, contract.routes(deleted, status(http.StatusCreated)))
				expectKind(t, wire.client(t, kind).Reacquire(t.Context(), reacquireRequest()), arr.Delivered)
				contract.expectRepair(t, kind, wire)
			})
		}
	}
}

func (c mediaContract) expectRepair(tb testing.TB, kind profile.ArrType, wire *mockArr) {
	tb.Helper()
	want := []string{"DELETE " + c.base + "/" + c.file + "/3", "POST " + c.base + "/command"}
	seen := wire.requests()
	if kind == profile.ArrSonarr {
		want = []string{"GET /api/v3/episode", want[0], "PUT /api/v3/episode/monitor", want[1]}
		if seen[0].query != "episodeIds=11&episodeIds=12" || seen[2].body != `{"episodeIds":[11],"monitored":true}` {
			tb.Errorf("monitoring = %q then %q", seen[0].query, seen[2].body)
		}
	}
	if got := wire.routesSeen(); !slices.Equal(got, want) {
		tb.Errorf("requests = %q, want %q", got, want)
	}
	if body := seen[len(seen)-1].body; body != c.command {
		tb.Errorf("command = %q, want %q", body, c.command)
	}
}

func TestReacquireStopsAtAFailedStep(t *testing.T) {
	t.Parallel()
	radarr := mediaContracts()[profile.ArrRadarr]
	for name, test := range map[string]struct {
		deleted, command reply
		want             arr.DeliveryKind
		requests         int
	}{
		"delete down":    {status(http.StatusInternalServerError), status(http.StatusCreated), arr.Retryable, 1},
		"delete auth":    {status(http.StatusUnauthorized), status(http.StatusCreated), arr.AuthError, 1},
		"delete invalid": {status(http.StatusBadRequest), status(http.StatusCreated), arr.Permanent, 1},
		"search down":    {status(http.StatusOK), status(http.StatusServiceUnavailable), arr.Retryable, 2},
		"search missing": {status(http.StatusOK), status(http.StatusNotFound), arr.Retryable, 2},
		"search refused": {status(http.StatusOK), status(http.StatusBadRequest), arr.Permanent, 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wire := serve(t, radarr.routes(test.deleted, test.command))
			expectKind(t, wire.client(t, profile.ArrRadarr).Reacquire(t.Context(), reacquireRequest()), test.want)
			if got := wire.routesSeen(); len(got) != test.requests {
				t.Errorf("requests = %q, want %d", got, test.requests)
			}
		})
	}
}

func TestReacquireDeletesNothingItCannotFinishReading(t *testing.T) {
	t.Parallel()
	wire := serve(t, map[string]reply{"GET /api/v3/episode": status(http.StatusServiceUnavailable)})
	expectKind(t, wire.client(t, profile.ArrSonarr).Reacquire(t.Context(), reacquireRequest()), arr.Retryable)
	if got := wire.routesSeen(); len(got) != 1 {
		t.Errorf("requests = %q", got)
	}
}

func TestReacquireSearchesEvenIfMonitoringFails(t *testing.T) {
	t.Parallel()
	routes := mediaContracts()[profile.ArrSonarr].routes(status(http.StatusOK), status(http.StatusCreated))
	routes["PUT /api/v3/episode/monitor"] = status(http.StatusInternalServerError)
	wire := serve(t, routes)
	expectKind(t, wire.client(t, profile.ArrSonarr).Reacquire(t.Context(), reacquireRequest()), arr.Delivered)
}

func TestMediaCallsRefuseWhatNamesNothing(t *testing.T) {
	t.Parallel()
	wire := serve(t, nil)
	client := wire.client(t, profile.ArrSonarr)
	for _, request := range []arr.ReacquireRequest{
		{MediaIDs: []int{1}}, {FileID: 1}, {FileID: 1, MediaIDs: []int{0, 2}}, {FileID: -1, MediaIDs: []int{1}},
	} {
		expectKind(t, client.Reacquire(t.Context(), request), arr.Permanent)
	}
	expectKind(t, client.DeleteEpisodeFile(t.Context(), 0), arr.Permanent)
	generic := wire.client(t, "")
	expectKind(t, generic.Reacquire(t.Context(), reacquireRequest()), arr.Permanent)
	expectKind(t, generic.DeleteEpisodeFile(t.Context(), 3), arr.Permanent)
	if _, looked := generic.ImportedFiles(t.Context(), hash); looked.Kind != arr.Permanent {
		t.Errorf("imported files = %+v", looked)
	}
	if got := wire.routesSeen(); len(got) != 0 {
		t.Errorf("requests = %q", got)
	}
}

func TestDeleteEpisodeFileIsIdempotent(t *testing.T) {
	t.Parallel()
	for code, want := range map[int]arr.DeliveryKind{
		http.StatusOK: arr.Delivered, http.StatusNoContent: arr.Delivered, http.StatusNotFound: arr.AlreadyHandled,
		http.StatusForbidden: arr.AuthError, http.StatusTooManyRequests: arr.Retryable,
	} {
		wire := serve(t, map[string]reply{"DELETE /api/v3/moviefile/3": status(code)})
		expectKind(t, wire.client(t, profile.ArrRadarr).DeleteEpisodeFile(t.Context(), 3), want)
	}
}

func TestImportedFilesReadsImportRecords(t *testing.T) {
	t.Parallel()
	for kind, contract := range mediaContracts() {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			imported := func(id int, event, fileID, mediaID string) string {
				return `{"id":` + itoa(id) + `,"downloadId":"` + hash + `","eventType":"` + event + `","` +
					contract.mediaID + `":` + mediaID +
					`,"data":{"FileId":"` + fileID + `","droppedPath":"/dl/a.mkv","importedPath":"/tv/a.mkv"}}`
			}
			wire := serve(t, map[string]reply{"GET " + contract.base + "/history": history(
				imported(9, contract.event, "31", "11"),
				imported(8, "grabbed", "32", "11"),
				imported(7, contract.event, "", "11"),
				imported(6, contract.event, "33", "0"),
			)})
			got, looked := wire.client(t, kind).ImportedFiles(t.Context(), hash)
			want := []arr.ImportedFile{
				{HistoryID: 9, FileID: 31, MediaID: 11, DroppedPath: "/dl/a.mkv", ImportedPath: "/tv/a.mkv"},
			}
			if looked.Kind != arr.Delivered || !slices.Equal(got, want) {
				t.Errorf("imported = %+v, %+v", got, looked)
			}
		})
	}
}

func TestImportedFilesReportsAFailedLookup(t *testing.T) {
	t.Parallel()
	wire := serve(t, map[string]reply{"GET /api/v3/history": status(http.StatusUnauthorized)})
	got, looked := wire.client(t, profile.ArrSonarr).ImportedFiles(t.Context(), hash)
	if len(got) != 0 || looked.Kind != arr.AuthError {
		t.Errorf("imported = %+v, %+v", got, looked)
	}
}
