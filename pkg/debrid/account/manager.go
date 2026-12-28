package account

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync/atomic"
	"time"

	"github.com/puzpuzpuz/xsync/v4"
	"github.com/rs/zerolog"
	"github.com/sourcegraph/conc/pool"
	"go.uber.org/ratelimit"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/request"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
)

type LinkFetcher func(ctx context.Context, account *Account, id string, file *types.File) (types.DownloadLink, error)
type LinkDeleter func(ctx context.Context, account *Account, dl types.DownloadLink) error
type LinksFetcher func(ctx context.Context, account *Account) ([]types.DownloadLink, error)
type SyncFunc func(ctx context.Context, account *Account) error

type Manager struct {
	debrid              string
	current             atomic.Pointer[Account]
	accounts            *xsync.Map[string, *Account]
	throttles           *xsync.Map[string, *request.Throttle]
	logger              zerolog.Logger
	lastNoActiveWarning atomic.Int64
}

const (
	noActiveWarningInterval = time.Minute
	// statusRetryableNonStandard is a non-standard transient status that
	// download hosts return; requests are retried like 429 and 502.
	statusRetryableNonStandard = 447
)

// NewManager builds the download accounts of one debrid provider, using the
// provider's retry count, TLS settings and logger.
func NewManager(debridConf config.Debrid, options types.ProviderOptions, downloadRL ratelimit.Limiter) *Manager {
	return NewManagerWithLimiters(debridConf, options, func(string) ratelimit.Limiter { return downloadRL })
}

// NewManagerWithLimiters is NewManager for a provider whose rate limit counts
// per API key: limiterFor picks each download account's limiter by its token.
func NewManagerWithLimiters(
	debridConf config.Debrid,
	options types.ProviderOptions,
	limiterFor func(token string) ratelimit.Limiter,
) *Manager {
	logger := options.Logger
	m := &Manager{
		debrid:    debridConf.Name,
		accounts:  xsync.NewMap[string, *Account](),
		throttles: xsync.NewMap[string, *request.Throttle](),
		logger:    logger,
	}
	var firstAccount *Account
	for idx, token := range debridConf.DownloadAPIKeys {
		if token == "" {
			continue
		}
		headers := map[string]string{
			"Authorization": fmt.Sprintf("Bearer %s", token),
		}

		// Create request client with equivalent options
		opts := []request.ClientOption{
			request.WithRateLimiter(limiterFor(token)),
			request.WithThrottle(m.Throttle(token)),
			request.WithHeaders(headers),
			request.WithMaxRetries(options.Retries),
			request.WithRetryableStatus(http.StatusTooManyRequests, http.StatusBadGateway,
				http.StatusServiceUnavailable, statusRetryableNonStandard),
		}
		if debridConf.Proxy != "" {
			opts = append(opts, request.WithProxy(debridConf.Proxy))
		}

		account := &Account{
			Debrid:     debridConf.Name,
			Token:      token,
			Index:      idx,
			links:      xsync.NewMap[string, types.DownloadLink](),
			httpClient: request.New(logger, options.TLSConfig, opts...),
		}
		m.accounts.Store(token, account)
		if firstAccount == nil {
			firstAccount = account
		}
	}
	m.current.Store(firstAccount)
	return m
}

func (m *Manager) Throttle(token string) *request.Throttle {
	throttle, _ := m.throttles.LoadOrStore(token, new(request.Throttle))
	return throttle
}

func (m *Manager) Active() []*Account {
	activeAccounts := make([]*Account, 0)
	m.accounts.Range(func(_ string, acc *Account) bool {
		if !acc.Disabled.Load() {
			activeAccounts = append(activeAccounts, acc)
		}
		return true
	})

	slices.SortFunc(activeAccounts, func(i, j *Account) int {
		return i.Index - j.Index
	})
	return activeAccounts
}

func (m *Manager) All() []*Account {
	allAccounts := make([]*Account, 0)
	m.accounts.Range(func(_ string, acc *Account) bool {
		allAccounts = append(allAccounts, acc)
		return true
	})

	slices.SortFunc(allAccounts, func(i, j *Account) int {
		return i.Index - j.Index
	})
	return allAccounts
}

func (m *Manager) Current() *Account {
	// Fast path - most common case
	current := m.current.Load()
	if current != nil && !current.Disabled.Load() {
		return current
	}

	// Slow path - find new current account
	activeAccounts := m.Active()
	if len(activeAccounts) == 0 {
		// No active accounts left, try to use disabled ones
		m.warnNoActiveAccounts(
			"No active accounts available, all accounts are disabled, falling back to disabled accounts",
		)
		allAccounts := m.All()
		if len(allAccounts) == 0 {
			m.logger.Error().Str("debrid", m.debrid).Msg("Cannot set current account, no accounts available")
			m.current.Store(nil)
			return nil
		}
		m.current.Store(allAccounts[0])
		return allAccounts[0]
	}

	newCurrent := activeAccounts[0]
	m.current.Store(newCurrent)
	return newCurrent
}

func (m *Manager) Disable(account *Account) {
	if account == nil {
		return
	}

	account.MarkDisabled()

	// If the disabled account is currently in use, refresh the current account to switch to a new active one
	activeAccounts := m.Active()
	if len(activeAccounts) == 0 {
		m.warnNoActiveAccounts(
			"No active accounts available after disabling, all accounts are disabled, falling back to disabled accounts",
		)
		allAccounts := m.All()
		if len(allAccounts) == 0 {
			m.logger.Error().Str("debrid", m.debrid).Msg("Cannot set current account, no accounts available")
			m.current.Store(nil)
			return
		}
		m.current.Store(allAccounts[0])
		return
	}
	// Set current to first active account
	m.current.Store(activeAccounts[0])
}

func (m *Manager) Reset() {
	m.accounts.Range(func(_ string, acc *Account) bool {
		acc.Reset()
		return true
	})

	// Set current to first active account
	activeAccounts := m.Active()
	if len(activeAccounts) > 0 {
		m.current.Store(activeAccounts[0])
		m.lastNoActiveWarning.Store(0)
	} else {
		m.current.Store(nil)
	}
}

func (m *Manager) warnNoActiveAccounts(message string) {
	now := time.Now().UnixNano()
	lastWarning := m.lastNoActiveWarning.Load()
	if lastWarning != 0 && time.Duration(now-lastWarning) < noActiveWarningInterval {
		return
	}
	if !m.lastNoActiveWarning.CompareAndSwap(lastWarning, now) {
		return
	}
	m.logger.Warn().Str("debrid", m.debrid).Msg(message)
}

func (m *Manager) GetAccount(token string) (*Account, error) {
	if token == "" {
		return nil, fmt.Errorf("token cannot be empty")
	}
	acc, ok := m.accounts.Load(token)
	if !ok {
		return nil, fmt.Errorf("account not found for token")
	}
	return acc, nil
}

func (m *Manager) GetDownloadLink(
	ctx context.Context,
	id string,
	file *types.File,
	fetcher LinkFetcher,
) (types.DownloadLink, error) {
	if err := ctx.Err(); err != nil {
		return types.DownloadLink{}, err
	}
	current := m.Current()
	if current == nil {
		return types.DownloadLink{}, fmt.Errorf("no active account for debrid %s", m.debrid)
	}
	dl, err := current.GetDownloadLink(ctx, id, file, fetcher)
	if err == nil {
		return dl, nil
	}
	errs := []error{err}
	for _, acc := range m.Active() {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return types.DownloadLink{}, ctxErr
		}
		if acc.Token == current.Token {
			continue
		}
		dl, err = acc.GetDownloadLink(ctx, id, file, fetcher)
		if err == nil {
			return dl, nil
		}
		errs = append(errs, err)
	}
	return types.DownloadLink{}, fmt.Errorf("get download link for %s: %w", m.debrid, errors.Join(errs...))
}

func (m *Manager) StoreDownloadLink(downloadLink types.DownloadLink) {
	if downloadLink.Link == "" || downloadLink.Token == "" {
		return
	}
	account, err := m.GetAccount(downloadLink.Token)
	if err != nil || account == nil {
		return
	}
	account.storeLink(downloadLink)
}

func (m *Manager) DeleteDownloadLink(ctx context.Context, downloadLink types.DownloadLink, deleter LinkDeleter) error {
	if downloadLink.Link == "" || downloadLink.Token == "" {
		return fmt.Errorf("invalid download link")
	}
	account, err := m.GetAccount(downloadLink.Token)
	if err != nil || account == nil {
		return fmt.Errorf("account not found for download link")
	}
	return account.DeleteLink(ctx, downloadLink, deleter)
}

func (m *Manager) Stats() []map[string]any {
	stats := make([]map[string]any, 0)

	for _, acc := range m.All() {
		maskedToken := utils.Mask(acc.Token)
		accountDetail := map[string]any{
			"in_use":       acc.Equals(m.Current()),
			"order":        acc.Index,
			"disabled":     acc.Disabled.Load(),
			"token_masked": maskedToken,
			"username":     acc.Username(),
			"traffic_used": acc.TrafficUsed.Load(),
			"expiration":   acc.Expiration(),
			"links_count":  acc.DownloadLinksCount(),
			"debrid":       acc.Debrid,
		}
		stats = append(stats, accountDetail)
	}
	return stats
}

func (m *Manager) RefreshLinks(ctx context.Context, fetcher LinksFetcher) error {
	wgPool := pool.New().WithMaxGoroutines(max(1, m.accounts.Size())).WithErrors()
	m.accounts.Range(func(_ string, acc *Account) bool {
		wgPool.Go(func() error {
			links, err := fetcher(ctx, acc)
			if err != nil {
				m.logger.Error().
					Err(err).
					Str("debrid", m.debrid).
					Str("account_token", utils.Mask(acc.Token)).
					Msg("Failed to fetch download links for account")
				return err
			}
			for _, dl := range links {
				acc.storeLink(dl)
			}
			return nil
		})
		return true
	})
	return wgPool.Wait()
}

func (m *Manager) Sync(ctx context.Context, syncer SyncFunc) {
	workers := m.accounts.Size()
	if workers == 0 {
		return
	}
	wgPool := pool.New().WithMaxGoroutines(workers)
	m.accounts.Range(func(_ string, acc *Account) bool {
		wgPool.Go(func() {
			if err := syncer(ctx, acc); err != nil {
				m.logger.Error().
					Err(err).
					Str("debrid", m.debrid).
					Str("account_token", utils.Mask(acc.Token)).
					Msg("Failed to sync account")
				return
			}
			// Check if account has expired
			if expiration := acc.Expiration(); !expiration.IsZero() && time.Now().After(expiration) {
				m.logger.Warn().
					Str("debrid", m.debrid).
					Str("account_token", utils.Mask(acc.Token)).
					Msg("Account has expired, disabling")
				m.Disable(acc)
				m.UpdateAccount(acc)
				return
			}
			if acc.Disabled.Load() {
				acc.Reset()
				m.lastNoActiveWarning.Store(0)
				m.logger.Info().
					Str("debrid", m.debrid).
					Str("account_token", utils.Mask(acc.Token)).
					Msg("Re-enabled account after successful sync")
			}
			m.UpdateAccount(acc)
		})
		return true
	})
	wgPool.Wait()
}

func (m *Manager) UpdateAccount(updatedAccount *Account) {
	if updatedAccount == nil {
		return
	}
	if updatedAccount.Token == "" {
		return
	}
	m.accounts.Store(updatedAccount.Token, updatedAccount)
}

// speedTestBytes is how much of a cached link MeasureDownload reads.
const speedTestBytes = 1 << 20

// MeasureDownload reads at most the first MiB of a cached download link of the
// current account and records the throughput in result. It leaves result
// untouched when no link is cached or the download fails. The read is bounded
// even when the server ignores the Range header.
func (m *Manager) MeasureDownload(ctx context.Context, result *types.SpeedTestResult) {
	current := m.Current()
	if current == nil {
		return
	}
	link, found := current.GetRandomLink()
	if !found {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link.DownloadLink, nil)
	if err != nil {
		return
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", speedTestBytes-1))

	start := time.Now()
	resp, err := current.Client().Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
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
