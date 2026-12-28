package torbox

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/request"
	"github.com/sirrobot01/decypharr/pkg/debrid/common"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
)

const (
	defaultAddPause = 5 * time.Minute
	addOnlyIfCached = "add_only_if_cached"
)

func (tb *Torbox) SubmitMagnet(ctx context.Context, torrent *types.Torrent) (*types.Torrent, error) {
	if wait := tb.addPause.Remaining(); wait > 0 {
		return nil, &request.ThrottledError{RetryAfter: wait}
	}
	if err := tb.requireCached(ctx, torrent); err != nil {
		return nil, err
	}
	data, err := tb.createTorrent(ctx, torrent)
	if err != nil {
		return nil, err
	}
	var added addedTorrent
	for _, item := range data.Data {
		if len(data.Data) == 1 || strings.EqualFold(item.Hash, torrent.InfoHash) {
			added = item
			break
		}
	}
	id := cmp.Or(added.TorrentID, added.ID)
	if id == 0 {
		return nil, tb.missingIDError(ctx, torrent, added.QueuedID, data)
	}
	torrent.ID = strconv.Itoa(id)
	torrent.Debrid = tb.config.Name
	torrent.Added = time.Now()

	return torrent, nil
}

func (tb *Torbox) requireCached(ctx context.Context, torrent *types.Torrent) error {
	if torrent.DownloadUncached || torrent.InfoHash == "" {
		return nil
	}
	available, err := tb.IsAvailable(ctx, []string{torrent.InfoHash})
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err != nil {
		tb.logger.Debug().Err(err).Str("hash", torrent.InfoHash).Msg("Cache check failed, submitting anyway")
		return nil
	}
	if !available[torrent.InfoHash] {
		return fmt.Errorf("torrent %s: %w", torrent.InfoHash, customerror.ErrTorrentNotCached)
	}
	return nil
}

func createTorrentBody(torrent *types.Torrent) (io.Reader, string, error) {
	if !torrent.Magnet.IsTorrent() {
		form := url.Values{"magnet": {torrent.Magnet.Link}}
		if !torrent.DownloadUncached {
			form.Set(addOnlyIfCached, queryTrue)
		}
		return strings.NewReader(form.Encode()), "application/x-www-form-urlencoded", nil
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", cmp.Or(torrent.Filename, torrent.Magnet.Name, "upload")+".torrent")
	if err != nil {
		return nil, "", err
	}
	if _, err = part.Write(torrent.Magnet.File); err != nil {
		return nil, "", err
	}
	if !torrent.DownloadUncached {
		if err = writer.WriteField(addOnlyIfCached, queryTrue); err != nil {
			return nil, "", err
		}
	}
	if err = writer.Close(); err != nil {
		return nil, "", err
	}
	return &body, writer.FormDataContentType(), nil
}

func (tb *Torbox) createTorrent(ctx context.Context, torrent *types.Torrent) (AddMagnetResponse, error) {
	var data AddMagnetResponse
	body, contentType, err := createTorrentBody(torrent)
	if err != nil {
		return data, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tb.Host+"/api/torrents/createtorrent", body)
	if err != nil {
		return data, err
	}
	req.Header.Set("Content-Type", contentType)

	resp, err := tb.submissionClient().DoOnce(req)
	if err != nil {
		return data, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return data, tb.pauseAdds(resp)
	}
	resp.Body = io.NopCloser(io.LimitReader(resp.Body, maxFormResponseBytes))
	decodeErr := request.DecodeJSON(resp, &data)
	if refusal := addRefusal(data); refusal != nil {
		return data, fmt.Errorf("torrent %s: %w", torrent.InfoHash, refusal)
	}
	if !common.IsSuccess(resp.StatusCode) {
		statusErr := fmt.Errorf("torbox API error: Status: %d%s", resp.StatusCode, apiReason(data.Error, data.Detail))
		if resp.StatusCode >= http.StatusInternalServerError {
			return data, customerror.NewProviderStatusError(statusErr, resp.StatusCode)
		}
		return data, statusErr
	}
	if decodeErr != nil && !errors.Is(decodeErr, io.EOF) {
		return data, decodeErr
	}
	if len(data.Data) == 0 {
		return data, fmt.Errorf("error adding torrent%s", apiReason(data.Error, data.Detail))
	}
	return data, nil
}

func addRefusal(data AddMagnetResponse) error {
	switch data.Error {
	case "ACTIVE_LIMIT":
		return fmt.Errorf("torbox: %s: %w", data.Detail, customerror.ErrTooManyActiveDownloads)
	case "DOWNLOAD_TOO_LARGE", "BOZO_TORRENT":
		return fmt.Errorf("torbox: %v: %s: %w", data.Error, data.Detail, customerror.ErrReleaseFailed)
	}
	return nil
}

func (tb *Torbox) pauseAdds(resp *http.Response) error {
	wait := cmp.Or(request.RetryAfter(resp), defaultAddPause)
	if tb.addPause.Trip(wait) {
		tb.logger.Warn().Dur("retry_after", wait).Msg("TorBox add limit reached, pausing torrent adds")
	}
	return &request.ThrottledError{RetryAfter: wait}
}

func (tb *Torbox) missingIDError(
	ctx context.Context,
	torrent *types.Torrent,
	queuedID int,
	data AddMagnetResponse,
) error {
	queued, err := tb.withdrawQueued(ctx, torrent.InfoHash, queuedID)
	if err != nil {
		return err
	}
	if !queued {
		return fmt.Errorf("torbox returned no torrent id for %s%s", torrent.Name, apiReason(data.Error, data.Detail))
	}
	return fmt.Errorf(
		"torbox queued %s instead of starting it: %w", torrent.Name, customerror.ErrTooManyActiveDownloads,
	)
}

// withdrawQueued removes a queued add and reports whether there was one.
// It returns an error wrapping ctx.Err() when ctx ends mid-way, so the caller
// does not read a stopped lookup as "not queued".
func (tb *Torbox) withdrawQueued(ctx context.Context, hash string, queuedID int) (bool, error) {
	if queuedID == 0 {
		found, err := tb.findQueued(ctx, hash)
		if err != nil || found == 0 {
			return false, err
		}
		queuedID = found
	}
	payload := map[string]any{"queued_id": queuedID, "operation": "delete", "type": queueTypeTorrent}
	status, err := tb.doPostJSON(ctx, "/api/queued/controlqueued", payload, nil)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, fmt.Errorf("withdraw queued TorBox add: %w", ctxErr)
	}
	if err != nil || !common.IsSuccess(status) {
		tb.logger.Warn().Err(err).Int("status", status).Str("hash", hash).
			Msg("Failed to withdraw a queued TorBox add")
	}
	return true, nil
}

func (tb *Torbox) findQueued(ctx context.Context, hash string) (int, error) {
	var queued APIResponse[[]struct {
		ID   int    `json:"id"`
		Hash string `json:"hash"`
	}]
	status, err := tb.doGet(ctx, "/api/queued/getqueued", queuedParams(), &queued)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return 0, fmt.Errorf("list TorBox's queue: %w", ctxErr)
	}
	if err != nil || !common.IsSuccess(status) || queued.Data == nil {
		tb.logger.Warn().Err(err).Int("status", status).Str("hash", hash).Msg("Failed to list TorBox's queue")
		return 0, nil
	}
	for _, item := range *queued.Data {
		if strings.EqualFold(item.Hash, hash) {
			return item.ID, nil
		}
	}
	tb.logger.Warn().Str("hash", hash).Msg("TorBox returned no torrent id and has no queued add for it")
	return 0, nil
}
