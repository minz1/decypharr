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
)

const (
	profileCacheTTL  = time.Hour
	maxProfileBytes  = 1 << 20
	speedTestBytes   = 1 << 20
	defaultProfileID = 1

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
	profile  debridtypes.ProfileCache
}

func newDebridClient(held config.Debrid, httpClient *request.Client) (*DebridClient, error) {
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
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxProfileBytes))
	_ = resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		result.Error = fmt.Sprintf("latency test unexpected status: %d", resp.StatusCode)
		return result
	}
	result.LatencyMs = latency.Milliseconds()
	return result
}

// AccountStats returns the per-download-key summary expected by the stats API.
func (d *DebridClient) AccountStats() []map[string]any {
	stats := make([]map[string]any, 0, len(d.keys))
	first := true
	for idx, token := range d.keys {
		if token == "" {
			continue
		}
		stats = append(stats, map[string]any{
			"in_use":       first,
			"order":        idx,
			"disabled":     false,
			"token_masked": utils.Mask(token),
			"username":     "",
			"traffic_used": int64(0),
			"expiration":   time.Time{},
			"links_count":  0,
			"debrid":       d.name,
		})
		first = false
	}
	return stats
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

func (d *DebridClient) getJSON(ctx context.Context, path string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.host+path, nil)
	if err != nil {
		return 0, err
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProfileBytes+1))
	if err != nil {
		return resp.StatusCode, err
	}
	if len(body) > maxProfileBytes {
		return resp.StatusCode, errors.New("profile response too large")
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return resp.StatusCode, nil
	}
	if out != nil && len(body) > 0 {
		if err = json.Unmarshal(body, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode %s profile: %w", d.provider, err)
		}
	}
	return resp.StatusCode, nil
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
		Success bool `json:"success"`
		Value   *struct {
			Username    string `json:"username"`
			Email       string `json:"email"`
			PremiumLeft int64  `json:"premiumLeft"`
			Points      int    `json:"pts"`
		} `json:"value"`
	}
	status, err := d.getJSON(ctx, debridLinkUserPath, &res)
	if err != nil {
		return nil, err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("debridlink API error: Status: %d", status)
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
// in result, leaving result untouched on error or empty read.
func measureDownload(
	ctx context.Context,
	client *http.Client,
	downloadURL string,
	result *debridtypes.SpeedTestResult,
) {
	if client == nil || downloadURL == "" {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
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
	n, _ := io.CopyN(io.Discard, resp.Body, speedTestBytes)
	elapsed := time.Since(start)
	if n == 0 {
		return
	}
	result.BytesRead = n
	if elapsed > 0 {
		result.SpeedMBps = float64(n) / elapsed.Seconds() / speedTestBytes
	}
}
