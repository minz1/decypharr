package alldebrid

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"go.uber.org/ratelimit"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/request"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/debrid/account"
	"github.com/sirrobot01/decypharr/pkg/debrid/common"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
)

const (
	allDebridNoPeerStatusCode = 7
	allDebridDeadStatusCode   = 15
	profileCacheTTL           = time.Hour
	planFree                  = "free"
	// allDebridReadyStatusCode is the magnet status code of a finished download.
	allDebridReadyStatusCode       = 4
	allDebridFirstFailedStatusCode = 5
	// repairRetries bounds retries of repair-time link checks.
	repairRetries = 4
	// defaultLinkExpiry applies when auto_expire_links_after is unset.
	defaultLinkExpiry = 48 * time.Hour
	percent           = 100
	statusSuccess     = "success"
	magnetStatusPath  = "/magnet/status"
)

type AllDebrid struct {
	Host                  string `json:"host"`
	StatusHost            string
	APIKey                string
	accountsManager       *account.Manager
	autoExpiresLinksAfter time.Duration
	noPeerRetryBackoff    []time.Duration
	client                *request.Client
	repairClient          *request.Client
	profile               types.ProfileCache
	logger                zerolog.Logger
	options               types.ProviderOptions
	config                config.Debrid
}

func New(dc config.Debrid, ratelimits map[string]ratelimit.Limiter, options types.ProviderOptions) (*AllDebrid, error) {
	headers := map[string]string{
		"Authorization": fmt.Sprintf("Bearer %s", dc.APIKey),
	}
	if dc.UserAgent != "" {
		headers["User-Agent"] = dc.UserAgent
	}
	_log := options.Logger

	accounts := account.NewManager(dc, options, ratelimits["download"])
	throttle := accounts.Throttle(dc.APIKey)

	opts := []request.ClientOption{
		request.WithHeaders(headers),
		request.WithRateLimiter(ratelimits["main"]),
		request.WithThrottle(throttle),
		request.WithMaxRetries(options.Retries),
		request.WithRetryableStatus(http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable),
	}
	if dc.Proxy != "" {
		opts = append(opts, request.WithProxy(dc.Proxy))
	}
	repairOpts := []request.ClientOption{
		request.WithHeaders(headers),
		request.WithRateLimiter(ratelimits["repair"]),
		request.WithThrottle(throttle),
		request.WithMaxRetries(repairRetries),
		request.WithRetryableStatus(http.StatusTooManyRequests, http.StatusServiceUnavailable),
	}
	if dc.Proxy != "" {
		repairOpts = append(repairOpts, request.WithProxy(dc.Proxy))
	}

	autoExpiresLinksAfter, err := utils.ParseDuration(dc.AutoExpireLinksAfter)
	if autoExpiresLinksAfter == 0 || err != nil {
		autoExpiresLinksAfter = defaultLinkExpiry
	}
	ad := &AllDebrid{
		Host:                  "https://api.alldebrid.com/v4",
		StatusHost:            "https://api.alldebrid.com/v4.1",
		APIKey:                dc.APIKey,
		accountsManager:       accounts,
		options:               options,
		autoExpiresLinksAfter: autoExpiresLinksAfter,
		noPeerRetryBackoff:    defaultNoPeerRetryBackoff(),
		client:                request.New(_log, options.TLSConfig, opts...),
		repairClient:          request.New(_log, options.TLSConfig, repairOpts...),
		logger:                _log,
		config:                dc,
	}
	return ad, nil
}

func (ad *AllDebrid) Config() config.Debrid {
	return ad.config
}

func (ad *AllDebrid) Logger() zerolog.Logger {
	return ad.logger
}

// doRequest performs a GET request and unmarshals the response.
func (ad *AllDebrid) doRequest(
	ctx context.Context,
	client *request.Client,
	endpoint string,
	queryParams map[string]string,
	result any,
) (int, error) {
	host := ad.Host
	if endpoint == magnetStatusPath {
		host = cmp.Or(ad.StatusHost, ad.Host)
	}
	u, err := url.Parse(host + endpoint)
	if err != nil {
		return 0, err
	}

	if queryParams != nil {
		q := u.Query()
		for k, v := range queryParams {
			q.Set(k, v)
		}
		u.RawQuery = q.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, err
	}
	return common.DoJSON(client, req, result)
}

func (ad *AllDebrid) IsAvailable(ctx context.Context, _ []string) (map[string]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, types.ErrAvailabilityUnsupported
}

func (ad *AllDebrid) doPostFile(ctx context.Context, endpoint string, fileData []byte, result any) (int, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("files[]", "torrent.torrent")
	if err != nil {
		return 0, err
	}
	if _, err = part.Write(fileData); err != nil {
		return 0, err
	}
	if err = writer.Close(); err != nil {
		return 0, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ad.Host+endpoint, &body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	return common.DoJSON(ad.client, req, result)
}

func (ad *AllDebrid) SubmitMagnet(ctx context.Context, torrent *types.Torrent) (*types.Torrent, error) {
	if torrent.Magnet.IsTorrent() {
		return ad.addTorrentFile(ctx, torrent)
	}
	return ad.addMagnetLink(ctx, torrent)
}

func (ad *AllDebrid) addTorrentFile(ctx context.Context, torrent *types.Torrent) (*types.Torrent, error) {
	var data UploadFileResponse

	status, err := ad.doPostFile(ctx, "/magnet/upload/file", torrent.Magnet.File, &data)
	if err != nil {
		return nil, err
	}

	if !common.IsSuccess(status) {
		return nil, fmt.Errorf("alldebrid API error: Status: %d", status)
	}
	if data.Error != nil {
		return nil, uploadError(data.Error)
	}

	files := data.Data.Files
	if len(files) == 0 {
		return nil, fmt.Errorf("error adding torrent file: no files returned")
	}
	f := files[0]
	if f.Error != nil {
		return nil, uploadError(f.Error)
	}
	return ad.accepted(torrent, f.ID), nil
}

func (ad *AllDebrid) addMagnetLink(ctx context.Context, torrent *types.Torrent) (*types.Torrent, error) {
	var data UploadMagnetResponse

	form := url.Values{"magnets[]": {torrent.Magnet.Link}}
	status, err := ad.postForm(ctx, ad.client, "/magnet/upload", form, &data)
	if err != nil {
		return nil, err
	}

	if !common.IsSuccess(status) {
		return nil, fmt.Errorf("alldebrid API error: Status: %d", status)
	}
	if data.Error != nil {
		return nil, uploadError(data.Error)
	}

	magnets := data.Data.Magnets
	if len(magnets) == 0 {
		return nil, fmt.Errorf("error adding torrent. No magnets returned")
	}
	magnet := magnets[0]
	if magnet.Error != nil {
		return nil, uploadError(magnet.Error)
	}
	return ad.accepted(torrent, magnet.ID), nil
}

func (ad *AllDebrid) accepted(torrent *types.Torrent, id int) *types.Torrent {
	torrent.ID = strconv.Itoa(id)
	torrent.Debrid = ad.config.Name
	torrent.Added = time.Now()
	return torrent
}

func getAlldebridStatus(statusCode int) types.TorrentStatus {
	switch {
	case statusCode == allDebridReadyStatusCode:
		return types.TorrentStatusDownloaded
	case statusCode >= 0 && statusCode <= 3, isQuietSwarm(statusCode):
		return types.TorrentStatusDownloading
	default:
		return types.TorrentStatusError
	}
}

func (ad *AllDebrid) flattenFiles(
	torrentID string,
	files []MagnetFile,
	parentPath string,
	index *int,
) map[string]types.File {
	result := make(map[string]types.File)

	for _, f := range files {
		name := types.SafeFilePath(f.Name, strconv.Itoa(*index+1))
		currentPath := name
		if parentPath != "" {
			currentPath = filepath.Join(parentPath, name)
		}

		if f.Elements != nil {
			subFiles := ad.flattenFiles(torrentID, f.Elements, currentPath, index)
			for k, v := range subFiles {
				if _, ok := result[k]; ok {
					result[v.Path] = v
				} else {
					result[k] = v
				}
			}
		} else {
			fileName := path.Base(name)

			if err := ad.options.FileAllowed(f.Name, f.Size); err != nil {
				continue
			}

			*index++
			file := types.File{
				TorrentID: torrentID,
				ID:        strconv.Itoa(*index),
				Name:      fileName,
				Size:      f.Size,
				Path:      currentPath,
				Link:      f.Link,
			}
			result[file.Name] = file
		}
	}

	return result
}

func (ad *AllDebrid) GetTorrent(ctx context.Context, torrentID string) (*types.Torrent, error) {
	var res TorrentInfoResponse

	httpStatus, err := ad.doRequest(
		ctx,
		ad.client,
		magnetStatusPath,
		map[string]string{"id": torrentID},
		&res,
	)
	if err != nil {
		return nil, err
	}

	if !common.IsSuccess(httpStatus) {
		return nil, fmt.Errorf("alldebrid API error: Status: %d", httpStatus)
	}

	if envelopeErr := envelopeError(res.Status, res.Error); envelopeErr != nil {
		return nil, envelopeErr
	}
	data, err := findMagnet(res.Data.Magnets, torrentID)
	if err != nil {
		return nil, err
	}
	status := magnetStatus(data)
	name := types.SafeName(data.Filename, strconv.Itoa(data.ID))
	t := &types.Torrent{
		ID:               strconv.Itoa(data.ID),
		Name:             name,
		Status:           status,
		Filename:         name,
		OriginalFilename: name,
		Files:            make(map[string]types.File),
		InfoHash:         data.Hash,
		Debrid:           ad.config.Name,
		Added:            magnetAdded(data),
	}
	t.Bytes = data.Size
	t.Seeders = data.Seeders
	if status == types.TorrentStatusDownloaded {
		t.Progress = 100
		index := -1
		files := ad.flattenFiles(t.ID, data.Files, "", &index)
		t.Files = files
	} else {
		if data.Size > 0 {
			t.Progress = float64(data.Downloaded) / float64(data.Size) * percent
		}
		t.Speed = data.DownloadSpeed
	}
	return t, nil
}

func (ad *AllDebrid) updateTorrent(ctx context.Context, t *types.Torrent) (magnetInfo, error) {
	var res TorrentInfoResponse

	httpStatus, err := ad.doRequest(
		ctx,
		ad.client,
		magnetStatusPath,
		map[string]string{"id": t.ID},
		&res,
	)
	if err != nil {
		return magnetInfo{}, err
	}

	if !common.IsSuccess(httpStatus) {
		return magnetInfo{}, customerror.NewProviderStatusError(
			fmt.Errorf("alldebrid API error: Status: %d", httpStatus),
			httpStatus,
		)
	}
	if envelopeErr := envelopeError(res.Status, res.Error); envelopeErr != nil {
		return magnetInfo{}, envelopeErr
	}

	data, err := findMagnet(res.Data.Magnets, t.ID)
	if err != nil {
		return magnetInfo{}, err
	}
	status := magnetStatus(data)
	name := types.SafeName(data.Filename, strconv.Itoa(data.ID))
	t.Name = name
	t.Status = status
	t.Filename = name
	t.OriginalFilename = name
	t.Debrid = ad.config.Name
	t.Bytes = data.Size
	t.Seeders = data.Seeders
	if data.Hash != "" {
		t.InfoHash = data.Hash
	}
	t.Added = magnetAdded(data)
	if status == types.TorrentStatusDownloaded {
		t.Progress = 100
		index := -1
		files := ad.flattenFiles(t.ID, data.Files, "", &index)
		t.Files = files
	} else {
		if data.Size > 0 {
			t.Progress = float64(data.Downloaded) / float64(data.Size) * percent
		}
		t.Speed = data.DownloadSpeed
	}
	return data, nil
}

func (ad *AllDebrid) UpdateTorrent(ctx context.Context, t *types.Torrent) error {
	_, err := ad.updateTorrent(ctx, t)
	return err
}

func findMagnet(magnets Magnets, torrentID string) (magnetInfo, error) {
	for _, magnet := range magnets {
		if strconv.Itoa(magnet.ID) == torrentID {
			return magnet, nil
		}
	}

	return magnetInfo{}, customerror.ErrTorrentNotFound
}

func (ad *AllDebrid) CheckStatus(ctx context.Context, torrent *types.Torrent) (*types.Torrent, error) {
	if torrent == nil {
		return nil, fmt.Errorf("torrent is required")
	}

	data, err := ad.updateTorrent(ctx, torrent)
	if err != nil {
		return torrent, err
	}

	if isQuietSwarm(data.StatusCode) {
		data, err = ad.restartNoPeerTorrent(ctx, torrent, data.StatusCode)
		if err != nil {
			return torrent, err
		}
	}

	statusCode := data.StatusCode
	switch observeMagnet(data).Phase {
	case types.PhaseFinalizing:
		return torrent, fmt.Errorf("torrent %s: AllDebrid has not published its links yet: %w",
			torrent.Name, customerror.ErrProviderStatusTimeout)
	case types.PhaseDownloaded:
		ad.logger.Info().Msgf("Torrent: %s downloaded", torrent.Name)
		return torrent, nil
	case types.PhaseDownloading, types.PhaseRemoteQueued:
		if !torrent.DownloadUncached {
			return torrent, fmt.Errorf("torrent %s: %w", torrent.Name, customerror.ErrTorrentNotCached)
		}
		return torrent, nil
	case types.PhaseFailed:
		return torrent, fmt.Errorf(
			"torrent %s has AllDebrid status code %d: %w",
			torrent.Name,
			statusCode,
			customerror.ErrReleaseFailed,
		)
	case types.PhaseUnknown:
		return torrent, fmt.Errorf("torrent %s has AllDebrid status code %d", torrent.Name, statusCode)
	case types.PhaseNone,
		types.PhaseConverting,
		types.PhaseAwaitingSelection,
		types.PhaseStalled:
	}
	return torrent, fmt.Errorf("torrent %s has unknown AllDebrid status code %d", torrent.Name, statusCode)
}

func defaultNoPeerRetryBackoff() []time.Duration {
	return []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second}
}

func (ad *AllDebrid) restartNoPeerTorrent(
	ctx context.Context,
	torrent *types.Torrent,
	quietCode int,
) (magnetInfo, error) {
	ad.logger.Warn().
		Str("torrent_id", torrent.ID).
		Str("name", torrent.Name).
		Int("status_code", quietCode).
		Msg("AllDebrid reported a quiet swarm; restarting magnet")

	if err := ad.restartTorrent(ctx, torrent.ID); err != nil {
		return magnetInfo{}, fmt.Errorf(
			"restart AllDebrid torrent %s after status code %d: %w",
			torrent.ID,
			quietCode,
			err,
		)
	}

	backoff := ad.noPeerRetryBackoff
	if len(backoff) == 0 {
		backoff = defaultNoPeerRetryBackoff()
	}
	for attempt, delay := range backoff {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return magnetInfo{}, ctx.Err()
		case <-timer.C:
		}
		data, err := ad.updateTorrent(ctx, torrent)
		if err != nil {
			return magnetInfo{}, fmt.Errorf(
				"check AllDebrid torrent %s after restart: %w",
				torrent.ID,
				err,
			)
		}
		if !isQuietSwarm(data.StatusCode) {
			ad.logger.Info().
				Str("torrent_id", torrent.ID).
				Int("status_code", data.StatusCode).
				Int("status_check", attempt+1).
				Msg("AllDebrid torrent resumed after restart")
			return data, nil
		}
	}

	torrent.Status = types.TorrentStatusError
	return magnetInfo{}, fmt.Errorf(
		"AllDebrid torrent %s remained at status code %d after restart and %d status checks",
		torrent.ID,
		quietCode,
		len(backoff),
	)
}

func (ad *AllDebrid) restartTorrent(ctx context.Context, torrentID string) error {
	form := url.Values{"id": {torrentID}}
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		ad.Host+"/magnet/restart",
		strings.NewReader(form.Encode()),
	)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := ad.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if !common.IsSuccess(resp.StatusCode) {
		return fmt.Errorf("alldebrid API error: Status: %d", resp.StatusCode)
	}

	var result restartMagnetResponse
	if decodeJSONErr := request.DecodeJSON(resp, &result); decodeJSONErr != nil {
		return fmt.Errorf("decode AllDebrid restart response: %w", decodeJSONErr)
	}
	if result.Error != nil {
		if result.Error.Code == "MAGNET_PROCESSING" {
			return nil
		}
		return fmt.Errorf("alldebrid restart error %s: %s", result.Error.Code, result.Error.Message)
	}
	if result.Status != statusSuccess {
		return fmt.Errorf("alldebrid restart returned status %q", result.Status)
	}
	return nil
}

func (ad *AllDebrid) DeleteTorrent(ctx context.Context, torrentID string) error {
	status, err := ad.doRequest(
		ctx,
		ad.client,
		"/magnet/delete",
		map[string]string{"id": torrentID},
		nil,
	)
	if err != nil {
		return err
	}

	if !common.IsSuccess(status) {
		return fmt.Errorf("alldebrid API error: Status: %d", status)
	}

	ad.logger.Info().Msgf("Torrent %s deleted from AD", torrentID)
	return nil
}

func (ad *AllDebrid) fetchDownloadLink(
	ctx context.Context,
	account *account.Account,
	_ string,
	file *types.File,
) (types.DownloadLink, error) {
	var data DownloadLink

	status, err := ad.doRequest(ctx, account.Client(), "/link/unlock", map[string]string{"link": file.Link}, &data)
	if err != nil {
		return types.DownloadLink{}, err
	}

	if !common.IsSuccess(status) {
		return types.DownloadLink{}, customerror.NewProviderStatusError(
			fmt.Errorf("alldebrid API error: Status: %d", status), status)
	}

	if data.Error != nil {
		if isDeadLink(data.Error.Code) {
			return types.DownloadLink{}, fmt.Errorf("%w: %s: %s",
				customerror.ErrHosterUnavailable, data.Error.Code, data.Error.Message)
		}
		return types.DownloadLink{}, fmt.Errorf("error getting download link: %s: %s",
			data.Error.Code, data.Error.Message)
	}
	link := data.Data.Link
	if link == "" {
		return types.DownloadLink{}, fmt.Errorf("download link is empty")
	}
	now := time.Now()
	dl := types.DownloadLink{
		Debrid:       ad.config.Name,
		Token:        account.Token,
		Link:         file.Link,
		DownloadLink: link,
		ID:           data.Data.ID,
		Size:         file.Size,
		Filename:     file.Name,
		Generated:    now,
		ExpiresAt:    now.Add(ad.autoExpiresLinksAfter),
	}
	return dl, nil
}

func (ad *AllDebrid) GetDownloadLink(ctx context.Context, id string, file *types.File) (types.DownloadLink, error) {
	return ad.accountsManager.GetDownloadLink(ctx, id, file, ad.fetchDownloadLink)
}

func (ad *AllDebrid) GetTorrents(ctx context.Context) ([]*types.Torrent, error) {
	torrents := make([]*types.Torrent, 0)
	var res TorrentsListResponse

	status, err := ad.doRequest(
		ctx,
		ad.client,
		magnetStatusPath,
		map[string]string{"status": "ready"},
		&res,
	)
	if err != nil {
		return nil, err
	}

	if !common.IsSuccess(status) {
		return nil, fmt.Errorf("alldebrid API error: Status: %d", status)
	}
	if envelopeErr := envelopeError(res.Status, res.Error); envelopeErr != nil {
		return nil, envelopeErr
	}

	for _, magnet := range res.Data.Magnets {
		t := &types.Torrent{
			ID:               strconv.Itoa(magnet.ID),
			Name:             types.SafeName(magnet.Filename, strconv.Itoa(magnet.ID)),
			Bytes:            magnet.Size,
			Status:           getAlldebridStatus(magnet.StatusCode),
			Filename:         types.SafeName(magnet.Filename, strconv.Itoa(magnet.ID)),
			OriginalFilename: types.SafeName(magnet.Filename, strconv.Itoa(magnet.ID)),
			InfoHash:         magnet.Hash,
			Debrid:           ad.config.Name,
			Added:            magnetAdded(magnet),
			Files:            make(map[string]types.File),
		}
		torrents = append(torrents, t)
	}

	if err = ad.loadMagnetFiles(ctx, torrents); err != nil {
		return nil, err
	}
	return torrents, nil
}

func (ad *AllDebrid) fetchDownloadLinks(ctx context.Context, _ *account.Account) ([]types.DownloadLink, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// AllDebrid does not support fetching all download links
	downloadLinks := make([]types.DownloadLink, 0)
	return downloadLinks, nil
}

func (ad *AllDebrid) RefreshDownloadLinks(ctx context.Context) error {
	return ad.accountsManager.RefreshLinks(ctx, ad.fetchDownloadLinks)
}

func (ad *AllDebrid) CheckFile(ctx context.Context, _, link string) error {
	form := url.Values{}
	form.Add("link[]", link)

	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		ad.Host+"/link/infos",
		strings.NewReader(form.Encode()),
	)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := ad.repairClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if !common.IsSuccess(resp.StatusCode) {
		return fmt.Errorf("alldebrid API error: Status: %d", resp.StatusCode)
	}

	var data LinkInfosResponse
	if decodeJSONErr := request.DecodeJSON(resp, &data); decodeJSONErr != nil {
		return decodeJSONErr
	}
	if data.Status != statusSuccess {
		message := "unknown error"
		if data.Error != nil {
			message = data.Error.Message
		}
		return fmt.Errorf("alldebrid API error: %s", message)
	}
	if len(data.Data.Infos) != 1 {
		return fmt.Errorf("alldebrid API error: expected one link info, got %d", len(data.Data.Infos))
	}
	if linkErr := data.Data.Infos[0].Error; linkErr != nil {
		if isDeadLink(linkErr.Code) {
			return fmt.Errorf("%w: %s: %s", customerror.ErrHosterUnavailable, linkErr.Code, linkErr.Message)
		}
		return fmt.Errorf("alldebrid link check: %s: %s", linkErr.Code, linkErr.Message)
	}
	return nil
}

func (ad *AllDebrid) GetAvailableSlots(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	// AllDebrid does not provide available slots info
	return config.DefaultAvailableSlots, nil
}

// GetProfile returns the account profile, cached for an hour.
func (ad *AllDebrid) GetProfile(ctx context.Context) (*types.Profile, error) {
	return ad.profile.Get(profileCacheTTL, func() (*types.Profile, error) { return ad.fetchProfile(ctx, ad.client) })
}

func (ad *AllDebrid) fetchProfile(ctx context.Context, client *request.Client) (*types.Profile, error) {
	var res UserProfileResponse

	status, err := ad.doRequest(ctx, client, "/user", nil, &res)
	if err != nil {
		return nil, err
	}

	if !common.IsSuccess(status) {
		return nil, fmt.Errorf("alldebrid API error: Status: %d", status)
	}

	if res.Status != statusSuccess {
		message := "unknown error"
		if res.Error != nil {
			message = res.Error.Message
		}
		return nil, fmt.Errorf("error getting user profile: %s", message)
	}
	userData := res.Data.User
	var expiration time.Time
	if userData.PremiumUntil > 0 {
		expiration = time.Unix(userData.PremiumUntil, 0)
	}
	profile := &types.Profile{
		ID:         1,
		Name:       ad.config.Name,
		Username:   userData.Username,
		Email:      userData.Email,
		Points:     userData.FidelityPoints,
		Premium:    userData.PremiumUntil,
		Expiration: expiration,
	}
	switch {
	case userData.IsPremium:
		profile.Type = "premium"
	case userData.IsTrial:
		profile.Type = "trial"
	default:
		profile.Type = planFree
	}
	return profile, nil
}

func (ad *AllDebrid) AccountManager() *account.Manager {
	return ad.accountsManager
}

func (ad *AllDebrid) syncAccount(ctx context.Context, acc *account.Account) error {
	profile, err := ad.fetchProfile(ctx, acc.Client())
	if err != nil {
		return err
	}
	var expiration time.Time
	if profile.Type != planFree {
		expiration = profile.Expiration
	}
	acc.SetProfile(profile.Username, expiration)
	return nil
}

func (ad *AllDebrid) SyncAccounts(ctx context.Context) {
	ad.accountsManager.Sync(ctx, ad.syncAccount)
}

func (ad *AllDebrid) deleteLink(ctx context.Context, account *account.Account, downloadLink types.DownloadLink) error {
	status, err := ad.doRequest(
		ctx,
		account.Client(),
		"/user/links/delete",
		map[string]string{"links": downloadLink.Link},
		nil,
	)
	if err != nil {
		return err
	}

	if !common.IsSuccess(status) {
		return fmt.Errorf("alldebrid API error: Status: %d", status)
	}
	return nil
}

func (ad *AllDebrid) DeleteLink(ctx context.Context, downloadLink types.DownloadLink) error {
	return ad.accountsManager.DeleteDownloadLink(ctx, downloadLink, ad.deleteLink)
}

// SpeedTest measures API latency and download speed using cached links.
func (ad *AllDebrid) SpeedTest(ctx context.Context) types.SpeedTestResult {
	result := types.SpeedTestResult{
		Provider: ad.config.Name,
		TestedAt: time.Now(),
	}

	start := time.Now()
	status, err := ad.doRequest(ctx, ad.client, "/user", nil, nil)
	latency := time.Since(start)

	if err != nil {
		result.Error = fmt.Sprintf("latency test failed: %v", err)
		return result
	}

	if !common.IsSuccess(status) {
		result.Error = fmt.Sprintf("latency test unexpected status: %d", status)
		return result
	}
	result.LatencyMs = latency.Milliseconds()

	ad.accountsManager.MeasureDownload(ctx, &result)
	return result
}

func (ad *AllDebrid) SupportsCheck() bool {
	return true
}

func (ad *AllDebrid) Poll(
	ctx context.Context,
	torrent *types.Torrent,
	allowRestart bool,
) (*types.Torrent, types.Observation, error) {
	data, err := ad.updateTorrent(ctx, torrent)
	if err != nil {
		return torrent, types.Observation{}, err
	}
	obs := observeMagnet(data)
	obs.Provider, obs.ID = ad.config.Name, torrent.ID
	obs.Progress, obs.Speed, obs.Seeders = torrent.Progress, torrent.Speed, torrent.Seeders
	switch obs.Phase {
	case types.PhaseStalled:
		if !allowRestart {
			obs.Phase = types.PhaseFailed
			break
		}
		if restartErr := ad.restartTorrent(ctx, torrent.ID); restartErr != nil {
			return torrent, obs, fmt.Errorf(
				"restart AllDebrid torrent %s after status code %d: %w",
				torrent.ID,
				data.StatusCode,
				restartErr,
			)
		}
		obs.Nudged = true
	case types.PhaseDownloading, types.PhaseRemoteQueued:
		obs.Cached = types.CachedNo
	case types.PhaseNone, types.PhaseUnknown, types.PhaseConverting, types.PhaseAwaitingSelection,
		types.PhaseFinalizing, types.PhaseDownloaded, types.PhaseFailed:
	}
	return torrent, types.WithStall(obs), nil
}
