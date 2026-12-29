package debridlink

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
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

type DebridLink struct {
	Host             string `json:"host"`
	APIKey           string
	accountsManager  *account.Manager
	DownloadUncached bool
	client           *request.Client
	repairClient     *request.Client

	autoExpiresLinksAfter time.Duration
	logger                zerolog.Logger
	options               types.ProviderOptions
	config                config.Debrid

	profile types.ProfileCache
}

const (
	// repairRetries bounds retries of repair-time link checks.
	repairRetries = 4
	// defaultLinkExpiry applies when auto_expire_links_after is unset.
	defaultLinkExpiry = 48 * time.Hour
	// pageSize is the page size for list endpoints and hashes per cache check.
	pageSize = 100
	// seedboxDone is the seedbox status of a finished torrent.
	seedboxDone     = 100
	profileCacheTTL = time.Hour
	planFree        = "free"
)

func New(
	dc config.Debrid,
	ratelimits map[string]ratelimit.Limiter,
	options types.ProviderOptions,
) (*DebridLink, error) {
	headers := map[string]string{
		"Authorization": fmt.Sprintf("Bearer %s", dc.APIKey),
	}
	if dc.UserAgent != "" {
		headers["User-Agent"] = dc.UserAgent
	}
	log := options.Logger

	accounts := account.NewManager(dc, options, ratelimits["download"])
	throttle := accounts.Throttle(dc.APIKey)

	opts := []request.ClientOption{
		request.WithHeaders(headers),
		request.WithRateLimiter(ratelimits["main"]),
		request.WithThrottle(throttle),
		request.WithMaxRetries(options.Retries),
		request.WithRetryableStatus(http.StatusBadGateway),
	}
	if dc.Proxy != "" {
		opts = append(opts, request.WithProxy(dc.Proxy))
	}
	repairOpts := []request.ClientOption{
		request.WithHeaders(headers),
		request.WithRateLimiter(ratelimits["repair"]),
		request.WithThrottle(throttle),
		request.WithMaxRetries(repairRetries),
		request.WithRetryableStatus(http.StatusTooManyRequests),
	}
	if dc.Proxy != "" {
		repairOpts = append(repairOpts, request.WithProxy(dc.Proxy))
	}

	autoExpiresLinksAfter, err := utils.ParseDuration(dc.AutoExpireLinksAfter)
	if autoExpiresLinksAfter == 0 || err != nil {
		autoExpiresLinksAfter = defaultLinkExpiry
	}
	dbl := &DebridLink{
		Host:                  "https://debrid-link.com/api/v2",
		APIKey:                dc.APIKey,
		accountsManager:       accounts,
		options:               options,
		DownloadUncached:      dc.DownloadUncached,
		autoExpiresLinksAfter: autoExpiresLinksAfter,
		client:                request.New(log, options.TLSConfig, opts...),
		repairClient:          request.New(log, options.TLSConfig, repairOpts...),
		logger:                log,
		config:                dc,
	}
	return dbl, nil
}

func (dl *DebridLink) Config() config.Debrid {
	return dl.config
}

func (dl *DebridLink) Logger() zerolog.Logger {
	return dl.logger
}

// doGet performs a GET request and unmarshals the response.
func (dl *DebridLink) doGet(
	ctx context.Context,
	endpoint string,
	queryParams map[string]string,
	result any,
) (int, error) {
	u, err := url.Parse(dl.Host + endpoint)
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
	resp, err := dl.client.Do(req)
	if err != nil {
		return 0, err
	}
	return dl.read(dl.client, resp, result)
}

func (dl *DebridLink) IsAvailable(ctx context.Context, _ []string) (map[string]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, types.ErrAvailabilityUnsupported
}

func (dl *DebridLink) GetTorrent(ctx context.Context, torrentID string) (*types.Torrent, error) {
	torrent := &types.Torrent{ID: torrentID, Debrid: dl.config.Name}
	if _, err := dl.updateTorrent(ctx, torrent); err != nil {
		return nil, err
	}
	return torrent, nil
}

func (dl *DebridLink) torrentFiles(torrentID string, data *_torrentInfo) map[string]types.File {
	files := make(map[string]types.File, len(data.Files))
	now := time.Now()
	for _, f := range data.Files {
		filePath := types.SafeFilePath(f.Name, f.ID)
		if validateFileAllowedErr := dl.options.FileAllowed(filePath, f.Size); validateFileAllowedErr != nil {
			continue
		}
		name := path.Base(filePath)
		if _, exists := files[name]; exists {
			name = filePath
		}
		link := types.DownloadLink{
			Debrid:       dl.config.Name,
			Token:        dl.APIKey,
			Filename:     name,
			Size:         f.Size,
			Link:         f.DownloadURL,
			DownloadLink: f.DownloadURL,
			Generated:    now,
			ExpiresAt:    now.Add(dl.autoExpiresLinksAfter),
		}
		files[name] = types.File{
			TorrentID:    torrentID,
			ID:           f.ID,
			Name:         name,
			Size:         f.Size,
			Path:         filePath,
			Link:         f.DownloadURL,
			Generated:    now,
			DownloadLink: link,
		}
		dl.accountsManager.StoreDownloadLink(link)
	}
	return files
}

func (dl *DebridLink) applyTorrent(t *types.Torrent, data *_torrentInfo) types.Observation {
	obs := observe(data)
	name := types.SafeName(utils.RemoveInvalidChars(data.Name), data.ID)
	t.ID = data.ID
	t.Name = name
	t.Bytes = data.TotalSize
	t.Progress = data.DownloadPercent
	t.Status = torrentStatus(obs)
	t.Speed = data.DownloadSpeed
	t.Seeders = data.PeersConnected
	t.Filename = name
	t.OriginalFilename = name
	t.Debrid = dl.config.Name
	if data.HashString != "" {
		t.InfoHash = data.HashString
	}
	t.Added = time.Unix(data.Created, 0)
	t.Files = dl.torrentFiles(data.ID, data)
	return obs
}

func (dl *DebridLink) UpdateTorrent(ctx context.Context, t *types.Torrent) error {
	_, err := dl.updateTorrent(ctx, t)
	return err
}

func (dl *DebridLink) updateTorrent(ctx context.Context, t *types.Torrent) (types.Observation, error) {
	var res torrentInfo

	httpStatus, err := dl.doGet(ctx, "/seedbox/list", map[string]string{"ids": t.ID}, &res)
	if err != nil {
		return types.Observation{}, err
	}

	if httpStatus == http.StatusNotFound {
		return types.Observation{}, customerror.ErrTorrentNotFound
	}
	if !common.IsSuccess(httpStatus) {
		return types.Observation{}, customerror.NewProviderStatusError(
			fmt.Errorf("debridlink API error: Status: %d", httpStatus), httpStatus)
	}
	if !res.Success {
		return types.Observation{}, fmt.Errorf("error getting torrent")
	}
	if res.Value == nil || len(*res.Value) == 0 {
		return types.Observation{}, customerror.ErrTorrentNotFound
	}
	return dl.applyTorrent(t, &(*res.Value)[0]), nil
}

func (dl *DebridLink) SubmitMagnet(ctx context.Context, t *types.Torrent) (*types.Torrent, error) {
	req, err := dl.addRequest(ctx, t)
	if err != nil {
		return nil, err
	}
	resp, err := dl.client.Do(req)
	if err != nil {
		return nil, err
	}
	var res SubmitTorrentInfo
	status, err := dl.read(dl.client, resp, &res)
	if err != nil {
		return nil, err
	}
	if !common.IsSuccess(status) {
		return nil, fmt.Errorf("error adding torrent: status %d", status)
	}
	if !res.Success || res.Value == nil {
		return nil, fmt.Errorf("error adding torrent")
	}
	dl.applyTorrent(t, res.Value)
	t.Status = types.TorrentStatusDownloading
	return t, nil
}

func (dl *DebridLink) CheckStatus(ctx context.Context, torrent *types.Torrent) (*types.Torrent, error) {
	obs, err := dl.updateTorrent(ctx, torrent)
	if err != nil {
		return torrent, err
	}
	switch obs.Phase {
	case types.PhaseDownloading:
		if !torrent.DownloadUncached {
			return torrent, fmt.Errorf("torrent %s: %w", torrent.Name, customerror.ErrTorrentNotCached)
		}
		return torrent, nil
	case types.PhaseDownloaded:
		dl.logger.Info().Msgf("Torrent: %s downloaded", torrent.Name)
		return torrent, nil
	case types.PhaseUnknown:
		return torrent, nil
	case types.PhaseNone, types.PhaseConverting, types.PhaseAwaitingSelection, types.PhaseRemoteQueued,
		types.PhaseFinalizing, types.PhaseStalled, types.PhaseFailed:
	}
	return torrent, fmt.Errorf("torrent: %s has error", torrent.Name)
}

func (dl *DebridLink) DeleteTorrent(ctx context.Context, torrentID string) error {
	if err := dl.remove(ctx, dl.client, fmt.Sprintf("/seedbox/%s/remove", torrentID)); err != nil {
		return err
	}
	dl.logger.Info().Msgf("Torrent: %s deleted from DebridLink", torrentID)
	return nil
}

func (dl *DebridLink) fetchDownloadLink(
	_ context.Context,
	account *account.Account,
	_ string,
	file *types.File,
) (types.DownloadLink, error) {
	now := time.Now()
	link := types.DownloadLink{
		Debrid:       dl.config.Name,
		Token:        account.Token,
		Filename:     file.Name,
		Size:         file.Size,
		Link:         file.Link,
		DownloadLink: file.Link,
		Generated:    now,
		ExpiresAt:    now.Add(dl.autoExpiresLinksAfter),
	}
	return link, nil
}

func (dl *DebridLink) GetDownloadLink(ctx context.Context, id string, file *types.File) (types.DownloadLink, error) {
	if owner, err := dl.accountsManager.GetAccount(dl.APIKey); err == nil {
		return owner.GetDownloadLink(ctx, id, file, dl.fetchDownloadLink)
	}
	if err := ctx.Err(); err != nil {
		return types.DownloadLink{}, err
	}
	link, err := dl.fetchDownloadLink(ctx, &account.Account{Token: dl.APIKey}, id, file)
	if err != nil {
		return types.DownloadLink{}, err
	}
	if err = link.Valid(); err != nil {
		return types.DownloadLink{}, err
	}
	return link, nil
}

func (dl *DebridLink) GetDownloadUncached() bool {
	return dl.DownloadUncached
}

func (dl *DebridLink) GetTorrents(ctx context.Context) ([]*types.Torrent, error) {
	page := 0
	perPage := pageSize
	torrents := make([]*types.Torrent, 0)
	for {
		// Pagination follows the provider's page size; unfinished torrents
		// are filtered out of t, so an all-unfinished page must not stop it.
		t, seen, err := dl.getTorrents(ctx, page, perPage)
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			// A listing is whole or an error, never a partial list.
			return nil, err
		}
		if seen == 0 {
			break
		}
		torrents = append(torrents, t...)
		page++
	}
	return torrents, nil
}

func (dl *DebridLink) fetchDownloadLinks(ctx context.Context, account *account.Account) ([]types.DownloadLink, error) {
	links := make([]types.DownloadLink, 0)
	limit := pageSize
	page := 0
	for {
		data, seen, err := dl._fetchDownloadLinks(ctx, account, page, limit)
		if err != nil {
			return nil, err
		}
		links = append(links, data...)
		// Expired links are filtered out of data; paginate on the raw count.
		if seen < limit {
			break
		}
		page++
	}
	return links, nil
}

// _fetchDownloadLinks returns the unexpired links on one page and the number
// of entries the page contained before filtering.
func (dl *DebridLink) _fetchDownloadLinks(
	ctx context.Context,
	account *account.Account,
	page, limit int,
) ([]types.DownloadLink, int, error) {
	links := make([]types.DownloadLink, 0)

	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		fmt.Sprintf("%s/downloader/list?page=%d&perPage=%d", dl.Host, page, limit),
		nil,
	)
	if err != nil {
		return links, 0, err
	}

	resp, err := account.Client().DoOnce(req)
	if err != nil {
		return links, 0, err
	}
	var res DownloadLinksResponse
	status, err := dl.read(account.Client(), resp, &res)
	if err != nil {
		return links, 0, err
	}
	if !common.IsSuccess(status) {
		return links, 0, fmt.Errorf("debridlink API error: Status: %d", status)
	}
	if !res.Success || res.Value == nil {
		return links, 0, fmt.Errorf("error getting download links")
	}
	data := *res.Value
	for _, l := range data {
		created := time.Unix(l.Created, 0)
		if created.IsZero() {
			continue
		}
		// Then check if created has expired
		if time.Since(created) > dl.autoExpiresLinksAfter {
			continue
		}
		link := types.DownloadLink{
			Debrid:       dl.config.Name,
			ID:           l.ID,
			Token:        account.Token,
			Filename:     l.Name,
			Link:         l.URL,
			DownloadLink: l.DownloadURL,
			Generated:    created,
			ExpiresAt:    created.Add(dl.autoExpiresLinksAfter),
		}
		links = append(links, link)
	}
	return links, len(data), nil
}

func (dl *DebridLink) RefreshDownloadLinks(ctx context.Context) error {
	return dl.accountsManager.RefreshLinks(ctx, dl.fetchDownloadLinks)
}

// getTorrents returns the finished torrents on one page and the number of
// entries the page contained before filtering.
func (dl *DebridLink) getTorrents(ctx context.Context, page, perPage int) ([]*types.Torrent, int, error) {
	torrents := make([]*types.Torrent, 0)
	var res torrentInfo

	params := map[string]string{
		"page":    strconv.Itoa(page),
		"perPage": strconv.Itoa(perPage),
	}

	httpStatus, err := dl.doGet(ctx, "/seedbox/list", params, &res)
	if err != nil {
		return torrents, 0, err
	}

	if !common.IsSuccess(httpStatus) {
		return torrents, 0, fmt.Errorf("debridlink API error: Status: %d", httpStatus)
	}

	if !res.Success || res.Value == nil {
		return nil, 0, fmt.Errorf("error getting torrents")
	}

	data := *res.Value

	for i := range data {
		if observe(&data[i]).Phase != types.PhaseDownloaded {
			continue
		}
		torrent := &types.Torrent{}
		dl.applyTorrent(torrent, &data[i])
		torrents = append(torrents, torrent)
	}

	return torrents, len(data), nil
}

func (dl *DebridLink) CheckFile(ctx context.Context, _, link string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Range", "bytes=0-0")

	resp, err := dl.repairClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return customerror.ErrHosterUnavailable
	}
	if !common.IsSuccess(resp.StatusCode) {
		return fmt.Errorf("debridlink file check error: Status: %d", resp.StatusCode)
	}
	return nil
}

func (dl *DebridLink) GetAvailableSlots(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	// DebridLink does not provide available slots info
	return config.DefaultAvailableSlots, nil
}

// GetProfile returns the account profile, cached for an hour.
func (dl *DebridLink) GetProfile(ctx context.Context) (*types.Profile, error) {
	return dl.profile.Get(profileCacheTTL, func() (*types.Profile, error) { return dl.fetchProfile(ctx, dl.client) })
}

func (dl *DebridLink) fetchProfile(ctx context.Context, client *request.Client) (*types.Profile, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dl.Host+"/account/infos", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.DoOnce(req)
	if err != nil {
		return nil, err
	}
	var res UserInfo
	status, err := dl.read(client, resp, &res)
	if err != nil {
		return nil, err
	}
	if !common.IsSuccess(status) {
		return nil, fmt.Errorf("debridlink API error: Status: %d", status)
	}
	if !res.Success || res.Value == nil {
		return nil, fmt.Errorf("error getting user info")
	}
	data := *res.Value
	profile := &types.Profile{
		ID:       1,
		Username: data.Username,
		Name:     dl.config.Name,
		Email:    data.Email,
		Points:   data.Points,
		Premium:  data.PremiumLeft,
		Type:     planFree,
	}
	if data.PremiumLeft > 0 {
		profile.Expiration = time.Now().Add(time.Duration(data.PremiumLeft) * time.Second)
		profile.Type = "premium"
	}
	return profile, nil
}

func (dl *DebridLink) AccountManager() *account.Manager {
	return dl.accountsManager
}

func (dl *DebridLink) syncAccount(ctx context.Context, acc *account.Account) error {
	profile, err := dl.fetchProfile(ctx, acc.Client())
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

func (dl *DebridLink) SyncAccounts(ctx context.Context) {
	dl.accountsManager.Sync(ctx, dl.syncAccount)
}

func (dl *DebridLink) deleteDownloadLink(
	ctx context.Context,
	account *account.Account,
	downloadLink types.DownloadLink,
) error {
	if err := dl.remove(ctx, account.Client(), fmt.Sprintf("/downloader/%s/remove", downloadLink.ID)); err != nil {
		return err
	}
	dl.logger.Info().Msgf("Download link: %s deleted from DebridLink", downloadLink.Filename)
	return nil
}

func (dl *DebridLink) DeleteLink(ctx context.Context, downloadLink types.DownloadLink) error {
	return dl.accountsManager.DeleteDownloadLink(ctx, downloadLink, dl.deleteDownloadLink)
}

// SpeedTest measures API latency and download speed using cached links.
func (dl *DebridLink) SpeedTest(ctx context.Context) types.SpeedTestResult {
	result := types.SpeedTestResult{
		Provider: dl.config.Name,
		TestedAt: time.Now(),
	}

	start := time.Now()
	httpStatus, err := dl.doGet(ctx, "/account/infos", nil, nil)
	latency := time.Since(start)

	if err != nil {
		result.Error = fmt.Sprintf("latency test failed: %v", err)
		return result
	}

	if !common.IsSuccess(httpStatus) {
		result.Error = fmt.Sprintf("latency test unexpected status: %d", httpStatus)
		return result
	}
	result.LatencyMs = latency.Milliseconds()

	dl.accountsManager.MeasureDownload(ctx, &result)
	return result
}

func (dl *DebridLink) SupportsCheck() bool {
	return true
}

func (dl *DebridLink) Poll(
	ctx context.Context,
	torrent *types.Torrent,
	_ bool,
) (*types.Torrent, types.Observation, error) {
	obs, err := dl.updateTorrent(ctx, torrent)
	if err != nil {
		return torrent, types.Observation{}, err
	}
	obs.Provider, obs.ID = dl.config.Name, torrent.ID
	if obs.Phase == types.PhaseDownloading {
		obs.Cached = types.CachedNo
	}
	return torrent, types.WithStall(obs), nil
}
