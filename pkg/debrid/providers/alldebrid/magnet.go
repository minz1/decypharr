package alldebrid

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/request"
	"github.com/sirrobot01/decypharr/pkg/debrid/common"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
)

const magnetFilesBatchSize = 100

func (ad *AllDebrid) postForm(
	ctx context.Context,
	client *request.Client,
	endpoint string,
	form url.Values,
	result any,
) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ad.Host+endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return common.DoJSON(client, req, result)
}

func (ad *AllDebrid) loadMagnetFiles(ctx context.Context, torrents []*types.Torrent) error {
	byID := make(map[string]*types.Torrent, len(torrents))
	ids := make([]string, 0, len(torrents))
	for _, t := range torrents {
		byID[t.ID] = t
		ids = append(ids, t.ID)
	}
	for batch := range slices.Chunk(ids, magnetFilesBatchSize) {
		var res magnetFilesResponse
		status, err := ad.postForm(ctx, ad.client, "/magnet/files", url.Values{"id[]": batch}, &res)
		if err != nil {
			return fmt.Errorf("get AllDebrid magnet files: %w", err)
		}
		if !common.IsSuccess(status) {
			return customerror.NewProviderStatusError(
				fmt.Errorf("get AllDebrid magnet files: Status: %d", status), status)
		}
		if envelopeErr := envelopeError(res.Status, res.Error); envelopeErr != nil {
			return fmt.Errorf("get AllDebrid magnet files: %w", envelopeErr)
		}
		for _, magnet := range res.Data.Magnets {
			if t, ok := byID[magnet.ID.String()]; ok && magnet.Error == nil {
				index := -1
				t.Files = ad.flattenFiles(t.ID, magnet.Files, "", &index)
			}
		}
	}
	return nil
}

func envelopeError(status string, e *errorResponse) error {
	switch {
	case status == statusSuccess:
		return nil
	case e == nil:
		return fmt.Errorf("alldebrid API error: status %q", status)
	case e.Code == "MAGNET_INVALID_ID":
		return fmt.Errorf("alldebrid: %s: %w", e.Message, customerror.ErrTorrentNotFound)
	default:
		return fmt.Errorf("alldebrid API error: %s: %s", e.Code, e.Message)
	}
}

func uploadError(e *errorResponse) error {
	switch e.Code {
	case "MAGNET_TOO_MANY_ACTIVE", "MAGNET_TOO_MANY":
		return fmt.Errorf("alldebrid: %s: %w", e.Message, customerror.ErrTooManyActiveDownloads)
	case "MAGNET_INVALID_URI", "MAGNET_INVALID_FILE", "MAGNET_TOO_LARGE", "MAGNET_MAGNET_TOO_BIG":
		return fmt.Errorf("alldebrid refused the torrent: %s: %w", e.Message, customerror.ErrReleaseFailed)
	default:
		return fmt.Errorf("alldebrid API error %s: %s", e.Code, e.Message)
	}
}

func isDeadLink(code string) bool {
	return code == "LINK_DOWN" || code == "LINK_IS_MISSING"
}

func isQuietSwarm(statusCode int) bool {
	return statusCode == allDebridNoPeerStatusCode || statusCode == allDebridDeadStatusCode
}

func magnetStatus(data magnetInfo) types.TorrentStatus {
	if observeMagnet(data).Phase == types.PhaseFinalizing {
		return types.TorrentStatusDownloading
	}
	return getAlldebridStatus(data.StatusCode)
}

func magnetLinksReady(files []MagnetFile) bool {
	if len(files) == 0 {
		return false
	}
	for _, f := range files {
		switch {
		case f.Elements != nil:
			if !magnetLinksReady(f.Elements) {
				return false
			}
		case f.Link == "":
			return false
		}
	}
	return true
}

func magnetAdded(magnet magnetInfo) time.Time {
	return time.Unix(cmp.Or(magnet.CompletionDate, magnet.UploadDate), 0)
}
