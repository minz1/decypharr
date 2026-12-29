package manager

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"go.uber.org/ratelimit"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/utils"
	debrid "github.com/sirrobot01/decypharr/pkg/debrid/common"
	"github.com/sirrobot01/decypharr/pkg/debrid/providers/alldebrid"
	"github.com/sirrobot01/decypharr/pkg/debrid/providers/debridlink"
	"github.com/sirrobot01/decypharr/pkg/debrid/providers/premiumize"
	"github.com/sirrobot01/decypharr/pkg/debrid/providers/realdebrid"
	"github.com/sirrobot01/decypharr/pkg/debrid/providers/torbox"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

var (
	ErrUnsupportedDebridProvider = errors.New("unsupported debrid provider")
)

func (m *Manager) ProviderClient(name string) debrid.Client {
	client, ok := m.clients.Load(name)
	if !ok {
		return nil
	}
	return client
}

func (m *Manager) initDebridClients(opts []Option) {
	for _, dc := range m.config.Debrids {
		client, err := m.createClient(dc)
		if err != nil {
			m.logger.Error().Err(err).Str("debrid", dc.Name).Msg("Failed to create debrid client")
			continue
		}
		m.clients.Store(dc.Name, client)
	}
	for _, opt := range opts {
		opt(m)
	}
}

// startProfileFetches fetches each Real-Debrid client's profile as a work task, once the manager starts: the client
// caches it, and a stop ends the call. Other providers fetch theirs when asked.
func (m *Manager) startProfileFetches() {
	m.clients.Range(func(name string, client debrid.Client) bool {
		if client.Config().Provider != "realdebrid" {
			return true
		}
		if err := m.work.Go("rd-profile", func(ctx context.Context) error {
			if _, err := client.GetProfile(ctx); err != nil && !stopped(ctx) {
				m.logger.Error().Err(err).Str("debrid", name).Msg("Failed to get RealDebrid profile")
			}
			return nil
		}); err != nil {
			m.logger.Debug().Err(err).Str("debrid", name).Msg("Manager stopping; RealDebrid profile not fetched")
		}
		return true
	})
}

// createClient creates a debrid client based on configuration.
func (m *Manager) createClient(dc config.Debrid) (debrid.Client, error) {
	var client debrid.Client
	var err error

	rateLimits := map[string]ratelimit.Limiter{}

	mainRL := utils.ParseRateLimit(dc.RateLimit)
	repairRL := utils.ParseRateLimit(cmp.Or(dc.RepairRateLimit, dc.RateLimit))
	downloadRL := utils.ParseRateLimit(cmp.Or(dc.DownloadRateLimit, dc.RateLimit))

	rateLimits["main"] = mainRL
	rateLimits["repair"] = repairRL
	rateLimits["download"] = downloadRL

	options := types.ProviderOptions{
		Retries: m.config.Retries,
		ValidateFile: func(name string, size int64) error {
			return m.store.Get().ValidateFileAllowed(name, size)
		},
		Logger:    m.logs.New(dc.Name),
		TLSConfig: m.tlsConfig,
		Bandwidth: m.bandwidth,
	}

	switch dc.Provider {
	case "realdebrid":
		client, err = realdebrid.New(dc, rateLimits, options)
	case "alldebrid":
		client, err = alldebrid.New(dc, rateLimits, options)
	case "torbox":
		client, err = torbox.New(dc, rateLimits, options)
	case "debridlink":
		client, err = debridlink.New(dc, rateLimits, options)
	case "premiumize":
		client, err = premiumize.New(dc, rateLimits, options)
	default:
		return nil, ErrUnsupportedDebridProvider
	}

	if err != nil {
		return nil, err
	}

	return client, nil
}

// FilterDebrid returns clients that match the filter function.
func (m *Manager) FilterDebrid(filter func(debrid.Client) bool) []debrid.Client {
	type prioritizedClient struct {
		name   string
		client debrid.Client
	}

	var filtered []prioritizedClient

	m.clients.Range(func(key string, client debrid.Client) bool {
		if client != nil && filter(client) {
			filtered = append(filtered, prioritizedClient{
				name:   key,
				client: client,
			})
		}
		return true
	})

	slices.SortFunc(filtered, func(a, b prioritizedClient) int {
		if priority := cmp.Compare(a.client.Config().Priority, b.client.Config().Priority); priority != 0 {
			return priority
		}
		return cmp.Compare(a.name, b.name)
	})

	clients := make([]debrid.Client, 0, len(filtered))
	for _, item := range filtered {
		clients = append(clients, item.client)
	}
	return clients
}

func (m *Manager) GetIngests() ([]types.IngestData, error) {
	// Use streaming to avoid loading all torrents into memory
	var ingests []types.IngestData
	err := m.storage.ForEach(func(torrent *storage.Entry) error {
		ingests = append(ingests, types.IngestData{
			Debrid: torrent.ActiveProvider,
			Name:   torrent.OriginalFilename,
			Hash:   torrent.InfoHash,
			Size:   torrent.Bytes,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ingests, nil
}

func (m *Manager) GetIngestsByDebrid(debridName string) ([]types.IngestData, error) {
	// Use streaming to avoid loading all torrents into memory
	var ingests []types.IngestData
	err := m.storage.ForEach(func(torrent *storage.Entry) error {
		if !torrent.HasProvider(debridName) {
			return nil
		}
		ingests = append(ingests, types.IngestData{
			Debrid: torrent.ActiveProvider,
			Name:   torrent.OriginalFilename,
			Hash:   torrent.InfoHash,
			Size:   torrent.Bytes,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ingests, nil
}

func (m *Manager) debridOrder() []string {
	if m.config == nil {
		return nil
	}
	order := make([]string, 0, len(m.config.Debrids))
	for _, d := range m.config.Debrids {
		order = append(order, d.Name)
	}
	return order
}

// Option adjusts a Manager right after its configured provider clients are built, before its queue is recovered.
type Option func(*Manager)

// WithClients replaces the clients of configured providers; a name the configuration does not list is ignored.
func WithClients(clients map[string]debrid.Client) Option {
	return func(m *Manager) {
		for _, name := range m.debridOrder() {
			if c, ok := clients[name]; ok {
				m.clients.Store(name, c)
			}
		}
	}
}
