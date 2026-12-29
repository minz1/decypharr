package arr_test

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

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

func reacquireProgress() arr.ReacquireProgress {
	return arr.ReacquireProgress{FileID: 3, MediaIDs: []int{12, 11, 12}}
}

type checkpoints []arr.ReacquireProgress

func (c *checkpoints) request(progress arr.ReacquireProgress) arr.ReacquireRequest {
	return arr.ReacquireRequest{
		Progress: progress,
		Save: func(_ context.Context, kept arr.ReacquireProgress) arr.DeliveryResult {
			*c = append(*c, kept)
			return arr.DeliveryResult{Kind: arr.Delivered}
		},
	}
}

func (c mediaContract) routes(deleteReply, commandReply reply) map[string]reply {
	return map[string]reply{
		"GET " + c.base + "/episode":                  ok(`[{"id":11,"monitored":true},{"id":12,"monitored":false}]`),
		"PUT " + c.base + "/episode/monitor":          status(http.StatusAccepted),
		"DELETE " + c.base + "/" + c.file + "/3":      deleteReply,
		"GET " + c.base + "/command":                  ok("[]"),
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
				var saved checkpoints
				client := wire.client(t, kind)
				expectKind(t, client.Reacquire(t.Context(), saved.request(reacquireProgress())), arr.Delivered)
				contract.expectRepair(t, kind, wire)
			})
		}
	}
}

func (c mediaContract) expectRepair(tb testing.TB, kind profile.ArrType, wire *mockArr) {
	tb.Helper()
	want := []string{
		"DELETE " + c.base + "/" + c.file + "/3",
		"GET " + c.base + "/command",
		"POST " + c.base + "/command",
	}
	seen := wire.requests()
	if kind == profile.ArrSonarr {
		want = []string{"GET /api/v3/episode", want[0], "PUT /api/v3/episode/monitor", want[1], want[2]}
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
		"search down":    {status(http.StatusOK), status(http.StatusServiceUnavailable), arr.Retryable, 3},
		"search missing": {status(http.StatusOK), status(http.StatusNotFound), arr.Retryable, 3},
		"search refused": {status(http.StatusOK), status(http.StatusBadRequest), arr.Permanent, 3},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wire := serve(t, radarr.routes(test.deleted, test.command))
			var saved checkpoints
			client := wire.client(t, profile.ArrRadarr)
			expectKind(t, client.Reacquire(t.Context(), saved.request(reacquireProgress())), test.want)
			if got := wire.routesSeen(); len(got) != test.requests {
				t.Errorf("requests = %q, want %d", got, test.requests)
			}
		})
	}
}

func TestReacquireDeletesNothingItCannotFinishReading(t *testing.T) {
	t.Parallel()
	wire := serve(t, map[string]reply{"GET /api/v3/episode": status(http.StatusServiceUnavailable)})
	var saved checkpoints
	client := wire.client(t, profile.ArrSonarr)
	expectKind(t, client.Reacquire(t.Context(), saved.request(reacquireProgress())), arr.Retryable)
	if got := wire.routesSeen(); len(got) != 1 || len(saved) != 0 {
		t.Errorf("requests = %q, saved %+v", got, saved)
	}
}

func TestReacquireDeletesNothingItCannotRecord(t *testing.T) {
	t.Parallel()
	wire := serve(t, mediaContracts()[profile.ArrSonarr].routes(status(http.StatusOK), status(http.StatusCreated)))
	client := wire.client(t, profile.ArrSonarr)
	request := arr.ReacquireRequest{
		Progress: reacquireProgress(),
		Save: func(context.Context, arr.ReacquireProgress) arr.DeliveryResult {
			return arr.DeliveryResult{Kind: arr.Retryable}
		},
	}
	expectKind(t, client.Reacquire(t.Context(), request), arr.Retryable)
	request.Save = nil
	expectKind(t, client.Reacquire(t.Context(), request), arr.Permanent)
	if got := wire.routesSeen(); !slices.Equal(got, []string{"GET /api/v3/episode"}) {
		t.Errorf("requests = %q", got)
	}
}

func TestAFailedMonitorRestoreRetriesWithoutSearching(t *testing.T) {
	t.Parallel()
	for _, code := range []int{http.StatusInternalServerError, http.StatusBadRequest, http.StatusNotFound} {
		routes := mediaContracts()[profile.ArrSonarr].routes(status(http.StatusOK), status(http.StatusCreated))
		routes["PUT /api/v3/episode/monitor"] = status(code)
		wire := serve(t, routes)
		var saved checkpoints
		client := wire.client(t, profile.ArrSonarr)
		expectKind(t, client.Reacquire(t.Context(), saved.request(reacquireProgress())), arr.Retryable)
		last := saved[len(saved)-1]
		if !last.Deleted || last.MonitoredRestored || slices.Contains(wire.routesSeen(), "POST /api/v3/command") {
			t.Errorf("HTTP %d left %+v after %q", code, last, wire.routesSeen())
		}
	}
}

func TestReacquireRecordsEachStepBeforeTheNext(t *testing.T) {
	t.Parallel()
	routes := mediaContracts()[profile.ArrSonarr].routes(status(http.StatusOK), status(http.StatusCreated))
	routes["GET /api/v3/command"] = ok(`[{"id":41,"name":"EpisodeSearch","status":"completed"}]`)
	wire := serve(t, routes)
	var after []int
	var saved checkpoints
	request := saved.request(reacquireProgress())
	keep := request.Save
	request.Save = func(ctx context.Context, progress arr.ReacquireProgress) arr.DeliveryResult {
		after = append(after, len(wire.routesSeen()))
		return keep(ctx, progress)
	}
	expectKind(t, wire.client(t, profile.ArrSonarr).Reacquire(t.Context(), request), arr.Delivered)
	if !slices.Equal(after, []int{1, 2, 3, 4, 5}) {
		t.Errorf("saved after %v requests: %q", after, wire.routesSeen())
	}
	last := saved[len(saved)-1]
	if !slices.Equal(saved[0].MonitoredIDs, []int{11}) || !last.Deleted || !last.MonitoredRestored ||
		!last.SearchPrepared || last.BaselineCommandID != 41 || !last.SearchSubmitted {
		t.Errorf("saved %+v", saved)
	}
}

func TestReacquireConfirmsBeforeDeleting(t *testing.T) {
	t.Parallel()
	wire := serve(t, mediaContracts()[profile.ArrSonarr].routes(status(http.StatusOK), status(http.StatusCreated)))
	var saved checkpoints
	request := saved.request(reacquireProgress())
	request.Confirm = func(context.Context, arr.ReacquireProgress) arr.DeliveryResult {
		return arr.DeliveryResult{Kind: arr.Withdrawn, Reason: "recovered"}
	}
	expectKind(t, wire.client(t, profile.ArrSonarr).Reacquire(t.Context(), request), arr.Withdrawn)
	if got := wire.routesSeen(); !slices.Equal(got, []string{"GET /api/v3/episode"}) {
		t.Errorf("requests = %q, want no delete after withdrawal", got)
	}
}

func TestAReplayedSearchIsSubmittedOnce(t *testing.T) {
	t.Parallel()
	skewed := time.Now().UTC().Add(-24 * time.Hour)
	command := func(id, name, state, ids string, queued time.Time) string {
		return `{"id":` + id + `,"name":"` + name + `","status":"` + state + `","queued":"` +
			queued.Format(time.RFC3339) + `","body":{"episodeIds":` + ids + `}}`
	}
	for name, test := range map[string]struct {
		commands string
		posted   bool
	}{
		"queued":         {command("11", "EpisodeSearch", "queued", "[12,11]", time.Now().UTC()), false},
		"completed":      {command("11", "episodesearch", "completed", "[11,12]", time.Now().UTC()), false},
		"clock skew":     {command("11", "EpisodeSearch", "completed", "[11,12]", skewed), false},
		"nothing listed": {"", true},
		"failed":         {command("11", "EpisodeSearch", "failed", "[11,12]", time.Now().UTC()), true},
		"other episodes": {command("11", "EpisodeSearch", "queued", "[11]", time.Now().UTC()), true},
		"another search": {command("11", "MoviesSearch", "queued", "[11,12]", time.Now().UTC()), true},
		"pre-delete id":  {command("10", "EpisodeSearch", "completed", "[11,12]", time.Now().UTC()), true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			routes := mediaContracts()[profile.ArrSonarr].routes(status(http.StatusOK), status(http.StatusCreated))
			routes["GET /api/v3/command"] = ok("[" + test.commands + "]")
			wire := serve(t, routes)
			progress := arr.ReacquireProgress{
				FileID: 3, MediaIDs: []int{11, 12}, Prepared: true, Deleted: true, MonitoredRestored: true,
				BaselineCommandID: 10, SearchPrepared: true,
			}
			var saved checkpoints
			client := wire.client(t, profile.ArrSonarr)
			expectKind(t, client.Reacquire(t.Context(), saved.request(progress)), arr.Delivered)
			want := []string{"GET /api/v3/command"}
			if test.posted {
				want = append(want, "POST /api/v3/command")
			}
			if got := wire.routesSeen(); !slices.Equal(got, want) || !saved[len(saved)-1].SearchSubmitted {
				t.Errorf("requests = %q, saved %+v", got, saved)
			}
			progress.SearchSubmitted = true
			expectKind(t, client.Reacquire(t.Context(), saved.request(progress)), arr.Delivered)
			if got := wire.routesSeen(); len(got) != len(want) {
				t.Errorf("a submitted search was asked about again: %q", got)
			}
		})
	}
}

func TestMediaCallsRefuseWhatNamesNothing(t *testing.T) {
	t.Parallel()
	wire := serve(t, nil)
	client := wire.client(t, profile.ArrSonarr)
	var saved checkpoints
	for _, progress := range []arr.ReacquireProgress{
		{MediaIDs: []int{1}}, {FileID: 1}, {FileID: 1, MediaIDs: []int{0, 2}}, {FileID: -1, MediaIDs: []int{1}},
	} {
		expectKind(t, client.Reacquire(t.Context(), saved.request(progress)), arr.Permanent)
	}
	expectKind(t, client.DeleteEpisodeFile(t.Context(), 0), arr.Permanent)
	generic := wire.client(t, "")
	expectKind(t, generic.Reacquire(t.Context(), saved.request(reacquireProgress())), arr.Permanent)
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
