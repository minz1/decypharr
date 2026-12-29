package debridlink

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"time"

	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/request"
	"github.com/sirrobot01/decypharr/pkg/debrid/common"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
)

const floodPause = time.Hour

func (dl *DebridLink) apiError(client *request.Client, status int, failure errorResponse) error {
	var sentinel error
	switch failure.Error {
	case "floodDetected":
		client.Pause(floodPause)
		dl.logger.Warn().Dur("pause", floodPause).Msg("Debrid-Link flood limit reached, pausing API requests")
		return &request.ThrottledError{RetryAfter: floodPause}
	case "badId":
		sentinel = customerror.ErrTorrentNotFound
	case "maxTorrent", "maxTransfer":
		sentinel = customerror.ErrTooManyActiveDownloads
	case "torrentTooBig", "notAddTorrent":
		sentinel = customerror.ErrReleaseFailed
	case "fileNotAvailable":
		sentinel = customerror.ErrTorrentBlocked
	case "maxData", "maxDataHost", "maxLink", "maxLinkHost":
		sentinel = customerror.ErrTrafficExceeded
	}
	if sentinel != nil {
		return fmt.Errorf("debridlink: %s: %w", failure.Error, sentinel)
	}
	err := fmt.Errorf("debridlink API error %s: %s", failure.Error, failure.Description)
	if !common.IsSuccess(status) {
		return customerror.NewProviderStatusError(err, status)
	}
	return err
}

func (dl *DebridLink) failureError(client *request.Client, resp *http.Response, failure errorResponse) error {
	err := dl.apiError(client, resp.StatusCode, failure)
	if _, throttled := errors.AsType[*request.ThrottledError](err); throttled ||
		resp.StatusCode != http.StatusTooManyRequests {
		return err
	}
	return fmt.Errorf("%w: %w", &request.ThrottledError{RetryAfter: request.RetryAfter(resp)}, err)
}

func (dl *DebridLink) read(client *request.Client, resp *http.Response, out any) (int, error) {
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, err
	}
	var failure errorResponse
	if json.Unmarshal(body, &failure) == nil && failure.Error != "" {
		return resp.StatusCode, dl.failureError(client, resp, failure)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return resp.StatusCode, &request.ThrottledError{RetryAfter: request.RetryAfter(resp)}
	}
	if out == nil || !common.IsSuccess(resp.StatusCode) || resp.StatusCode == http.StatusNoContent {
		return resp.StatusCode, nil
	}
	return resp.StatusCode, json.Unmarshal(body, out)
}

func (dl *DebridLink) remove(ctx context.Context, client *request.Client, endpoint string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, dl.Host+endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	status, err := dl.read(client, resp, nil)
	if err != nil {
		return err
	}
	if !common.IsSuccess(status) {
		return fmt.Errorf("debridlink API error: Status: %d", status)
	}
	return nil
}

func (dl *DebridLink) addRequest(ctx context.Context, t *types.Torrent) (*http.Request, error) {
	encode := encodeMagnetLink
	if t.Magnet.IsTorrent() {
		encode = encodeTorrentFile
	}
	body, contentType, err := encode(t)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, dl.Host+"/seedbox/add", body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	return req, nil
}

func encodeTorrentFile(t *types.Torrent) (*bytes.Buffer, string, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", cmp.Or(t.Filename, t.Magnet.Name, "upload")+".torrent")
	if err != nil {
		return nil, "", err
	}
	if _, err = part.Write(t.Magnet.File); err != nil {
		return nil, "", err
	}
	if err = writer.Close(); err != nil {
		return nil, "", err
	}
	return &body, writer.FormDataContentType(), nil
}

func encodeMagnetLink(t *types.Torrent) (*bytes.Buffer, string, error) {
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(map[string]string{"url": t.Magnet.Link}); err != nil {
		return nil, "", err
	}
	return &body, "application/json", nil
}
