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
	info      *DebridClient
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
	mainLimit := utils.ParseRateLimit(held.RateLimit)
	downloadLimit := utils.ParseRateLimit(cmp.Or(held.DownloadRateLimit, held.RateLimit))
	throttle := &request.Throttle{}
	out := debridAccount{config: held}
	var err error
	if out.client, err = s.providerClient(held, held.APIKey, mainLimit, throttle); err != nil {
		return debridAccount{}, err
	}
	seenKeys := make(map[string]struct{}, len(held.DownloadAPIKeys))
	for _, key := range held.DownloadAPIKeys {
		if key == "" {
			continue
		}
		if _, dup := seenKeys[key]; dup {
			continue
		}
		seenKeys[key] = struct{}{}
		if key == held.APIKey {
			out.downloads = append(out.downloads, out.client)
			continue
		}
		extra, extraErr := s.providerClient(held, key, downloadLimit, &request.Throttle{})
		if extraErr != nil {
			return debridAccount{}, extraErr
		}
		out.downloads = append(out.downloads, extra)
	}
	if out.info, err = s.debridInfo(held, mainLimit, throttle); err != nil {
		return debridAccount{}, err
	}
	return out, nil
}

func (s *Service) providerClient(
	held config.Debrid,
	key string,
	limit ratelimit.Limiter,
	throttle *request.Throttle,
) (provider.Client, error) {
	options := []request.ClientOption{
		request.WithThrottle(throttle),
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

func (s *Service) debridInfo(
	held config.Debrid,
	limit ratelimit.Limiter,
	throttle *request.Throttle,
) (*DebridClient, error) {
	headers := map[string]string{
		"Authorization": "Bearer " + held.APIKey,
		"User-Agent":    cmp.Or(held.UserAgent, "Decypharr/"+version.GetInfo().String()),
	}
	options := []request.ClientOption{
		request.WithHeaders(headers),
		request.WithThrottle(throttle),
		request.WithMaxRetries(s.booted.Retries),
		request.WithRetryableStatus(
			http.StatusTooManyRequests,
			http.StatusBadGateway,
			http.StatusServiceUnavailable,
			http.StatusGatewayTimeout,
		),
		request.WithProxy(held.Proxy),
	}
	if limit != nil {
		options = append(options, request.WithRateLimiter(limit))
	}
	downloadClient := speedTestDownloadClient(s.TLS, s.Bandwidth, held.Proxy)
	return newDebridClient(held, request.New(s.logs.New(held.Name), s.TLS, options...), downloadClient)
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
