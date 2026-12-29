package arr

import (
	"context"
	"encoding/hex"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
)

const (
	eventGrabbed        = "grabbed"
	eventDownloadFailed = "downloadFailed"
	historyPageSize     = 100
	maxHistoryPages     = 50
)

type FailGrabRequest struct {
	DownloadID string
	Verdict    outcome.ReleaseVerdict
	Confirm    func(context.Context) DeliveryResult
}

type ImportedFile struct {
	HistoryID    int
	FileID       int
	MediaID      int
	DroppedPath  string
	ImportedPath string
}

type historyRecord struct {
	ID         int               `json:"id"`
	DownloadID string            `json:"downloadId"`
	EventType  string            `json:"eventType"`
	EpisodeID  int               `json:"episodeId"`
	MovieID    int               `json:"movieId"`
	AlbumID    int               `json:"albumId"`
	BookID     int               `json:"bookId"`
	Data       map[string]string `json:"data"`
}

type historyPage struct {
	TotalRecords int             `json:"totalRecords"`
	Records      []historyRecord `json:"records"`
}

func (r historyRecord) value(key string) string {
	for name, value := range r.Data {
		if strings.EqualFold(name, key) {
			return value
		}
	}
	return ""
}

func (c *Client) FailGrab(ctx context.Context, request FailGrabRequest) DeliveryResult {
	if !AuthorizesBlocklist(request.Verdict) {
		return permanent("no verdict authorizes a blocklist")
	}
	if request.Confirm == nil {
		return permanent("nothing confirms that the blocklist is still wanted")
	}
	records, looked := c.history(ctx, request.DownloadID)
	if !looked.Done() {
		return looked
	}
	grabbed, failed := latest(records, eventGrabbed), latest(records, eventDownloadFailed)
	switch {
	case failed > grabbed:
		return DeliveryResult{Kind: AlreadyHandled, Reason: "the arr already marked the download failed"}
	case grabbed == 0:
		return retryable("the arr history holds no grab of this download yet")
	}
	if confirmed := request.Confirm(ctx); !confirmed.Done() {
		return confirmed
	}
	path := c.api("history", "failed", strconv.Itoa(grabbed))
	return c.write(ctx, http.MethodPost, path, nil).goneIsHandled()
}

func (c *Client) ImportedFiles(ctx context.Context, downloadID string) ([]ImportedFile, DeliveryResult) {
	kind, known := kindOf(c.kind)
	if !known {
		return nil, permanent("imported files are unknown for arr type " + string(c.kind))
	}
	records, looked := c.history(ctx, downloadID)
	if !looked.Done() {
		return nil, looked
	}
	var out []ImportedFile
	for _, record := range records {
		if !strings.EqualFold(record.EventType, kind.importEvent) {
			continue
		}
		fileID, err := strconv.Atoi(record.value("fileId"))
		if err != nil || fileID <= 0 || kind.mediaID(record) <= 0 {
			continue
		}
		out = append(out, ImportedFile{
			HistoryID: record.ID, FileID: fileID, MediaID: kind.mediaID(record),
			DroppedPath: record.value("droppedPath"), ImportedPath: record.value("importedPath"),
		})
	}
	return out, looked
}

func (c *Client) history(ctx context.Context, downloadID string) ([]historyRecord, DeliveryResult) {
	given := strings.TrimSpace(downloadID)
	if given == "" {
		return nil, permanent("no download id")
	}
	forms := []string{storedForm(given)}
	if forms[0] != given {
		forms = append(forms, given)
	}
	var (
		records []historyRecord
		result  DeliveryResult
	)
	for _, form := range forms {
		records, result = c.historyOf(ctx, form)
		if !result.Done() || len(records) > 0 {
			break
		}
	}
	return records, result
}

func (c *Client) historyOf(ctx context.Context, downloadID string) ([]historyRecord, DeliveryResult) {
	var (
		out    []historyRecord
		result DeliveryResult
	)
	fetched := 0
	for page := 1; page <= maxHistoryPages; page++ {
		var got historyPage
		result = c.read(ctx, c.api("history"), url.Values{
			"downloadId":    {downloadID},
			"page":          {strconv.Itoa(page)},
			"pageSize":      {strconv.Itoa(historyPageSize)},
			"sortKey":       {"date"},
			"sortDirection": {"descending"},
		}, &got)
		if !result.Done() {
			return nil, result
		}
		fetched += len(got.Records)
		out = append(out, slices.DeleteFunc(got.Records, func(record historyRecord) bool {
			return !strings.EqualFold(record.DownloadID, downloadID)
		})...)
		if len(got.Records) == 0 || fetched >= got.TotalRecords {
			break
		}
	}
	return out, result
}

func storedForm(downloadID string) string {
	if _, err := hex.DecodeString(downloadID); err == nil {
		return strings.ToUpper(downloadID)
	}
	return downloadID
}

func latest(records []historyRecord, eventType string) int {
	id := 0
	for _, record := range records {
		if strings.EqualFold(record.EventType, eventType) {
			id = max(id, record.ID)
		}
	}
	return id
}
