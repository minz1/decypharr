package service

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"go.uber.org/ratelimit"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/provider/alldebrid"
	"github.com/sirrobot01/decypharr/internal/core/provider/debridlink"
	"github.com/sirrobot01/decypharr/internal/core/provider/premiumize"
	"github.com/sirrobot01/decypharr/internal/core/provider/realdebrid"
	"github.com/sirrobot01/decypharr/internal/core/provider/torbox"
	"github.com/sirrobot01/decypharr/internal/request"
	"github.com/sirrobot01/decypharr/internal/utils"
	debrid "github.com/sirrobot01/decypharr/pkg/debrid/common"
	legacyalldebrid "github.com/sirrobot01/decypharr/pkg/debrid/providers/alldebrid"
	legacydebridlink "github.com/sirrobot01/decypharr/pkg/debrid/providers/debridlink"
	legacypremiumize "github.com/sirrobot01/decypharr/pkg/debrid/providers/premiumize"
	legacyrealdebrid "github.com/sirrobot01/decypharr/pkg/debrid/providers/realdebrid"
	legacytorbox "github.com/sirrobot01/decypharr/pkg/debrid/providers/torbox"
	debridtypes "github.com/sirrobot01/decypharr/pkg/debrid/types"
	"github.com/sirrobot01/decypharr/pkg/library"
	"github.com/sirrobot01/decypharr/pkg/version"
)

const (
	realDebrid = "realdebrid"
	allDebrid  = "alldebrid"
	debridLink = "debridlink"
	premium    = "premiumize"
	torBox     = "torbox"
)

var errUnsupportedDebrid = errors.New("unsupported debrid provider")

type debridAccount struct {
	config    config.Debrid
	client    provider.Client
	downloads []provider.Client
	legacy    debrid.Client
}

func (s *Service) debridAccounts() []debridAccount {
	ordered := slices.Clone(s.booted.Debrids)
	slices.SortStableFunc(ordered, func(a, b config.Debrid) int { return cmp.Compare(a.Priority, b.Priority) })
	accounts := make([]debridAccount, 0, len(ordered))
	for _, held := range ordered {
		account, err := s.debridAccount(held)
		if err != nil {
			s.log.Error().Err(err).Str("debrid", held.Name).Msg("Could not set up a debrid account; it is not used")
			continue
		}
		accounts = append(accounts, account)
	}
	return accounts
}

func (s *Service) debridAccount(held config.Debrid) (debridAccount, error) {
	limits := map[string]ratelimit.Limiter{
		"main":     utils.ParseRateLimit(held.RateLimit),
		"repair":   utils.ParseRateLimit(held.RateLimit),
		"download": utils.ParseRateLimit(cmp.Or(held.DownloadRateLimit, held.RateLimit)),
	}
	out := debridAccount{config: held}
	var err error
	if out.client, err = s.providerClient(held, held.APIKey, limits["main"]); err != nil {
		return debridAccount{}, err
	}
	for _, key := range held.DownloadAPIKeys {
		if key == "" {
			continue
		}
		if key == held.APIKey {
			out.downloads = append(out.downloads, out.client)
			continue
		}
		extra, extraErr := s.providerClient(held, key, limits["download"])
		if extraErr != nil {
			return debridAccount{}, extraErr
		}
		out.downloads = append(out.downloads, extra)
	}
	if out.legacy, err = s.legacyClient(held, limits); err != nil {
		return debridAccount{}, err
	}
	return out, nil
}

func (s *Service) providerClient(held config.Debrid, key string, limit ratelimit.Limiter) (provider.Client, error) {
	options := []request.ClientOption{
		request.WithThrottle(&request.Throttle{}),
		request.WithMaxRetries(s.booted.Retries),
		request.WithRetryableStatus(http.StatusTooManyRequests, http.StatusBadGateway),
		request.WithProxy(held.Proxy),
	}
	if limit != nil {
		options = append(options, request.WithRateLimiter(limit))
	}
	built := provider.Config{
		Name: held.Name, AccountID: config.DebridAccountID(held.Name), APIKey: key,
		UserAgent: cmp.Or(held.UserAgent, "Decypharr/"+version.GetInfo().String()),
		HTTP:      request.New(s.logs.New(held.Name), s.TLS, options...), AllowFile: s.fileAllowed,
	}
	switch held.Provider {
	case realDebrid:
		return realdebrid.New(built)
	case allDebrid:
		return alldebrid.New(built)
	case debridLink:
		return debridlink.New(built)
	case premium:
		return premiumize.New(built)
	case torBox:
		return torbox.New(built)
	}
	return nil, fmt.Errorf("%w: %q", errUnsupportedDebrid, held.Provider)
}

func (s *Service) fileAllowed(name string, size int64) bool {
	return s.Config.Get().ValidateFileAllowed(name, size) == nil
}

func (s *Service) legacyClient(held config.Debrid, limits map[string]ratelimit.Limiter) (debrid.Client, error) {
	options := debridtypes.ProviderOptions{
		Retries:      s.booted.Retries,
		ValidateFile: func(name string, size int64) error { return s.Config.Get().ValidateFileAllowed(name, size) },
		Logger:       s.logs.New(held.Name), TLSConfig: s.TLS, Bandwidth: s.Bandwidth,
	}
	switch held.Provider {
	case realDebrid:
		return legacyrealdebrid.New(held, limits, options)
	case allDebrid:
		return legacyalldebrid.New(held, limits, options)
	case debridLink:
		return legacydebridlink.New(held, limits, options)
	case premium:
		return legacypremiumize.New(held, limits, options)
	case torBox:
		return legacytorbox.New(held, limits, options)
	}
	return nil, fmt.Errorf("%w: %q", errUnsupportedDebrid, held.Provider)
}

func (s *Service) providers() []provider.Client {
	out := make([]provider.Client, 0, len(s.accounts))
	for _, account := range s.accounts {
		out = append(out, account.client)
	}
	return out
}

func (s *Service) linkAccounts() []library.LinkAccount {
	var out []library.LinkAccount
	for _, account := range s.accounts {
		lifetime, err := utils.ParseDuration(account.config.AutoExpireLinksAfter)
		if err != nil {
			lifetime = 0
		}
		for _, client := range account.downloads {
			out = append(out, library.LinkAccount{
				Owner: account.client, Client: client, Lifetime: lifetime,
				BillsRanges: account.config.Provider == torBox,
			})
		}
	}
	return out
}
