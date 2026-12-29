package arr

import (
	"cmp"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"golang.org/x/sync/singleflight"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/request"
	"github.com/sirrobot01/decypharr/internal/utils"
)

// Service owns every configured Arr instance and every call made to one.
type Service struct {
	mu    sync.RWMutex
	arrs  map[string]Arr
	added func(name string)

	config   *config.Store
	client   *request.Client
	mutation *request.Client
	logger   zerolog.Logger
	cleanups singleflight.Group
	// cleanupFailing holds the arrs whose last queue cleanup failed. Guarded by mu.
	cleanupFailing map[string]bool
	// importFailures tracks stuck manual imports per arr, then downloadID. Guarded by mu.
	importFailures map[string]map[string]importFailure
	// pendingSearches holds, per arr then queue record ID, the blocklisted records whose episode search is still owed. Guarded by mu.
	pendingSearches map[string]map[int]pendingSearch
	// ledger keeps pendingSearches on disk, nil when no data directory was given.
	ledger *searchLedger
	// ledgerClosed is set once Close closed the ledger: a service that had one never goes back to having none.
	ledgerClosed bool
	now          func() time.Time
	// guard limits how fast queue cleanup blocklists downloads.
	guard *queueGuard
	// lifetime ends when Close is called; the waits for background work, such as a canary probe, are tied to it.
	lifetime context.Context
	stop     context.CancelFunc
}

// readRetries is how many times the shared client retries an Arr read.
const readRetries = 5

// Option configures a Service.
type Option func(*Service)

// WithLifetime ties the service's background work to parent: it ends when parent does or when Close is called,
// whichever comes first. The manager passes its task group's context, so a canary probe stops with the group.
func WithLifetime(parent context.Context) Option {
	return func(s *Service) {
		s.lifetime, s.stop = context.WithCancel(parent)
	}
}

// closeContext is a context that ends when its channel is closed and has no parent, for a service that was given
// no lifetime of its own: Close alone ends its background work.
type closeContext struct{ done <-chan struct{} }

func (closeContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c closeContext) Done() <-chan struct{}     { return c.done }
func (closeContext) Value(any) any               { return nil }
func (c closeContext) Err() error {
	select {
	case <-c.done:
		return context.Canceled
	default:
		return nil
	}
}

// New builds the service from the Arr instances configured in cfg. The
// instance list and queue cleanup rules are read live from cfg.
func New(cfg *config.Store, tlsConfig *tls.Config, log zerolog.Logger, options ...Option) *Service {
	done := make(chan struct{})
	var closeOnce sync.Once
	service := &Service{
		lifetime:        closeContext{done: done},
		stop:            func() { closeOnce.Do(func() { close(done) }) },
		arrs:            make(map[string]Arr),
		cleanupFailing:  make(map[string]bool),
		importFailures:  make(map[string]map[string]importFailure),
		pendingSearches: make(map[string]map[int]pendingSearch),
		now:             time.Now,
		guard:           newQueueGuard(),
		config:          cfg,
		logger:          log,
		client: request.New(
			log,
			tlsConfig,
			request.WithTimeout(0),
			request.WithMaxRetries(readRetries),
		),
		// Mutations are not retried: a repeated blocklist or search is a second
		// user-visible action, not a second read.
		mutation: request.New(
			log,
			tlsConfig,
			request.WithTimeout(0),
			request.WithMaxRetries(0),
		),
	}
	for _, option := range options {
		option(service)
	}
	for _, configured := range cfg.Get().Arrs {
		instance := fromConfig(configured)
		if !instance.Reachable() || utils.ValidateURL(instance.Host) != nil {
			continue
		}
		service.arrs[instance.Name] = instance
	}
	return service
}

func (s *Service) Get(name string) (Arr, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	instance, ok := s.arrs[name]
	return instance, ok
}

// MatchCredentials checks saved Arr credentials without a network request.
// An empty category matches any Arr, which lets a client log in before it
// sends its category. An empty host matches on the API key alone (a Bearer
// key). An Arr registered from client credentials is never trusted unless the
// same credentials are also saved in the config.
func (s *Service) MatchCredentials(category, host, token string) (Arr, bool) {
	if token == "" {
		return Arr{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for name, instance := range s.arrs {
		if category != "" && name != category {
			continue
		}
		if (host != "" && host != instance.Host) ||
			subtle.ConstantTimeCompare([]byte(token), []byte(instance.Token)) != 1 {
			continue
		}
		if instance.Source != SourceAuto || s.savedCredentials(name, instance.Host, token) {
			return instance, true
		}
	}
	return Arr{}, false
}

// savedCredentials reports whether the config holds name with this host and
// token. Caller must hold s.mu.
func (s *Service) savedCredentials(name, host, token string) bool {
	return slices.ContainsFunc(s.config.Get().Arrs, func(configured config.Arr) bool {
		return configured.Name == name && configured.Host == host &&
			subtle.ConstantTimeCompare([]byte(token), []byte(strings.TrimSpace(configured.Token))) == 1
	})
}

// GetOrCreate returns a placeholder for a category with no configured Arr, so
// a download can still be categorised.
func (s *Service) GetOrCreate(name string) Arr {
	if name == "" {
		name = "uncategorized"
	}
	if instance, ok := s.Get(name); ok {
		return instance
	}
	return Arr{Name: name, Type: inferType("", name), Source: SourceManual}
}

func (s *Service) All() []Arr {
	s.mu.RLock()
	defer s.mu.RUnlock()
	instances := slices.Collect(maps.Values(s.arrs))
	slices.SortFunc(instances, func(left, right Arr) int {
		return cmp.Compare(left.Name, right.Name)
	})
	return instances
}

func (s *Service) AddOrUpdate(instance Arr) {
	if !instance.Reachable() || utils.ValidateURL(instance.Host) != nil {
		return
	}
	if instance.Type == "" {
		instance.Type = inferType(instance.Host, instance.Name)
	}
	s.mu.Lock()
	_, existed := s.arrs[instance.Name]
	s.arrs[instance.Name] = instance
	hook := s.added
	s.mu.Unlock()
	if !existed && hook != nil {
		hook(instance.Name)
	}
}

func (s *Service) SetAddedHook(fn func(name string)) {
	s.mu.Lock()
	s.added = fn
	s.mu.Unlock()
}

func (s *Service) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.arrs)
}

// SyncFromConfig applies a save; an Arr in previous but not in configured was removed by it.
func (s *Service) SyncFromConfig(previous, configured []config.Arr) {
	updated := make(map[string]Arr, len(configured))
	for _, c := range configured {
		updated[c.Name] = fromConfig(c)
	}
	removed := make(map[string]bool, len(previous))
	for _, c := range previous {
		removed[c.Name] = true
	}

	s.mu.Lock()
	for name, current := range s.arrs {
		instance, ok := updated[name]
		if !ok {
			if !removed[name] {
				updated[name] = current
			}
			continue
		}
		// Keep the resolved host only when the configured one is unusable.
		if utils.ValidateURL(instance.Host) != nil {
			instance.Host = current.Host
		}
		instance.Token = cmp.Or(instance.Token, current.Token)
		updated[name] = instance
	}
	var added []string
	for name := range updated {
		if _, existed := s.arrs[name]; !existed {
			added = append(added, name)
		}
	}
	s.arrs = updated
	hook := s.added
	s.mu.Unlock()
	if hook != nil {
		slices.Sort(added)
		for _, name := range added {
			hook(name)
		}
	}
}

func (s *Service) SyncToConfig() []config.Arr {
	configured := s.config.Get().Arrs
	merged := make(map[string]config.Arr)
	for _, c := range configured {
		if c.Host == "" || c.Token == "" {
			continue
		}
		merged[c.Name] = c
	}

	for _, instance := range s.All() {
		existing, ok := merged[instance.Name]
		if !ok {
			merged[instance.Name] = instance.toConfig()
			continue
		}
		if utils.ValidateURL(instance.Host) == nil && instance.Host != existing.Host {
			existing.Host, existing.Token = instance.Host, instance.Token
		}
		existing.Token = cmp.Or(existing.Token, instance.Token)
		existing.SkipRepair = instance.SkipRepair
		existing.DownloadUncached = instance.DownloadUncached
		existing.SelectedDebrid = instance.SelectedDebrid
		merged[instance.Name] = existing
	}

	ordered := make([]config.Arr, 0, len(merged))
	take := func(name string) {
		if entry, ok := merged[name]; ok {
			ordered = append(ordered, entry)
			delete(merged, name)
		}
	}
	for _, c := range configured {
		take(c.Name)
	}
	for _, name := range slices.Sorted(maps.Keys(merged)) {
		take(name)
	}
	return ordered
}

// ResolveType records the application an instance reported, so a name that
// does not say "sonarr" or "radarr" is still classified correctly.
func (s *Service) ResolveType(ctx context.Context, name string) Type {
	instance, ok := s.Get(name)
	if !ok {
		return Others
	}
	if instance.Type == Sonarr || instance.Type == Radarr {
		return instance.Type
	}
	kind, err := s.Probe(ctx, instance)
	if err != nil {
		s.logger.Debug().Err(err).Str("arr", name).Msg("Could not detect arr type")
		return instance.Type
	}
	if kind == Others {
		return instance.Type
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if current, found := s.arrs[name]; found {
		current.Type = kind
		s.arrs[name] = current
	}
	return kind
}

// CleanupQueues runs the configured queue cleanup rules against every
// instance, one run per instance at a time.
func (s *Service) CleanupQueues(ctx context.Context) {
	var wg sync.WaitGroup
	for _, instance := range s.All() {
		// Prowlarr manages indexers and has no download queue.
		if instance.Type == Prowlarr {
			continue
		}
		wg.Go(func() {
			_, err, _ := s.cleanups.Do(instance.Name, func() (any, error) {
				return nil, s.CleanupQueue(ctx, instance.Name)
			})
			s.reportCleanup(instance.Name, err)
		})
	}
	wg.Wait()
}

// reportCleanup logs a cleanup outcome when an arr's state changes. Cleanup
// runs every 10s, so an arr that stays down would otherwise log an error on
// every tick.
func (s *Service) reportCleanup(name string, err error) {
	s.mu.Lock()
	wasFailing := s.cleanupFailing[name]
	if err != nil {
		s.cleanupFailing[name] = true
	} else {
		delete(s.cleanupFailing, name)
	}
	s.mu.Unlock()

	switch {
	case err != nil && !wasFailing:
		s.logger.Error().
			Err(err).
			Str("arr", name).
			Msg("Failed to clean up arr queue; retrying quietly until it recovers")
	case err != nil:
		s.logger.Debug().Err(err).Str("arr", name).Msg("Arr queue cleanup still failing")
	case wasFailing:
		s.logger.Info().Str("arr", name).Msg("Arr queue cleanup recovered")
	}
}

func (s *Service) instance(name string) (Arr, error) {
	instance, ok := s.Get(name)
	if !ok || !instance.Reachable() {
		return Arr{}, fmt.Errorf("%w: %q", ErrNotConfigured, name)
	}
	return instance, nil
}

func (s *Service) instanceOfType(name string, want Type) (Arr, error) {
	instance, err := s.instance(name)
	if err != nil {
		return Arr{}, err
	}
	if instance.Type != want {
		return Arr{}, fmt.Errorf("%w: arr %q is %s, want %s", ErrUnsupportedType, name, instance.Type, want)
	}
	return instance, nil
}

// Refused reports how many illegal moves the queue guard's buckets refused.
func (s *Service) Refused() uint64 {
	if s == nil || s.guard == nil {
		return 0
	}
	return s.guard.refused.Load()
}
