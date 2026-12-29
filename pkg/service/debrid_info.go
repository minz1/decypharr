package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/request"
	"github.com/sirrobot01/decypharr/internal/utils"
	debridtypes "github.com/sirrobot01/decypharr/pkg/debrid/types"
	"github.com/sirrobot01/decypharr/pkg/library"
)

const (
	profileCacheTTL      = time.Hour
	debridLinkFloodPause = time.Hour
	debridLinkFloodError = "floodDetected"
	maxProfileBytes      = 1 << 20
	speedTestBytes       = 1 << 20
	defaultProfileID     = 1

	planFree        = "free"
	planPremium     = "premium"
	planTrial       = "trial"
	planEssential   = "essential"
	planStandard    = "standard"
	planPro         = "pro"
	planIDEssential = 1
	planIDPro       = 2
	planIDStandard  = 3

	apiStatusSuccess = "success"
	apiStatusError   = "error"

	realDebridHost = "https://api.real-debrid.com/rest/1.0"
	allDebridHost  = "https://api.alldebrid.com/v4"
	debridLinkHost = "https://debrid-link.com/api/v2"
	premiumizeHost = "https://www.premiumize.me"
	torBoxHost     = "https://api.torbox.app/v1"

	realDebridUserPath = "/user"
	allDebridUserPath  = "/user"
	debridLinkUserPath = "/account/infos"
	premiumizeUserPath = "/api/account/info"
	torBoxUserPath     = "/api/user/me"
)

// DebridClient exposes account profile, speed test, and download-key summary
// for one configured debrid provider without carrying the legacy v2 torrent engine.
type DebridClient struct {
	name     string
	provider string
	host     string
	keys     []string
	http     *request.Client
	download *http.Client
	profile  debridtypes.ProfileCache
}

func newDebridClient(
	held config.Debrid,
	httpClient *request.Client,
	downloadClient *http.Client,
) (*DebridClient, error) {
	host, err := defaultDebridHost(held.Provider)
	if err != nil {
		return nil, err
	}
	return &DebridClient{
		name:     held.Name,
		provider: held.Provider,
		host:     host,
		keys:     slices.Clone(held.DownloadAPIKeys),
		http:     httpClient,
		download: downloadClient,
	}, nil
}

func defaultDebridHost(providerName string) (string, error) {
	switch providerName {
	case realDebrid:
		return realDebridHost, nil
	case allDebrid:
		return allDebridHost, nil
	case debridLink:
		return debridLinkHost, nil
	case premium:
		return premiumizeHost, nil
	case torBox:
		return torBoxHost, nil
	}
	return "", fmt.Errorf("%w: %q", errUnsupportedDebrid, providerName)
}

// GetProfile returns the cached account profile, refreshing it at most once per hour.
func (d *DebridClient) GetProfile(ctx context.Context) (*debridtypes.Profile, error) {
	return d.profile.Get(profileCacheTTL, func() (*debridtypes.Profile, error) {
		return d.fetchProfile(ctx)
	})
}

// SpeedTest measures API latency against the provider's user endpoint.
func (d *DebridClient) SpeedTest(ctx context.Context) debridtypes.SpeedTestResult {
	result := debridtypes.SpeedTestResult{
		Provider: d.name,
		TestedAt: time.Now(),
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.host+d.speedTestPath(), nil)
	if err != nil {
		result.Error = fmt.Sprintf("latency test failed: %v", err)
		return result
	}
	start := time.Now()
	resp, err := d.http.DoOnce(req)
	latency := time.Since(start)
	if err != nil {
		result.Error = fmt.Sprintf("latency test failed: %v", err)
		return result
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxProfileBytes+1))
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		if wait := request.RetryAfter(resp); wait > 0 {
			d.http.Pause(wait)
		}
	}
	if readErr != nil {
		result.Error = fmt.Sprintf("latency test failed: %v", readErr)
		return result
	}
	if d.provider == debridLink {
		if errMsg := d.checkDebridLinkSpeedTest(resp.StatusCode, body); errMsg != "" {
			result.Error = errMsg
			return result
		}
	} else if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		result.Error = fmt.Sprintf("latency test unexpected status: %d", resp.StatusCode)
		return result
	}
	result.LatencyMs = latency.Milliseconds()
	return result
}

// MeasureDownload reads up to 1 MiB from downloadURL using this account's
// configured download HTTP client (including its proxy and redirect guard).
func (d *DebridClient) MeasureDownload(
	ctx context.Context,
	downloadURL string,
	result *debridtypes.SpeedTestResult,
) {
	measureDownload(ctx, d.download, downloadURL, result)
}

// AccountStats returns the per-download-key summary expected by the stats API.
func (d *DebridClient) AccountStats(states ...library.AccountState) []map[string]any {
	stats := make([]map[string]any, 0, len(d.keys))
	seen := make(map[string]struct{}, len(d.keys))
	stateIdx := 0
	for idx, token := range d.keys {
		if token == "" {
			continue
		}
		if _, dup := seen[token]; dup {
			continue
		}
		seen[token] = struct{}{}

		inUse := stateIdx == 0
		disabled := false
		linksCount := 0
		if stateIdx < len(states) {
			inUse = states[stateIdx].InUse
			disabled = states[stateIdx].Disabled
			linksCount = states[stateIdx].LinksCount
		}
		stateIdx++

		stats = append(stats, map[string]any{
			"in_use":       inUse,
			"order":        idx,
			"disabled":     disabled,
			"token_masked": utils.Mask(token),
			"username":     "",
			"traffic_used": int64(0),
			"expiration":   time.Time{},
			"links_count":  linksCount,
			"debrid":       d.name,
		})
	}
	return stats
}

func (d *DebridClient) checkDebridLinkSpeedTest(status int, body []byte) string {
	var env struct {
		Success bool   `json:"success"`
		Error   string `json:"error"`
	}
	decoded := len(body) > 0 && len(body) <= maxProfileBytes && json.Unmarshal(body, &env) == nil
	if decoded && env.Error == debridLinkFloodError {
		d.http.Pause(debridLinkFloodPause)
		return "debridlink API error: " + env.Error
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return fmt.Sprintf("latency test unexpected status: %d", status)
	}
	if !decoded {
		return "debridlink speed test invalid response"
	}
	if !env.Success {
		if env.Error != "" {
			return "debridlink API error: " + env.Error
		}
		return "debridlink speed test failed"
	}
	return ""
}

func (d *DebridClient) speedTestPath() string {
	switch d.provider {
	case realDebrid:
		return realDebridUserPath
	case allDebrid:
		return allDebridUserPath
	case debridLink:
		return debridLinkUserPath
	case premium:
		return premiumizeUserPath
	case torBox:
		return torBoxUserPath
	default:
		return ""
	}
}

func (d *DebridClient) fetchProfile(ctx context.Context) (*debridtypes.Profile, error) {
	switch d.provider {
	case realDebrid:
		return d.fetchRealDebridProfile(ctx)
	case allDebrid:
		return d.fetchAllDebridProfile(ctx)
	case debridLink:
		return d.fetchDebridLinkProfile(ctx)
	case premium:
		return d.fetchPremiumizeProfile(ctx)
	case torBox:
		return d.fetchTorBoxProfile(ctx)
	}
	return nil, fmt.Errorf("%w: %q", errUnsupportedDebrid, d.provider)
}

func (d *DebridClient) getRaw(ctx context.Context, path string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.host+path, nil)
	if err != nil {
		return 0, nil, err
	}
	var resp *http.Response
	if d.provider == debridLink {
		resp, err = d.http.DoOnce(req)
	} else {
		resp, err = d.http.DoNoRedirect(req)
	}
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if d.provider == debridLink && resp.StatusCode == http.StatusTooManyRequests {
		if wait := request.RetryAfter(resp); wait > 0 {
			d.http.Pause(wait)
		}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProfileBytes+1))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if len(body) > maxProfileBytes {
		return resp.StatusCode, nil, errors.New("profile response too large")
	}
	return resp.StatusCode, body, nil
}

func (d *DebridClient) getJSON(ctx context.Context, path string, out any) (int, error) {
	status, body, err := d.getRaw(ctx, path)
	if err != nil {
		return status, err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return status, nil
	}
	if out != nil {
		if len(body) == 0 {
			return status, fmt.Errorf("decode %s profile: empty response body", d.provider)
		}
		if err = json.Unmarshal(body, out); err != nil {
			return status, fmt.Errorf("decode %s profile: %w", d.provider, err)
		}
	}
	return status, nil
}

func (d *DebridClient) fetchRealDebridProfile(ctx context.Context) (*debridtypes.Profile, error) {
	var data struct {
		ID         int64     `json:"id"`
		Username   string    `json:"username"`
		Email      string    `json:"email"`
		Points     int       `json:"points"`
		Type       string    `json:"type"`
		Premium    int64     `json:"premium"`
		Expiration time.Time `json:"expiration"`
	}
	status, err := d.getJSON(ctx, realDebridUserPath, &data)
	if err != nil {
		return nil, err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("realdebrid API error: Status: %d", status)
	}
	return &debridtypes.Profile{
		Name:       d.name,
		ID:         data.ID,
		Username:   data.Username,
		Email:      data.Email,
		Points:     data.Points,
		Premium:    data.Premium,
		Expiration: data.Expiration,
		Type:       data.Type,
	}, nil
}

func (d *DebridClient) fetchAllDebridProfile(ctx context.Context) (*debridtypes.Profile, error) {
	var res struct {
		Status string `json:"status"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
		Data struct {
			User struct {
				Username       string `json:"username"`
				Email          string `json:"email"`
				IsPremium      bool   `json:"isPremium"`
				IsTrial        bool   `json:"isTrial"`
				PremiumUntil   int64  `json:"premiumUntil"`
				FidelityPoints int    `json:"fidelityPoints"`
			} `json:"user"`
		} `json:"data"`
	}
	status, err := d.getJSON(ctx, allDebridUserPath, &res)
	if err != nil {
		return nil, err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("alldebrid API error: Status: %d", status)
	}
	if res.Status != apiStatusSuccess {
		message := "unknown error"
		if res.Error != nil && res.Error.Message != "" {
			message = res.Error.Message
		}
		return nil, fmt.Errorf("error getting user profile: %s", message)
	}
	userData := res.Data.User
	var expiration time.Time
	if userData.PremiumUntil > 0 {
		expiration = time.Unix(userData.PremiumUntil, 0)
	}
	profile := &debridtypes.Profile{
		ID:         defaultProfileID,
		Name:       d.name,
		Username:   userData.Username,
		Email:      userData.Email,
		Points:     userData.FidelityPoints,
		Premium:    userData.PremiumUntil,
		Expiration: expiration,
	}
	switch {
	case userData.IsPremium:
		profile.Type = planPremium
	case userData.IsTrial:
		profile.Type = planTrial
	default:
		profile.Type = planFree
	}
	return profile, nil
}

func (d *DebridClient) fetchDebridLinkProfile(ctx context.Context) (*debridtypes.Profile, error) {
	var res struct {
		Success bool   `json:"success"`
		Error   string `json:"error"`
		Value   *struct {
			Username    string `json:"username"`
			Email       string `json:"email"`
			PremiumLeft int64  `json:"premiumLeft"`
			Points      int    `json:"pts"`
		} `json:"value"`
	}
	status, body, err := d.getRaw(ctx, debridLinkUserPath)
	if err != nil {
		return nil, err
	}
	var decodeErr error
	if len(body) > 0 {
		decodeErr = json.Unmarshal(body, &res)
		if decodeErr == nil && res.Error == debridLinkFloodError {
			d.http.Pause(debridLinkFloodPause)
		}
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		if decodeErr == nil && res.Error != "" {
			return nil, fmt.Errorf("debridlink API error: Status: %d (%s)", status, res.Error)
		}
		return nil, fmt.Errorf("debridlink API error: Status: %d", status)
	}
	if len(body) == 0 {
		return nil, fmt.Errorf("decode %s profile: empty response body", d.provider)
	}
	if decodeErr != nil {
		return nil, fmt.Errorf("decode %s profile: %w", d.provider, decodeErr)
	}
	if res.Error != "" {
		return nil, fmt.Errorf("debridlink API error: %s", res.Error)
	}
	if !res.Success || res.Value == nil {
		return nil, errors.New("error getting user info")
	}
	data := *res.Value
	profile := &debridtypes.Profile{
		ID:       defaultProfileID,
		Username: data.Username,
		Name:     d.name,
		Email:    data.Email,
		Points:   data.Points,
		Premium:  data.PremiumLeft,
		Type:     planFree,
	}
	if data.PremiumLeft > 0 {
		profile.Expiration = time.Now().Add(time.Duration(data.PremiumLeft) * time.Second)
		profile.Type = planPremium
	}
	return profile, nil
}

func (d *DebridClient) fetchPremiumizeProfile(ctx context.Context) (*debridtypes.Profile, error) {
	var data struct {
		Status        string          `json:"status"`
		CustomerID    json.RawMessage `json:"customer_id"`
		PremiumUntil  *int64          `json:"premium_until"`
		BoosterPoints int             `json:"booster_points"`
		Message       string          `json:"message"`
		Code          string          `json:"code"`
	}
	status, err := d.getJSON(ctx, premiumizeUserPath, &data)
	if err != nil {
		return nil, err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("premiumize API error: Status: %d", status)
	}
	if data.Status == apiStatusError {
		return nil, fmt.Errorf("premiumize API error: %s (%s)", data.Message, data.Code)
	}
	customerID := parseCustomerID(data.CustomerID)
	expiration := time.Time{}
	var premiumUntil int64
	accountType := planFree
	if data.PremiumUntil != nil {
		premiumUntil = *data.PremiumUntil
		expiration = time.Unix(premiumUntil, 0)
		if premiumUntil > time.Now().Unix() {
			accountType = planPremium
		}
	}
	return &debridtypes.Profile{
		Name:       d.name,
		ID:         customerID,
		Username:   strconv.FormatInt(customerID, 10),
		Points:     data.BoosterPoints,
		Premium:    premiumUntil,
		Expiration: expiration,
		Type:       accountType,
	}, nil
}

func parseCustomerID(raw json.RawMessage) int64 {
	var id int64
	if err := json.Unmarshal(raw, &id); err == nil {
		return id
	}
	var idStr string
	if err := json.Unmarshal(raw, &idStr); err == nil {
		parsed, _ := strconv.ParseInt(idStr, 10, 64)
		return parsed
	}
	return 0
}

func (d *DebridClient) fetchTorBoxProfile(ctx context.Context) (*debridtypes.Profile, error) {
	var data struct {
		Success bool `json:"success"`
		Data    *struct {
			ID               int64  `json:"id"`
			Plan             int64  `json:"plan"`
			PremiumExpiresAt string `json:"premium_expires_at"`
			Email            string `json:"email"`
		} `json:"data"`
	}
	status, err := d.getJSON(ctx, torBoxUserPath+"?settings=true", &data)
	if err != nil {
		return nil, err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("torbox API error: Status: %d", status)
	}
	if data.Data == nil {
		return nil, errors.New("error getting user profile")
	}
	userData := data.Data
	expiration, err := time.Parse(time.RFC3339, userData.PremiumExpiresAt)
	if err != nil {
		expiration = time.Time{}
	}
	profile := &debridtypes.Profile{
		Name:       d.name,
		ID:         userData.ID,
		Username:   userData.Email,
		Email:      userData.Email,
		Expiration: expiration,
	}
	switch userData.Plan {
	case planIDEssential:
		profile.Type = planEssential
	case planIDPro:
		profile.Type = planPro
	case planIDStandard:
		profile.Type = planStandard
	default:
		profile.Type = planFree
	}
	return profile, nil
}

// measureDownload reads at most 1 MiB from downloadURL and records throughput
// in result, leaving result untouched on error, truncation, or empty read.
func measureDownload(
	ctx context.Context,
	client *http.Client,
	downloadURL string,
	result *debridtypes.SpeedTestResult,
) {
	if client == nil || downloadURL == "" {
		return
	}
	dlCtx, cancel := context.WithTimeout(ctx, speedTestDownloadTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(dlCtx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", speedTestBytes-1))

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return
	}
	n, copyErr := io.CopyN(io.Discard, resp.Body, speedTestBytes)
	elapsed := time.Since(start)
	if copyErr != nil && !errors.Is(copyErr, io.EOF) {
		return
	}
	if n == 0 {
		return
	}
	result.BytesRead = n
	if elapsed > 0 {
		result.SpeedMBps = float64(n) / elapsed.Seconds() / speedTestBytes
	}
}
