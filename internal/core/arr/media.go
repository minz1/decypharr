package arr

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/profile"
)

type ReacquireProgress struct {
	FileID            int   `json:"file_id"`
	MediaIDs          []int `json:"media_ids"`
	MonitoredIDs      []int `json:"monitored_episode_ids,omitempty"`
	Prepared          bool  `json:"prepared"`
	Deleted           bool  `json:"deleted"`
	MonitoredRestored bool  `json:"monitored_restored"`
	BaselineCommandID int   `json:"baseline_command_id,omitempty"`
	SearchPrepared    bool  `json:"search_prepared,omitempty"`
	SearchSubmitted   bool  `json:"search_submitted"`
}

type ReacquireRequest struct {
	Progress ReacquireProgress
	Save     func(context.Context, ReacquireProgress) DeliveryResult
	Confirm  func(context.Context, ReacquireProgress) DeliveryResult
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
	run := &repair{client: c, kind: kind, progress: request.Progress, save: request.Save, confirm: request.Confirm}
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
	confirm  func(context.Context, ReacquireProgress) DeliveryResult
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
	if r.confirm != nil {
		if ok := r.confirm(ctx, r.progress); !ok.Done() {
			return ok
		}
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
	commands, looked := r.client.commands(ctx)
	if !looked.Done() {
		return looked
	}
	if r.progress.SearchPrepared {
		if hasMatchingCommand(commands, r.kind, r.progress) {
			r.progress.SearchSubmitted = true
			return r.save(ctx, r.progress)
		}
	} else {
		maxID := 0
		for _, cmd := range commands {
			if cmd.ID > maxID {
				maxID = cmd.ID
			}
		}
		r.progress.BaselineCommandID = maxID
		r.progress.SearchPrepared = true
		if saved := r.save(ctx, r.progress); !saved.Done() {
			return saved
		}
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
	ID     int                        `json:"id"`
	Name   string                     `json:"name"`
	Status string                     `json:"status"`
	Body   map[string]json.RawMessage `json:"body"`
}

func (c *Client) commands(ctx context.Context) ([]arrCommand, DeliveryResult) {
	var commands []arrCommand
	looked := c.read(ctx, c.api("command"), nil, &commands)
	return commands, looked
}

func hasMatchingCommand(commands []arrCommand, kind mediaKind, progress ReacquireProgress) bool {
	return slices.ContainsFunc(commands, func(sent arrCommand) bool {
		if sent.ID <= progress.BaselineCommandID {
			return false
		}
		var ids []int
		switch strings.ToLower(sent.Status) {
		case "failed", "aborted", "cancelled", "orphaned":
			return false
		}
		if !strings.EqualFold(sent.Name, kind.command) || json.Unmarshal(sent.Body[kind.idsField], &ids) != nil {
			return false
		}
		slices.Sort(ids)
		return slices.Equal(slices.Compact(ids), progress.MediaIDs)
	})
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
