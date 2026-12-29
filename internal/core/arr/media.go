package arr

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/profile"
)

const commandClockSkew = time.Minute

type ReacquireProgress struct {
	FileID            int       `json:"file_id"`
	MediaIDs          []int     `json:"media_ids"`
	MonitoredIDs      []int     `json:"monitored_episode_ids,omitempty"`
	Prepared          bool      `json:"prepared"`
	Deleted           bool      `json:"deleted"`
	MonitoredRestored bool      `json:"monitored_restored"`
	SearchStartedAt   time.Time `json:"search_started_at"`
	SearchSubmitted   bool      `json:"search_submitted"`
}

type ReacquireRequest struct {
	Progress ReacquireProgress
	Save     func(context.Context, ReacquireProgress) DeliveryResult
}

type mediaKind struct {
	fileResource string
	command      string
	idsField     string
	importEvent  string
	mediaID      func(historyRecord) int
}

func kindOf(arrType profile.ArrType) (mediaKind, bool) {
	const imported = "downloadFolderImported"
	switch arrType {
	case profile.ArrSonarr:
		return mediaKind{
			"episodefile", "EpisodeSearch", "episodeIds", imported,
			func(r historyRecord) int { return r.EpisodeID },
		}, true
	case profile.ArrRadarr:
		return mediaKind{
			"moviefile", "MoviesSearch", "movieIds", imported,
			func(r historyRecord) int { return r.MovieID },
		}, true
	case profile.ArrLidarr:
		return mediaKind{
			"trackfile", "AlbumSearch", "albumIds", "trackFileImported",
			func(r historyRecord) int { return r.AlbumID },
		}, true
	case profile.ArrReadarr:
		return mediaKind{
			"bookfile", "BookSearch", "bookIds", "bookFileImported",
			func(r historyRecord) int { return r.BookID },
		}, true
	}
	return mediaKind{}, false
}

func (c *Client) Reacquire(ctx context.Context, request ReacquireRequest) DeliveryResult {
	kind, known := kindOf(c.kind)
	if !known {
		return permanent("reacquire is unsupported for arr type " + string(c.kind))
	}
	run := &repair{client: c, kind: kind, progress: request.Progress, save: request.Save}
	ids := slices.Clone(run.progress.MediaIDs)
	slices.Sort(ids)
	run.progress.MediaIDs = slices.Compact(ids)
	if run.progress.FileID <= 0 || len(ids) == 0 || run.progress.MediaIDs[0] <= 0 {
		return permanent("a reacquire needs a file id and positive media ids")
	}
	if run.save == nil {
		return permanent("a reacquire needs somewhere to record its progress")
	}
	for _, step := range []func(context.Context) DeliveryResult{run.prepare, run.remove, run.restore, run.search} {
		if result := step(ctx); !result.Done() {
			return result
		}
	}
	return DeliveryResult{Kind: Delivered, Reason: "the file is deleted and a search is submitted"}
}

type repair struct {
	client   *Client
	kind     mediaKind
	progress ReacquireProgress
	save     func(context.Context, ReacquireProgress) DeliveryResult
}

func finished() DeliveryResult { return DeliveryResult{Kind: Delivered} }

func (r *repair) prepare(ctx context.Context) DeliveryResult {
	if r.progress.Prepared {
		return finished()
	}
	monitored, looked := r.client.monitoredEpisodes(ctx, r.progress.MediaIDs)
	if !looked.Done() {
		return looked
	}
	r.progress.MonitoredIDs, r.progress.Prepared = monitored, true
	return r.save(ctx, r.progress)
}

func (r *repair) remove(ctx context.Context) DeliveryResult {
	if r.progress.Deleted {
		return finished()
	}
	if removed := r.client.removeFile(ctx, r.kind, r.progress.FileID); !removed.Done() {
		return removed
	}
	r.progress.Deleted = true
	return r.save(ctx, r.progress)
}

func (r *repair) restore(ctx context.Context) DeliveryResult {
	if r.progress.MonitoredRestored {
		return finished()
	}
	if restored := r.client.RestoreMonitoring(ctx, r.progress.MonitoredIDs); !restored.Done() {
		return restored
	}
	r.progress.MonitoredRestored = true
	return r.save(ctx, r.progress)
}

func (r *repair) search(ctx context.Context) DeliveryResult {
	if r.progress.SearchSubmitted {
		return finished()
	}
	if !r.progress.SearchStartedAt.IsZero() {
		found, looked := r.client.searched(ctx, r.kind, r.progress)
		if !looked.Done() {
			return looked
		}
		if found {
			r.progress.SearchSubmitted = true
			return r.save(ctx, r.progress)
		}
	}
	r.progress.SearchStartedAt = time.Now().UTC()
	if saved := r.save(ctx, r.progress); !saved.Done() {
		return saved
	}
	payload := map[string]any{"name": r.kind.command, r.kind.idsField: r.progress.MediaIDs}
	if submitted := r.client.command(ctx, payload); !submitted.Done() {
		return submitted
	}
	r.progress.SearchSubmitted = true
	return r.save(ctx, r.progress)
}

func (c *Client) RestoreMonitoring(ctx context.Context, episodeIDs []int) DeliveryResult {
	if len(episodeIDs) == 0 {
		return finished()
	}
	result := c.write(ctx, http.MethodPut, c.api("episode", "monitor"),
		map[string]any{"episodeIds": episodeIDs, "monitored": true})
	if !result.Done() && result.Kind != AuthError {
		result.Kind = Retryable
	}
	return result
}

type arrCommand struct {
	Name   string                     `json:"name"`
	Status string                     `json:"status"`
	Queued time.Time                  `json:"queued"`
	Body   map[string]json.RawMessage `json:"body"`
}

func (c *Client) searched(ctx context.Context, kind mediaKind, progress ReacquireProgress) (bool, DeliveryResult) {
	var commands []arrCommand
	looked := c.read(ctx, c.api("command"), nil, &commands)
	found := slices.ContainsFunc(commands, func(sent arrCommand) bool {
		var ids []int
		switch strings.ToLower(sent.Status) {
		case "failed", "aborted", "cancelled", "orphaned":
			return false
		}
		if !strings.EqualFold(sent.Name, kind.command) || json.Unmarshal(sent.Body[kind.idsField], &ids) != nil {
			return false
		}
		slices.Sort(ids)
		recent := sent.Queued.IsZero() || !sent.Queued.Before(progress.SearchStartedAt.Add(-commandClockSkew))
		return recent && slices.Equal(slices.Compact(ids), progress.MediaIDs)
	})
	return found, looked
}

func (c *Client) DeleteEpisodeFile(ctx context.Context, fileID int) DeliveryResult {
	kind, known := kindOf(c.kind)
	if !known || fileID <= 0 {
		return permanent("no media file to delete for this arr type and file id")
	}
	return c.removeFile(ctx, kind, fileID)
}

func (c *Client) RefreshMonitoredDownloads(ctx context.Context) DeliveryResult {
	return c.command(ctx, map[string]any{"name": "RefreshMonitoredDownloads"})
}

func (c *Client) command(ctx context.Context, payload map[string]any) DeliveryResult {
	return c.write(ctx, http.MethodPost, c.api("command"), payload)
}

func (c *Client) removeFile(ctx context.Context, kind mediaKind, fileID int) DeliveryResult {
	path := c.api(kind.fileResource, strconv.Itoa(fileID))
	return c.write(ctx, http.MethodDelete, path, nil).goneIsHandled()
}

func (c *Client) monitoredEpisodes(ctx context.Context, ids []int) ([]int, DeliveryResult) {
	if c.kind != profile.ArrSonarr {
		return nil, DeliveryResult{Kind: Delivered}
	}
	query := url.Values{}
	for _, id := range ids {
		query.Add("episodeIds", strconv.Itoa(id))
	}
	var episodes []struct {
		ID        int  `json:"id"`
		Monitored bool `json:"monitored"`
	}
	result := c.read(ctx, c.api("episode"), query, &episodes)
	var out []int
	for _, episode := range episodes {
		if episode.Monitored && slices.Contains(ids, episode.ID) {
			out = append(out, episode.ID)
		}
	}
	return out, result
}
