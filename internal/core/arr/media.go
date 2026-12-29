package arr

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/sirrobot01/decypharr/internal/core/profile"
)

type ReacquireRequest struct {
	FileID   int
	MediaIDs []int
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
	ids := slices.Clone(request.MediaIDs)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if request.FileID <= 0 || len(ids) == 0 || ids[0] <= 0 {
		return permanent("a reacquire needs a file id and positive media ids")
	}
	monitored, looked := c.monitoredEpisodes(ctx, ids)
	if !looked.Done() {
		return looked
	}
	if removed := c.removeFile(ctx, kind, request.FileID); !removed.Done() {
		return removed
	}
	c.monitorAgain(ctx, monitored)
	return c.command(ctx, map[string]any{"name": kind.command, kind.idsField: ids})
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

func (c *Client) monitorAgain(ctx context.Context, ids []int) {
	if len(ids) == 0 {
		return
	}
	result := c.write(ctx, http.MethodPut, c.api("episode", "monitor"),
		map[string]any{"episodeIds": ids, "monitored": true})
	if !result.Done() {
		c.log.Error().Ints("episode_ids", ids).Str("reason", result.Reason).
			Msg("Could not monitor the episodes of a deleted file again; monitor them in the arr")
	}
}
