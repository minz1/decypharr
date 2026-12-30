package nntp

import (
	"bufio"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/puzpuzpuz/xsync/v4"
	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/bandwidth"
	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/customerror"
	nntpyenc "github.com/sirrobot01/decypharr/internal/nntp/yenc"
	"github.com/sirrobot01/decypharr/internal/task"
	"github.com/sirrobot01/decypharr/internal/utils"
)

// ProviderPool manages connections for a single provider using a LIFO stack.
type ProviderPool struct {
	conns       []*connectionEntry // Stack: Push/Pop from end
	mu          sync.Mutex         // Protects conns slice only
	slots       chan struct{}      // Semaphore: capacity = max connections
	waiting     [workloadCount]int // Protected by Client.waitMu
	waitingMask atomic.Uint32
	max         int
	config      config.UsenetProvider
	activeConns sync.Map // *Connection → struct{}; tracks checked-out connections for force-close on shutdown

	// Dial cooldown: consecutive createConnection failures arm a backoff
	// window during which the any-provider scan routes around this provider
	// instead of paying a full dial/handshake timeout per acquisition. A
	// TCP-blackholed primary previously added the whole timeout to EVERY
	// checkout while a healthy secondary sat warm with pooled connections
	// (see BenchmarkAcquireDeadPrimary). The cooldown only ever reroutes:
	// when no eligible provider is warm, dials proceed regardless, so
	// single-provider setups keep their fail-fast behavior.
	dialFailStreak    atomic.Int32
	dialCooldownUntil atomic.Int64 // clock.now deadline; 0 = no cooldown
	lastDialErr       atomic.Pointer[error]
	clock             monoClock // the owning Client's
}

// maxDialCooldown caps the exponential dial backoff. Kept short relative to
// the DFS no-progress windows so a recovered provider is retried promptly.
const maxDialCooldown = 15 * time.Second

// maxDialBackoffShift caps the doubling of the dial cooldown (1s << 4 = 16s,
// clamped to maxDialCooldown).
const maxDialBackoffShift = 4

func (pp *ProviderPool) inDialCooldown() bool {
	until := pp.dialCooldownUntil.Load()
	return until != 0 && pp.clock.now() < until
}

func (pp *ProviderPool) noteDialFailure(err error) {
	pp.lastDialErr.Store(&err)
	streak := pp.dialFailStreak.Add(1)
	backoff := min(time.Second<<min(streak-1, maxDialBackoffShift), maxDialCooldown)
	pp.dialCooldownUntil.Store(pp.clock.now() + int64(backoff))
}

func (pp *ProviderPool) noteDialSuccess() {
	if pp.dialFailStreak.Load() != 0 {
		pp.dialFailStreak.Store(0)
		pp.dialCooldownUntil.Store(0)
	}
}

func (pp *ProviderPool) hasIdle() bool {
	pp.mu.Lock()
	n := len(pp.conns)
	pp.mu.Unlock()
	return n > 0
}

// isWarm reports whether this pool can plausibly produce a connection
// without dialing through an active cooldown: it isn't cooling down at all,
// has idle pooled connections, or has checked-out connections whose return
// will restock the pool.
func (pp *ProviderPool) isWarm() bool {
	if !pp.inDialCooldown() {
		return true
	}
	if pp.hasIdle() {
		return true
	}
	return len(pp.slots) > 0
}

// Client manages a pool of NNTP connections.
type Client struct {
	pools map[string]*ProviderPool // Map Key: config.UsenetProvider.ID()
	// orderedPools is index-aligned with providers so the per-acquisition
	// scan loops reach a provider's pool by index instead of building an
	// ID string (fmt.Sprintf + allocation) for a map lookup on every pass.
	orderedPools []*ProviderPool
	providers    []config.UsenetProvider
	logger       zerolog.Logger

	// Owned by this client and shared by its pools and connections: the
	// monotonic clock their timestamps use, the decoded-body buffers, the
	// pooled idle-connection entries and the stalled-body janitor.
	clock   monoClock
	bufs    *bodyBufPool
	entries sync.Pool
	janitor *bodyJanitor

	bandwidth *bandwidth.Limiter

	// tlsBase is the verified TLS configuration SSL providers specialize
	// with their server name (config.ProviderTLSConfig).
	tlsBase *tls.Config

	retries int // Number of retries per provider for transient errors

	// waitMu guards the priority queues of parked acquirers. releaseSlot hands
	// a freed slot directly to the oldest compatible waiter in the highest
	// priority class under this lock.
	waitMu  sync.Mutex
	waiters [workloadCount]waiterQueue
	// admission holds lock-free cumulative telemetry for contended connection
	// acquisitions. The uncontended path never touches these counters.
	admission [workloadCount]admissionMetrics
	// streamBackupWait is an opt-in latency budget for urgent playback. After
	// this long queued on the primary tier, demand may spill to a configured
	// backup provider. Zero preserves completion-only backup semantics.
	streamBackupWait       time.Duration
	streamBackupSpillovers atomic.Uint64
	totalCreated           atomic.Uint64
	// live holds every connection this client established (*Connection →
	// struct{}) until it is seen closed. Unlike a pool slot, which a dial or
	// handshake still in progress also holds, a member exists, so the open
	// gauge derived from it never exceeds totalCreated.
	live sync.Map

	// g owns every goroutine and lease of this client: the reaper, the janitor,
	// the conns-closer, dials and verify pings, and (as a child) the repair
	// chunks. Stopping it stops the client.
	g *task.Group

	// afterDialStoreHook is nil in production. Tests set it to run code between
	// a dial's stopped() pre-check and its activeConns.Store.
	afterDialStoreHook func()

	// Speed test results storage
	speedTestResults *xsync.Map[string, SpeedTestResult]

	// repairPool bounds the BatchStat chunks running at once across every
	// BatchStat call. Sized at construction from
	// repairConnectionPercent.
	repairPool *RepairPool

	// TCP socket buffer sizes (bytes) applied to every new connection. 0 means
	// "leave OS autotuning untouched". Sized from cfg.Usenet.Socket*Buffer.
	// At high RTT the receive buffer is the single-connection throughput cap
	// (≈ buffer ÷ RTT), so it must cover the bandwidth-delay product.
	sockReadBuf  int
	sockWriteBuf int

	// Pool lifecycle tuning, resolved at construction from the default
	// timeout constants with an optional cfg.Usenet.ConnIdleTimeout
	// override. Kept per-client so config reloads that rebuild the client
	// can't race connections still using the old one.
	idleTimeout    time.Duration // close pooled conns unused for this long
	staleThreshold time.Duration // verify-ping on checkout after this much inactivity
	pingInterval   time.Duration // reaper keepalive-ping cadence for idle conns
	pingTimeout    time.Duration // budget for a checkout verify-ping
	keepalivePing  time.Duration // budget for a reaper keepalive ping
	// handshakeTimeout bounds greeting + auth on dial; 0 = default.
	handshakeTimeout time.Duration
}

// SpeedTestResult holds the result of a provider speed test.
type SpeedTestResult struct {
	Provider  string    `json:"provider"`
	SpeedMBps float64   `json:"speed_mbps"`
	LatencyMs int64     `json:"latency_ms"`
	BytesRead int64     `json:"bytes_read"`
	TestedAt  time.Time `json:"tested_at"`
	Error     string    `json:"error,omitempty"`
}

// connectionEntry tracks a connection and its provider.
type connectionEntry struct {
	conn     *Connection
	provider config.UsenetProvider
	lastUsed time.Time
	// lastPing is when the reaper last keepalive-pinged this idle entry.
	// Kept separate from lastUsed so pings keep the session alive without
	// counting as use — idle expiry stays keyed to real work only.
	lastPing time.Time
}

// lastActivity returns the most recent proof the connection was alive:
// either real use or a successful keepalive ping.
func (e *connectionEntry) lastActivity() time.Time {
	if e.lastPing.After(e.lastUsed) {
		return e.lastPing
	}
	return e.lastUsed
}

// NNTP timeouts.
//
// defaultIdleTimeout is deliberately long: players read in bursts (fill their
// buffer, go quiet for tens of seconds, read again), and closing warm
// connections between bursts forces a TCP+TLS+AUTH reconnect storm on every
// resume — measured at ~38k reconnects/week in production with the old 20s
// value. Stale sessions are handled by keepalive DATE pings
// (defaultPingInterval, in the reaper) plus a verify-ping on checkout
// (defaultStaleThreshold), not by closing early.
const (
	// dialTimeout bounds connection establishment.
	dialTimeout = 10 * time.Second
	// tcpKeepAlive is the TCP keepalive interval.
	tcpKeepAlive = 30 * time.Second
	// defaultHandshakeTimeout bounds greeting + auth, and command writes.
	defaultHandshakeTimeout = 10 * time.Second
	// streamBodyTimeout is the read deadline for streaming segment data.
	streamBodyTimeout = 60 * time.Second
	// defaultPingTimeout bounds the verify-ping (DATE) on checkout. It is on
	// the critical path — a reader is already waiting — so it stays tight
	// and fails over to a fresh dial rather than waiting out a slow answer.
	defaultPingTimeout = 1500 * time.Millisecond
	// defaultKeepalivePingTimeout bounds the reaper's background keepalive
	// ping. Nobody waits on it, so it rides out queueing delay on a
	// saturated link; a dead path still costs only one of these per sweep
	// because the first timeout flushes the pool.
	defaultKeepalivePingTimeout = 5 * time.Second
	// defaultStaleThreshold: verify-ping connections idle longer than this.
	defaultStaleThreshold = 60 * time.Second
	// defaultIdleTimeout: close pooled connections unused for this long.
	defaultIdleTimeout = 5 * time.Minute
	// defaultPingInterval: keepalive-ping idle pooled connections whose last
	// activity (use or ping) is older than this.
	defaultPingInterval = 30 * time.Second
	// reaperInterval is how often idle connections are swept.
	reaperInterval = 5 * time.Second
)

// buildPools creates one ProviderPool per provider. Pools are keyed by
// provider ID (host:port/username), never bare host: dual-account setups
// list the same host twice, and host keying silently merged them into one
// pool with one account's connection cap.
func buildPools(providers []config.UsenetProvider, clock monoClock) (map[string]*ProviderPool, []*ProviderPool) {
	pools := make(map[string]*ProviderPool, len(providers))
	ordered := make([]*ProviderPool, len(providers))
	for i, p := range providers {
		pp := &ProviderPool{
			conns:  make([]*connectionEntry, 0, p.MaxConnections),
			slots:  make(chan struct{}, p.MaxConnections),
			max:    p.MaxConnections,
			config: p,
			clock:  clock,
		}
		pools[p.ID()] = pp
		ordered[i] = pp
	}
	return pools, ordered
}

type ClientOption func(*Client)

func WithBandwidth(l *bandwidth.Limiter) ClientOption {
	return func(c *Client) { c.bandwidth = l }
}

// NewClient creates a new connection manager whose goroutines run as tasks of
// g. The caller owns g: stopping it stops the client, and there is no Close.
// The repair pool's group is created first, so its chunks stop before the
// client's own tasks are cancelled.
func NewClient(g *task.Group, cfg *config.Config, log zerolog.Logger, opts ...ClientOption) (*Client, error) {
	// Clone: sorting and normalizing below must not mutate the shared config,
	// which other goroutines read concurrently.
	providers := slices.Clone(cfg.Usenet.Providers)
	if len(providers) == 0 {
		return nil, errors.New("no NNTP providers configured")
	}

	// Sort providers by priority (lower number = higher priority); stable so
	// equal priorities keep their configured order.
	slices.SortStableFunc(providers, func(a, b config.UsenetProvider) int {
		return cmp.Compare(a.Priority, b.Priority)
	})

	// Pre-normalize backbones once. excludes() runs on every connection
	// acquisition (potentially hundreds of times per second under load),
	// and the previous code re-ran strings.ToLower + TrimSpace per call
	// per provider, allocating a fresh string each time. Caching it here
	// turns the hot path into pure map lookups.
	for i := range providers {
		providers[i].Backbone = normalizeBackbone(providers[i].Backbone)
	}

	clock := newMonoClock()
	tlsBase, tlsErr := cfg.TLSClientConfig()
	if tlsErr != nil {
		return nil, tlsErr
	}
	pools, orderedPools := buildPools(providers, clock)
	repairGroup := g.Child("repair")
	cm := &Client{
		g:                g,
		tlsBase:          tlsBase,
		clock:            clock,
		bufs:             &bodyBufPool{},
		janitor:          newBodyJanitor(g),
		pools:            pools,
		orderedPools:     orderedPools,
		providers:        providers,
		retries:          cfg.Retries,
		logger:           log,
		speedTestResults: xsync.NewMap[string, SpeedTestResult](),
		sockReadBuf:      parseSockBuf(cfg.Usenet.SocketReadBuffer),
		sockWriteBuf:     parseSockBuf(cfg.Usenet.SocketWriteBuffer),
		idleTimeout:      defaultIdleTimeout,
		staleThreshold:   defaultStaleThreshold,
		pingInterval:     defaultPingInterval,
		pingTimeout:      defaultPingTimeout,
		keepalivePing:    defaultKeepalivePingTimeout,
	}
	for _, opt := range opts {
		opt(cm)
	}
	if value := cfg.Usenet.ConnIdleTimeout; value != "" {
		if d, err := utils.ParseDuration(value); err != nil || d <= 0 {
			cm.logger.Warn().Str("conn_idle_timeout", value).Msg("invalid conn_idle_timeout, using default")
		} else {
			cm.setIdleTimeout(d)
		}
	}
	if value := cfg.Usenet.StreamBackupWait; value != "" && value != "0" {
		if d, err := utils.ParseDuration(value); err != nil || d <= 0 {
			cm.logger.Warn().Str("stream_backup_wait", value).
				Msg("invalid stream_backup_wait, backup spillover disabled")
		} else {
			cm.streamBackupWait = d
		}
	}
	cm.repairPool = cm.newRepairPool(repairGroup, repairConnectionPercent)

	if err := cm.start(); err != nil {
		return nil, err
	}
	return cm, nil
}

// stopped reports whether the client's group has begun stopping. Every acquire
// path and every idle put checks it.
func (c *Client) stopped() bool {
	return c.g.Context().Err() != nil
}

// start launches the reaper and the conns-closer as tasks of the client's group.
func (c *Client) start() error {
	if err := c.g.Go("reaper", c.reaper); err != nil {
		return err
	}
	return c.g.Go("conns-closer", c.closeConns)
}

// closeConns is the conns-closer task. When the client's group is cancelled it
// closes every idle connection and every checked-out one, so in-flight reads
// and writes fail at once and their owners can finish. A dial that stores a
// connection after this sweep sees stopped() on its own recheck.
func (c *Client) closeConns(ctx context.Context) error {
	<-ctx.Done()
	totalClosed := 0
	for _, pp := range c.pools {
		pp.mu.Lock()
		for _, entry := range pp.conns {
			_ = entry.conn.Close()
			c.releaseConnectionEntry(entry)
			totalClosed++
		}
		pp.conns = nil
		pp.mu.Unlock()

		pp.activeConns.Range(func(key, _ any) bool {
			if conn, ok := key.(*Connection); ok {
				_ = conn.Close()
				totalClosed++
			}
			return true
		})
	}
	c.logger.Info().
		Int("total_closed", totalClosed).
		Msg("Connection manager closed")
	return nil
}

func (c *Client) acquireConnectionEntry(
	conn *Connection,
	provider config.UsenetProvider,
	lastUsed time.Time,
) *connectionEntry {
	entry, ok := c.entries.Get().(*connectionEntry)
	if !ok {
		entry = &connectionEntry{}
	}
	entry.conn = conn
	entry.provider = provider
	entry.lastUsed = lastUsed
	return entry
}

func (c *Client) releaseConnectionEntry(entry *connectionEntry) {
	if entry == nil {
		return
	}
	*entry = connectionEntry{}
	c.entries.Put(entry)
}

// setIdleTimeout applies a configured idle window and keeps the derived
// thresholds strictly inside it.
func (c *Client) setIdleTimeout(d time.Duration) {
	c.idleTimeout = d
	const halve = 2
	if c.staleThreshold >= d {
		c.staleThreshold = d / halve
	}
	if c.pingInterval >= d {
		c.pingInterval = d / halve
	}
	// A keepalive ping may not outlast the cadence it is issued at.
	c.keepalivePing = min(c.keepalivePing, c.pingInterval)
}

// put returns a connection to the pool and releases the slot.
func (c *Client) put(conn *Connection, provider config.UsenetProvider) {
	if conn == nil {
		return
	}

	pp := conn.pool
	if pp == nil {
		_ = conn.Close()
		return
	}

	pp.activeConns.Delete(conn) // Deregister from active tracking

	// Don't return closed connections to pool
	if conn.IsClosed() {
		_ = conn.Close()
		c.releaseSlot(pp)
		return
	}

	entry := c.acquireConnectionEntry(conn, provider, time.Now())

	// stopped() is read under pp.mu, which the conns-closer takes for its
	// idle drain: either the closer drains this entry or we see stopped.
	pp.mu.Lock()
	// Cap stack size (shouldn't happen with semaphore, but be safe)
	if c.stopped() || len(pp.conns) >= pp.max {
		pp.mu.Unlock()
		c.releaseConnectionEntry(entry)
		_ = conn.Close()
		c.releaseSlot(pp)
		return
	}
	pp.conns = append(pp.conns, entry) // Push to stack
	pp.mu.Unlock()

	c.releaseSlot(pp) // connection is now available for reuse
}

// release closes a connection without returning it (for error cases).
func (c *Client) release(conn *Connection) {
	if conn != nil {
		_ = conn.Close()
		if pp := conn.pool; pp != nil {
			pp.activeConns.Delete(conn) // Deregister from active tracking
			c.releaseSlot(pp)
		}
	}
}

// checkEntryHealth reports whether a pooled entry is still usable.
// pingTimedOut is true when the entry failed its staleness verify-ping by
// timing out rather than erroring immediately: a reset means the server
// dropped this one session, but a silent timeout means the network path is
// gone — and every older entry idling below it in the stack is dead too.
//
// The verify ping runs under a "pop" lease and is bounded by the client's
// group ctx only: popIdle never starts one for a caller that has gone.
func (c *Client) checkEntryHealth(entry *connectionEntry) (bool, bool) {
	if entry == nil || entry.conn == nil {
		return false, false
	}
	// Check if explicitly closed
	if entry.conn.IsClosed() {
		return false, false
	}
	if c.needsVerify(entry) {
		leave, err := c.g.Enter("pop")
		if err != nil {
			return false, false
		}
		defer leave()
		conn := entry.conn
		stop := context.AfterFunc(c.g.Context(), func() { _ = conn.Close() })
		defer stop()
		if pingErr := conn.ping(c.pingTimeout); pingErr != nil {
			return false, isTimeoutLike(pingErr)
		}
	}
	return true, false
}

// needsVerify reports whether a pooled entry must pass a verify ping before
// it is handed out: we haven't heard from it recently. A successful reaper
// keepalive counts as activity, so freshly-pinged connections skip the extra
// checkout round-trip.
func (c *Client) needsVerify(entry *connectionEntry) bool {
	return time.Since(entry.lastActivity()) > c.staleThreshold
}

// pushBackIdle returns an entry popIdle took, unverified and unchanged, to the
// top of pp's idle stack. Like put, it closes the connection instead when the
// client has stopped or the stack is full. A put between the pop and this
// push leaves the stale entry above a fresher one, so the stack's oldest-below
// order is best effort: a later ping-timeout flush may close a healthy
// connection, which costs one redial.
func (c *Client) pushBackIdle(pp *ProviderPool, entry *connectionEntry) {
	pp.mu.Lock()
	if c.stopped() || len(pp.conns) >= pp.max {
		pp.mu.Unlock()
		conn := entry.conn
		c.releaseConnectionEntry(entry)
		_ = conn.Close()
		return
	}
	pp.conns = append(pp.conns, entry)
	pp.mu.Unlock()
}

// flushIdle closes every idle pooled connection on pp. Called when a
// checkout verify-ping times out: sequentially discovering that each
// remaining pooled connection is also dead would stall the checkout for
// len(conns) × PingTimeout.
func (c *Client) flushIdle(pp *ProviderPool) {
	pp.mu.Lock()
	drained := pp.conns
	pp.conns = nil
	pp.mu.Unlock()
	for _, entry := range drained {
		conn := entry.conn
		c.releaseConnectionEntry(entry)
		_ = conn.Close()
	}
}

// isIdleExpired reports whether a pooled connection has gone unused (by
// real work, not keepalive pings) long enough to close.
func (c *Client) isIdleExpired(lastUsed time.Time, now time.Time) bool {
	if lastUsed.IsZero() {
		return false
	}
	return now.Sub(lastUsed) > c.idleTimeout
}

// ErrAllProvidersFailed marks an error returned after ExecuteWithFailover
// exhausted both its per-provider retries and provider failover; outer retry
// loops should not multiply attempts on it.
var ErrAllProvidersFailed = errors.New("all providers failed")

// IsAllProvidersFailed reports whether err carries ErrAllProvidersFailed.
func IsAllProvidersFailed(err error) bool {
	return errors.Is(err, ErrAllProvidersFailed)
}

// returnOrReleaseConn returns a connection to the pool or releases it if closed.
func (c *Client) returnOrReleaseConn(conn *Connection, provider config.UsenetProvider) {
	if conn == nil {
		return
	}
	if conn.IsClosed() {
		c.release(conn)
	} else {
		c.put(conn, provider)
	}
}

// getConnectionFromProvider gets a connection from a specific provider,
// parking in the shared waiter FIFO when the pool is saturated so releases
// hand it a slot directly alongside any-provider waiters. Dial cooldowns
// are ignored (allowDial=true): targeted callers — the repair BatchStat
// sweep — need this provider's answer specifically, and a prompt connection
// error is more accurate for them than a silent reroute.
func (c *Client) getConnectionFromProvider(
	ctx context.Context,
	workload Workload,
	provider config.UsenetProvider,
) (*Connection, config.UsenetProvider, error) {
	if !workload.valid() {
		return nil, provider, fmt.Errorf("invalid NNTP workload: %s", workload)
	}
	pp, ok := c.pools[provider.ID()]
	if !ok {
		return nil, provider, fmt.Errorf("provider pool not found: %s", provider.Host)
	}

	// Fast path: free slot, no queueing.
	if c.tryAcquireSlot(pp, workload) {
		conn, err := c.getOrCreateFromPool(ctx, pp, provider, true)
		if err != nil {
			c.releaseSlot(pp)
			return nil, provider, err
		}
		return conn, provider, nil
	}

	w := c.newQueuedWaiter(workload, []*ProviderPool{pp})
	c.register(w)
	if c.tryAcquireSlot(pp, workload) {
		// Won a raced slot directly; deregister drains any concurrent
		// handoff so the second slot is re-released, not leaked.
		c.deregister(w)
	} else {
		select {
		case got := <-w.handoff:
			pp = got
		case <-ctx.Done():
			c.deregister(w)
			c.finishWait(w, admissionCanceled)
			return nil, provider, ctx.Err()
		}
	}

	conn, err := c.getOrCreateFromPool(ctx, pp, provider, true)
	if err != nil {
		c.releaseSlot(pp)
		outcome := admissionFailed
		if ctx.Err() != nil {
			outcome = admissionCanceled
		}
		c.finishWait(w, outcome)
		return nil, provider, err
	}
	c.finishWait(w, admissionSucceeded)
	return conn, provider, nil
}

// safeExecute wraps fn execution with panic recovery.
func (c *Client) safeExecute(conn *Connection, fn func(conn *Connection) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			c.logger.Error().
				Interface("panic", r).
				Str("host", conn.address).
				Msg("Recovered from panic in NNTP operation")
			err = customerror.NewPanicError(r)
		}
	}()
	return fn(conn)
}

// getAnyAvailableConnection gets a connection from ANY provider that isn't excluded.
// Phase 1: Non-blocking scan of all eligible providers (fast path)
// Phase 2: If all busy, join the workload-aware admission queue
//
// Tiering: providers with Backup=true are NOT considered until every
// non-backup ("primary") provider is excluded. A primary's pool being
// merely busy is not enough — the caller waits for a primary slot to free
// up rather than dipping into a backup, unless urgent stream spillover was
// explicitly configured. The default matches the
// unlimited-primary + block-backup-for-completion model and prevents
// block providers from being billed for articles the primary could have
// served given a moment's patience.
//
// Within a tier, providers are still consumed opportunistically across
// hosts — so two unlimited primaries split load the way they do today.
func (c *Client) getAnyAvailableConnection(
	ctx context.Context,
	workload Workload,
) (*Connection, config.UsenetProvider, error) {
	return c.acquireAny(ctx, workload, providerExclusions{}, nil)
}

func (c *Client) acquireAny(
	ctx context.Context,
	workload Workload,
	exclusions providerExclusions,
	faults *acquireFaults,
) (*Connection, config.UsenetProvider, error) {
	if !workload.valid() {
		return nil, config.UsenetProvider{}, fmt.Errorf("invalid NNTP workload: %s", workload)
	}
	useBackups := !c.hasEligibleProviderInTier(exclusions, false)
	return c.getAnyAvailableConnectionInTier(ctx, workload, exclusions, useBackups, faults)
}

func (c *Client) hasEligibleProviderInTier(exclusions providerExclusions, backup bool) bool {
	for _, provider := range c.providers {
		if provider.Backup == backup && !exclusions.excludes(provider) {
			return true
		}
	}
	return false
}

func (c *Client) getAnyAvailableConnectionInTier(
	ctx context.Context,
	workload Workload,
	exclusions providerExclusions,
	useBackups bool,
	faults *acquireFaults,
) (*Connection, config.UsenetProvider, error) {
	// Phase 1: Non-blocking scan - try to get a free slot from any provider
	// within the current tier.
	conn, provider, eligibleCount := c.scanTier(ctx, workload, exclusions, useBackups, faults)
	if conn != nil {
		return conn, provider, nil
	}
	if eligibleCount == 0 {
		return nil, config.UsenetProvider{}, errors.New("no eligible providers available")
	}

	// Phase 2: All providers in this tier busy - block until a slot frees.
	// When the primary tier is in use this is the wait that lets a backup
	// remain idle rather than getting roped in.
	eligible := make([]*ProviderPool, 0, eligibleCount)
	for i, p := range c.providers {
		if p.Backup == useBackups && !exclusions.excludes(p) {
			eligible = append(eligible, c.orderedPools[i])
		}
	}

	if !useBackups && workload == WorkloadStreamDemand && c.streamBackupWait > 0 &&
		c.hasEligibleProviderInTier(exclusions, true) {
		waitCtx, cancel := context.WithTimeoutCause(ctx, c.streamBackupWait, errStreamBackupWaitElapsed)
		waited, waitedProvider, err := c.waitForConnection(waitCtx, workload, eligible, faults)
		// A connection that arrived as the wait expired is the primary tier's
		// answer: spilling over would orphan it and its slot.
		spillToBackup := waited == nil &&
			errors.Is(context.Cause(waitCtx), errStreamBackupWaitElapsed) && ctx.Err() == nil
		cancel()
		if spillToBackup {
			c.streamBackupSpillovers.Add(1)
			return c.getAnyAvailableConnectionInTier(ctx, workload, exclusions, true, faults)
		}
		return waited, waitedProvider, err
	}
	return c.waitForConnection(ctx, workload, eligible, faults)
}

// scanTier tries every eligible provider of one tier without blocking. It
// returns a connection when one was free, plus the tier's eligible count.
//
// Cooldowns are advisory reroutes, never a denial of service: skip a
// cooling-down provider only when some other eligible provider is warm
// (see ProviderPool.isWarm). When the whole tier is cold, dial anyway —
// otherwise a single-provider setup would trade its fail-fast behavior
// for a silent wait.
func (c *Client) scanTier(
	ctx context.Context,
	workload Workload,
	exclusions providerExclusions,
	useBackups bool,
	faults *acquireFaults,
) (*Connection, config.UsenetProvider, int) {
	ignoreCooldowns := true
	for i, p := range c.providers {
		if p.Backup == useBackups && !exclusions.excludes(p) && c.orderedPools[i].isWarm() {
			ignoreCooldowns = false
			break
		}
	}

	eligibleCount := 0
	for i, p := range c.providers {
		if p.Backup != useBackups || exclusions.excludes(p) {
			continue
		}
		eligibleCount++
		pp := c.orderedPools[i]
		if !ignoreCooldowns && !pp.isWarm() {
			faults.noteCooling(pp)
			continue // provider cooling down after dial failures; route around it
		}
		if !c.tryAcquireSlot(pp, workload) {
			continue
		}
		conn, err := c.getOrCreateFromPool(ctx, pp, p, ignoreCooldowns)
		if err != nil {
			c.releaseSlot(pp) // Release slot on error, try next provider
			faults.note(pp, err)
			continue
		}
		return conn, p, eligibleCount
	}
	return nil, config.UsenetProvider{}, eligibleCount
}

var errStreamBackupWaitElapsed = errors.New("stream primary-tier wait elapsed")

// waitForConnection blocks until a slot is available on any eligible
// provider. The waiter registers in its priority queue before each scan so a
// release between scan and park cannot be missed. Handoffs are strict across
// workload classes and approximately FIFO within each class.
func (c *Client) waitForConnection(
	ctx context.Context,
	workload Workload,
	eligible []*ProviderPool,
	faults *acquireFaults,
) (*Connection, config.UsenetProvider, error) {
	w := c.newQueuedWaiter(workload, eligible)

	// The fallback tick guards against a slot release that bypasses
	// releaseSlot turning into an indefinite park, and doubles as the
	// cooldown-expiry poll when every eligible provider is cold.
	const wakeFallback = 250 * time.Millisecond
	timer := time.NewTimer(wakeFallback)
	defer timer.Stop()

	var lastErr error
	for {
		if err := c.checkWaiterStop(ctx, w); err != nil {
			return nil, config.UsenetProvider{}, err
		}
		c.register(w)

		conn, cfg, done, err := c.tryScanEligible(ctx, w, workload, eligible, faults, &lastErr)
		if done {
			return conn, cfg, err
		}

		timer.Reset(wakeFallback)
		select {
		case pp := <-w.handoff:
			conn, cfg, done, err = c.claimHandoff(ctx, w, pp, faults, &lastErr)
			if done {
				return conn, cfg, err
			}
		case <-timer.C:
			c.deregister(w)
		case <-ctx.Done():
			c.deregister(w)
			c.finishWait(w, admissionCanceled)
			return nil, config.UsenetProvider{}, ctx.Err()
		}
	}
}

func (c *Client) checkWaiterStop(ctx context.Context, w *slotWaiter) error {
	if c.stopped() {
		c.finishWait(w, admissionFailed)
		return task.ErrStopped
	}
	if err := ctx.Err(); err != nil {
		c.finishWait(w, admissionCanceled)
		return err
	}
	return nil
}

func (c *Client) tryScanEligible(
	ctx context.Context,
	w *slotWaiter,
	workload Workload,
	eligible []*ProviderPool,
	faults *acquireFaults,
	lastErr *error,
) (*Connection, config.UsenetProvider, bool, error) {
	scan := c.scanEligible(ctx, workload, eligible, faults)
	if scan.conn != nil {
		c.deregister(w)
		c.finishWait(w, admissionSucceeded)
		return scan.conn, scan.pool.config, true, nil
	}
	if err := ctx.Err(); err != nil {
		c.deregister(w)
		c.finishWait(w, admissionCanceled)
		return nil, config.UsenetProvider{}, true, err
	}
	if scan.err != nil {
		*lastErr = scan.err
	}
	// Every provider had a free slot and failed to produce a connection:
	// surface the error instead of spinning on dial failures.
	if scan.busy == 0 && scan.failed > 0 {
		c.deregister(w)
		c.finishWait(w, admissionFailed)
		return nil, config.UsenetProvider{}, true, *lastErr
	}
	return nil, config.UsenetProvider{}, false, nil
}

// claimHandoff consumes a slot token handed off on pp. The releaser already
// removed w from the queue, so claimHandoff must release pp on any failure.
func (c *Client) claimHandoff(
	ctx context.Context,
	w *slotWaiter,
	pp *ProviderPool,
	faults *acquireFaults,
	lastErr *error,
) (*Connection, config.UsenetProvider, bool, error) {
	if err := ctx.Err(); err != nil {
		c.releaseSlot(pp)
		c.finishWait(w, admissionCanceled)
		return nil, config.UsenetProvider{}, true, err
	}
	conn, err := c.getOrCreateFromPool(ctx, pp, pp.config, false)
	if err == nil {
		c.finishWait(w, admissionSucceeded)
		return conn, pp.config, true, nil
	}
	c.releaseSlot(pp)
	if ctxErr := ctx.Err(); ctxErr != nil {
		c.finishWait(w, admissionCanceled)
		return nil, config.UsenetProvider{}, true, ctxErr
	}
	faults.note(pp, err)
	if !errors.Is(err, errDialCooldown) {
		*lastErr = err
	}
	return nil, config.UsenetProvider{}, false, nil
}

// eligibleScan is the result of one non-blocking pass over eligible pools.
type eligibleScan struct {
	conn   *Connection
	pool   *ProviderPool
	busy   int
	failed int
	err    error // last dial failure, if any
}

// scanEligible tries each eligible pool once without blocking, honoring dial
// cooldowns while any pool is warm.
func (c *Client) scanEligible(
	ctx context.Context,
	workload Workload,
	eligible []*ProviderPool,
	faults *acquireFaults,
) eligibleScan {
	var scan eligibleScan
	ignoreCooldowns := !slices.ContainsFunc(eligible, (*ProviderPool).isWarm)
	for _, pp := range eligible {
		if ctx.Err() != nil {
			return scan
		}
		if !ignoreCooldowns && !pp.isWarm() {
			faults.noteCooling(pp)
			continue
		}
		if !c.tryAcquireSlot(pp, workload) {
			scan.busy++
			continue
		}
		conn, err := c.getOrCreateFromPool(ctx, pp, pp.config, ignoreCooldowns)
		if err == nil {
			scan.conn, scan.pool = conn, pp
			return scan
		}
		c.releaseSlot(pp)
		if ctx.Err() != nil {
			return scan
		}
		faults.note(pp, err)
		if errors.Is(err, errDialCooldown) {
			// Raced into a cooldown (pool drained after the isWarm check):
			// wait it out, don't surface it.
			scan.busy++
		} else {
			if !IsTransientError(scan.err) {
				scan.err = err
			}
			scan.failed++
		}
	}
	return scan
}

type acquireFaults struct {
	failed    bool
	transient error
}

func (f *acquireFaults) note(pp *ProviderPool, err error) {
	if f == nil {
		return
	}
	f.failed = true
	if errors.Is(err, errDialCooldown) {
		f.noteCooling(pp)
		return
	}
	f.keep(err)
}

func (f *acquireFaults) noteCooling(pp *ProviderPool) {
	if f == nil {
		return
	}
	if err := pp.lastDialErr.Load(); err != nil {
		f.keep(*err)
	}
}

func (f *acquireFaults) keep(err error) {
	if f.transient == nil && IsTransientError(err) {
		f.transient = err
	}
}

// errDialCooldown is returned by getOrCreateFromPool when the pool has no
// idle connection and new dials are suppressed by an active cooldown.
var errDialCooldown = errors.New("provider dials cooling down after failures")

// getOrCreateFromPool tries to get an existing connection from pool, or creates a new one.
// Caller must have already acquired a slot from pp.slots. allowDial=false
// makes an active dial cooldown return errDialCooldown instead of dialing;
// pooled connections are always eligible regardless.
func (c *Client) getOrCreateFromPool(
	ctx context.Context,
	pp *ProviderPool,
	provider config.UsenetProvider,
	allowDial bool,
) (*Connection, error) {
	// Try to get existing connection from pool (quick lock)
	for {
		if c.stopped() {
			return nil, task.ErrStopped
		}
		conn, popped, err := c.popIdle(ctx, pp)
		if err != nil {
			return nil, err
		}
		if conn != nil {
			return conn, nil
		}
		if !popped {
			break
		}
	}

	// No pooled connection available, create new one
	if !allowDial && pp.inDialCooldown() {
		return nil, errDialCooldown
	}
	return c.dial(ctx, pp, provider)
}

// popIdle takes the freshest idle connection from pp (LIFO) and verifies it.
// It returns the checked-out connection, or popped=false when the pool had no
// idle connection. popped=true with no connection means the entry was dropped
// and the caller should try the next one.
func (c *Client) popIdle(ctx context.Context, pp *ProviderPool) (*Connection, bool, error) {
	pp.mu.Lock()
	n := len(pp.conns)
	if n == 0 {
		pp.mu.Unlock()
		return nil, false, nil
	}
	entry := pp.conns[n-1]
	pp.conns[n-1] = nil // Avoid memory leak
	pp.conns = pp.conns[:n-1]
	pp.mu.Unlock()

	if c.isIdleExpired(entry.lastUsed, time.Now()) {
		dead := entry.conn
		c.releaseConnectionEntry(entry)
		_ = dead.Close()
		return nil, true, nil
	}

	// A caller that has already gone gets no verdict on an entry that needs a
	// verify ping: the entry may well be healthy, so it goes back on the
	// stack untouched and the caller gets its ctx error.
	if ctxErr := ctx.Err(); ctxErr != nil && c.needsVerify(entry) {
		c.pushBackIdle(pp, entry)
		return nil, true, ctxErr
	}

	// Health check outside lock
	healthy, pingTimedOut := c.checkEntryHealth(entry)
	conn := entry.conn
	c.releaseConnectionEntry(entry)
	if healthy {
		conn.pool = pp                         // already set at creation; kept authoritative
		pp.activeConns.Store(conn, struct{}{}) // Register as active (checked-out)
		// Store, then recheck: the conns-closer runs after the ctx is
		// cancelled and then ranges activeConns, so either it sees
		// this conn or we see stopped().
		if c.stopped() {
			pp.activeConns.Delete(conn)
			_ = conn.Close()
			return nil, true, task.ErrStopped
		}
		return conn, true, nil
	}
	// Unhealthy - close and try next pooled connection
	_ = conn.Close()
	if pingTimedOut {
		// The freshest pooled connection timed out its verify ping:
		// the path to this provider is gone and the older entries
		// share its fate. Close them all now instead of paying
		// PingTimeout for each in sequence.
		c.flushIdle(pp)
	}
	// A caller that went away during the verify must not go on to
	// verify (and close) the rest of the pool.
	return nil, true, ctx.Err()
}

// dial opens a new connection to pp's provider under a "dial" lease, on the
// caller's ctx also cancelled by the client's group, and registers it as
// checked out.
func (c *Client) dial(ctx context.Context, pp *ProviderPool, provider config.UsenetProvider) (*Connection, error) {
	leave, err := c.g.Enter("dial")
	if err != nil {
		return nil, err
	}
	defer leave()
	dialCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(c.g.Context(), cancel)()

	conn, err := c.createConnection(dialCtx, provider)
	if err != nil {
		if dialCtx.Err() == nil {
			pp.noteDialFailure(err)
		} else if c.stopped() {
			return nil, task.ErrStopped
		}
		return nil, err
	}
	if c.stopped() {
		_ = conn.Close()
		return nil, task.ErrStopped
	}
	if hook := c.afterDialStoreHook; hook != nil {
		hook()
	}
	pp.noteDialSuccess()
	c.totalCreated.Add(1)
	c.openConnections() // forget the closed ones so the set stays bounded
	c.live.Store(conn, struct{}{})
	conn.pool = pp                         // identity for put/release routing
	pp.activeConns.Store(conn, struct{}{}) // Register as active (checked-out)
	// Store, then recheck (see the pooled path above).
	if c.stopped() {
		pp.activeConns.Delete(conn)
		_ = conn.Close()
		return nil, task.ErrStopped
	}
	return conn, nil
}

// parseSockBuf converts a size string ("4MB") to a byte count for SO_RCVBUF/
// SO_SNDBUF. Empty/"0"/invalid/negative → 0, meaning "leave OS autotuning
// untouched". Clamped to a sane ceiling so a typo can't request gigabytes.
func parseSockBuf(s string) int {
	n, err := config.ParseSize(s)
	if err != nil || n <= 0 {
		return 0
	}
	const maxSockBuf = 256 << 20 // 256MB
	if n > maxSockBuf {
		n = maxSockBuf
	}
	return int(n)
}

// socketControl returns a Dialer.Control hook that sets SO_RCVBUF/SO_SNDBUF on
// the socket *before* connect, so the SYN advertises a window scale large
// enough for the configured buffer — the part that actually matters at high
// RTT. Returns nil (no hook, zero overhead) when both sizes are 0. The OS
// still caps the effective size (Linux net.core.rmem_max/wmem_max, macOS
// kern.ipc.maxsockbuf); those sysctls must be raised to realise large windows.
func (c *Client) socketControl() func(network, address string, rc syscall.RawConn) error {
	rb, wb := c.sockReadBuf, c.sockWriteBuf
	if rb <= 0 && wb <= 0 {
		return nil
	}
	return func(_, _ string, rc syscall.RawConn) error {
		return rc.Control(func(fd uintptr) {
			setSocketBuffers(fd, rb, wb)
		})
	}
}

// tuneTCP applies TCP_NODELAY and (re)applies the configured socket buffers
// on the established connection. The pre-connect Control hook does the work
// that matters for window scaling; this reinforces the sizes post-dial and
// covers the TLS-wrapped path. Sizes of 0 are skipped so OS autotuning is
// preserved when the operator opted into it.
func (c *Client) tuneTCP(tcpConn *net.TCPConn) {
	_ = tcpConn.SetNoDelay(true)
	if c.sockReadBuf > 0 {
		_ = tcpConn.SetReadBuffer(c.sockReadBuf)
	}
	if c.sockWriteBuf > 0 {
		_ = tcpConn.SetWriteBuffer(c.sockWriteBuf)
	}
}

// Per-connection bufio sizes: reads match the decoder's 128KB chunks, writes
// only carry short command lines.
const (
	connReadBufSize  = 128 * 1024
	connWriteBufSize = 4 * 1024
)

// createConnection creates a new NNTP connection to a provider.
func (c *Client) createConnection(ctx context.Context, provider config.UsenetProvider) (*Connection, error) {
	address := fmt.Sprintf("%s:%d", provider.Host, provider.Port)

	var netConn net.Conn
	var err error

	dialer := &net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: tcpKeepAlive,
		Control:   c.socketControl(),
	}

	// TLS if enabled
	if provider.SSL {
		// Dial with TLS directly if possible, or Dial then Wrap
		// Certificates are verified. A reseller whose certificate does not
		// name the configured host sets the provider's tls_server_name.
		tlsConfig := config.ProviderTLSConfig(c.tlsBase, provider)
		// Use tls.Dialer for simpler timeout handling
		tlsDialer := &tls.Dialer{
			NetDialer: dialer,
			Config:    tlsConfig,
		}
		netConn, err = tlsDialer.DialContext(ctx, "tcp", address)
	} else {
		netConn, err = dialer.DialContext(ctx, "tcp", address)
	}

	if err != nil {
		return nil, NewConnectionError(fmt.Errorf("dial %s: %w", address, err))
	}

	// Optimize TCP socket (buffer sizing already applied pre-connect via
	// Dialer.Control; this reinforces it and covers the TLS-wrapped conn).
	if tcpConn, ok := netConn.(*net.TCPConn); ok {
		c.tuneTCP(tcpConn)
	}
	if tlsConn, isTLS := netConn.(*tls.Conn); isTLS {
		if tcpConn, ok := tlsConn.NetConn().(*net.TCPConn); ok {
			c.tuneTCP(tcpConn)
		}
	}

	// The reader matches the 128KB chunks the body copier consumes (the
	// socket buffer, not bufio, is the RTT window); the writer carries only
	// short command lines.
	reader := bufio.NewReaderSize(netConn, connReadBufSize)
	writer := bufio.NewWriterSize(netConn, connWriteBufSize)

	conn := &Connection{
		conn:     netConn,
		reader:   reader,
		text:     textproto.NewReader(reader),
		writer:   writer,
		address:  provider.Host,
		port:     provider.Port,
		username: provider.Username,
		password: provider.Password,
		logger:   c.logger.With().Str("host", provider.Host).Logger(),
		clock:    c.clock,
		bufs:     c.bufs,
		janitor:  c.janitor,

		bandwidth: c.bandwidth,
	}
	// bodyReader follows conn.reader, so this stays valid across the
	// STARTTLS reader swap.
	conn.bodyDec = nntpyenc.NewBodyDecoder(&bodyReader{c: conn}, conn.nextBodyBuffer)

	// Set deadline for handshake (greeting + auth)
	// If the server doesn't respond quickly during setup, we should abort.
	handshake := c.handshakeTimeout
	if handshake <= 0 {
		handshake = defaultHandshakeTimeout
	}
	_ = netConn.SetDeadline(time.Now().Add(handshake))

	// The greeting read and the auth exchange are bounded only by the
	// deadline above; ctx ending closes the socket so they stop at once.
	stop := context.AfterFunc(ctx, func() { _ = netConn.Close() })
	if handshakeErr := greetAndAuthenticate(conn, provider); handshakeErr != nil {
		stop()
		_ = netConn.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, handshakeErr
	}
	// No bare defer: a callback that fires after a good handshake must not
	// hand the caller a closed connection.
	if !stop() {
		_ = netConn.Close()
		return nil, ctx.Err()
	}

	// Clear deadline for normal operation
	_ = netConn.SetDeadline(time.Time{})

	// Registered with the body-idle janitor for the connection's lifetime;
	// idleNS=0 disarms it whenever no body copy is in flight.
	c.janitor.add(conn)

	return conn, nil
}

// greetAndAuthenticate reads the server greeting and, when the provider has
// credentials, authenticates.
func greetAndAuthenticate(conn *Connection, provider config.UsenetProvider) error {
	line, err := conn.reader.ReadString('\n')
	if err != nil {
		return NewConnectionError(fmt.Errorf("read greeting: %w", err))
	}
	if greetingErr := greetingError(line); greetingErr != nil {
		return greetingErr
	}
	if provider.Username != "" {
		if authenticateErr := conn.authenticate(); authenticateErr != nil {
			return fmt.Errorf("auth: %w", authenticateErr)
		}
	}
	return nil
}

func greetingError(line string) error {
	line = strings.TrimSpace(line)
	status, message, _ := strings.Cut(line, " ")
	code, err := strconv.Atoi(status)
	if err != nil {
		return NewConnectionError(fmt.Errorf("unexpected greeting: %s", line))
	}
	switch code {
	case codeReady, codeReadyNoPosting:
		return nil
	case codeServiceUnavailable, codeAuthRejected, codeAuthOutOfSequence, codePermissionDenied, codeServiceDown:
		return classifyNNTPError(code, "greeting: "+message)
	default:
		return NewConnectionError(fmt.Errorf("unexpected greeting: %s", line))
	}
}

// reaper is the task that periodically closes idle connections. A sweep runs
// to completion on the task's goroutine, so the group's stop waits for it.
func (c *Client) reaper(ctx context.Context) error {
	ticker := time.NewTicker(reaperInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			c.reapIdleConnections(ctx)
		}
	}
}

// keepaliveSlotShare limits one sweep's keepalive pings to 1/n of a pool's
// slots, and keepaliveWorkers bounds how many run in parallel.
const (
	keepaliveSlotShare = 4
	keepaliveWorkers   = 4
)

func (c *Client) reapIdleConnections(ctx context.Context) {
	now := time.Now()
	for _, pp := range c.pools {
		var toClose, toPing []*connectionEntry

		// Cap how many entries one sweep may hold slots for: after a playback
		// pause every pooled connection crosses pingInterval in the same
		// sweep, and pinging them all at once would leave a resuming reader
		// with no free slots. The remainder is pinged on later sweeps.
		maxPing := max(1, pp.max/keepaliveSlotShare)

		pp.mu.Lock()
		kept := pp.conns[:0]
		for _, entry := range pp.conns {
			switch {
			case c.isIdleExpired(entry.lastUsed, now):
				toClose = append(toClose, entry)
			case now.Sub(entry.lastActivity()) > c.pingInterval && len(toPing) < maxPing:
				// Candidate for a keepalive ping. Take a connection slot so
				// the provider's total stays capped while the entry is out of
				// the pool being pinged — otherwise a checkout burst could
				// dial replacements and briefly exceed max_connections. If no
				// slot is free the pool is busy and the conn will either be
				// used (real activity) or expire soon; skip this sweep.
				select {
				case pp.slots <- struct{}{}:
					toPing = append(toPing, entry)
				default:
					kept = append(kept, entry)
				}
			default:
				kept = append(kept, entry)
			}
		}
		// Nil out trailing pointers to help GC
		for i := len(kept); i < len(pp.conns); i++ {
			pp.conns[i] = nil
		}
		pp.conns = kept
		pp.mu.Unlock()

		for _, entry := range toClose {
			conn := entry.conn
			c.releaseConnectionEntry(entry)
			_ = conn.Close()
		}
		// Ping outside the pool lock, in parallel, so slot-held time stays
		// one round-trip rather than the whole batch's.
		if len(toPing) > 0 {
			c.keepAliveBatch(ctx, pp, toPing, now)
		}
	}
}

// keepaliveState is one sweep's shared verdict on whether a provider is
// still reachable.
type keepaliveState struct {
	ok       atomic.Bool // some ping answered: the path is up
	pathDown atomic.Bool // a ping timed out and none has answered
}

// errPathDown marks an entry discarded unpinged because an earlier ping in
// the same sweep timed out.
var errPathDown = errors.New("provider path down, skipped keepalive ping")

// keepaliveTally counts one worker's failed keepalive pings.
type keepaliveTally struct {
	failed int
	err    error
}

func (t *keepaliveTally) add(err error) {
	if err == nil {
		return
	}
	t.failed++
	// errPathDown is a consequence, not a cause — keep looking for the ping
	// error that actually condemned the batch.
	if t.err == nil && !errors.Is(err, errPathDown) {
		t.err = err
	}
}

// keepAliveBatch pings one sweep's worth of idle entries in parallel.
//
// A ping that times out is not one dead session: a live peer that dropped a
// session answers with RST or EOF, so silence means the path to the provider
// is gone and every other idle connection on it is dead too. The first
// timeout therefore short-circuits the rest of the batch and flushes the
// pool, the same rule checkout applies in getOrCreateFromPool. Without it a
// provider blip costs len(batch) × KeepalivePingTimeout of held slots to
// learn what the first ping already proved.
func (c *Client) keepAliveBatch(ctx context.Context, pp *ProviderPool, toPing []*connectionEntry, now time.Time) {
	var wg sync.WaitGroup
	var st keepaliveState
	workers := min(len(toPing), keepaliveWorkers)
	pingCh := make(chan *connectionEntry, len(toPing))
	for _, entry := range toPing {
		pingCh <- entry
	}
	close(pingCh)

	// Per-worker tallies, merged after the wait: rolling them up avoids one
	// log line per dead connection, which is what made a single provider
	// blip look like a flood.
	tallies := make([]keepaliveTally, workers)
	for i := range workers {
		wg.Go(func() {
			for entry := range pingCh {
				tallies[i].add(c.keepAlive(ctx, pp, entry, now, &st))
			}
		})
	}
	wg.Wait()

	failed, firstErr := 0, error(nil)
	for _, t := range tallies {
		failed += t.failed
		if firstErr == nil {
			firstErr = t.err
		}
	}
	if failed == 0 {
		return
	}
	// Flush only if nothing on this provider answered: a sweep with both a
	// timeout and a live reply means one wedged session, not a dead path,
	// and closing the connections that just proved themselves would throw
	// away exactly the warm pool this reaper exists to keep.
	flushed := st.pathDown.Load() && !st.ok.Load()
	if flushed {
		c.flushIdle(pp)
	}

	// If it's a timeout, or skippable error, skip logs
	if !customerror.IsSilentError(firstErr) {
		c.logger.Trace().Err(firstErr).
			Str("provider", pp.config.Host).
			Int("failed", failed).
			Int("batch", len(toPing)).
			Bool("pool_flushed", flushed).
			Msg("keepalive pings failed, closed idle connections")
	}
}

// keepAlive pings an idle connection that was removed from the pool (with a
// slot held) and returns it on success. Failed pings close the connection —
// exactly the sessions the old aggressive idle timeout existed to avoid
// handing out, caught here without sacrificing the warm pool. A timeout may
// also condemn the path, which tells the rest of the batch to give up
// unpinged.
func (c *Client) keepAlive(
	ctx context.Context,
	pp *ProviderPool,
	entry *connectionEntry,
	now time.Time,
	st *keepaliveState,
) error {
	discard := func() {
		conn := entry.conn
		c.releaseConnectionEntry(entry)
		_ = conn.Close()
		c.releaseSlot(pp)
	}

	if st.pathDown.Load() {
		// A sibling ping already timed out; this one would too.
		discard()
		return errPathDown
	}
	// conn.ping takes no ctx, so the reaper's ctx ending closes the conn to
	// cut the ping short.
	stopPing := context.AfterFunc(ctx, func() { _ = entry.conn.Close() })
	pingErr := entry.conn.ping(c.keepalivePing)
	stopPing()
	if pingErr != nil {
		// Silence condemns the path, but only while nothing has answered:
		// a live peer that dropped one session sends RST or EOF, so a
		// timeout alongside a working sibling is a wedged session, not an
		// outage.
		if isTimeoutLike(pingErr) && !st.ok.Load() {
			st.pathDown.Store(true)
		}
		discard()
		return pingErr
	}
	st.ok.Store(true)
	entry.lastPing = now

	pp.mu.Lock()
	if c.stopped() || len(pp.conns) >= pp.max {
		pp.mu.Unlock()
		discard()
		return nil
	}
	pp.conns = append(pp.conns, entry)
	pp.mu.Unlock()
	c.releaseSlot(pp) // connection is available again
	return nil
}

// Stats returns current pool statistics.
func (c *Client) Stats() map[string]any {
	if c.stopped() {
		return nil
	}

	stats := make(map[string]any)
	providers := make([]map[string]any, 0, len(c.providers))

	totalActive := 0
	totalIdle := 0
	totalMax := 0

	for _, p := range c.providers {
		pp, ok := c.pools[p.ID()]
		if !ok {
			continue
		}

		pp.mu.Lock()
		idle := len(pp.conns)
		pp.mu.Unlock()

		// Active = slots in use (tokens in the semaphore channel)
		active := len(pp.slots)
		maxC := pp.max

		totalActive += active
		totalIdle += idle
		totalMax += maxC

		providerInfo := map[string]any{
			"id":              p.PublicID(),
			"host":            p.Host,
			"username":        utils.MaskIdentity(p.Username),
			"port":            p.Port,
			"max_connections": maxC,
			"active":          active,
			"idle":            idle,
			"ssl":             p.SSL,
			statWaiting:       c.providerWaiting(pp),
		}

		// Add speed test result if available
		if c.speedTestResults != nil {
			if result, found := c.speedTestResults.Load(p.ID()); found {
				providerInfo["speed_test"] = map[string]any{
					"latency_ms": result.LatencyMs,
					"speed_mbps": result.SpeedMBps,
					"bytes_read": result.BytesRead,
					"tested_at":  result.TestedAt.Format("2006-01-02T15:04:05Z07:00"),
					"error":      result.Error,
				}
			}
		}

		providers = append(providers, providerInfo)
	}

	waiting, oldestWaitNS := c.queueSnapshot()
	admissionStats := make(map[string]any, workloadCount)
	for workload := range workloadCount {
		admissionStats[workload.String()] = c.admission[workload].snapshot().
			stats(waiting[workload], oldestWaitNS[workload])
	}
	// open is loaded before total_created: both only grow together at dial,
	// so this order keeps open <= total_created under a concurrent dial.
	open := c.openConnections()
	created := c.totalCreated.Load()
	poolStats := map[string]any{
		"max_connections": totalMax,
		"open":            open,
		"total_created":   created,
		"active":          totalActive,
		"idle":            totalIdle,
		statWaiting: map[string]int{
			WorkloadStreamDemand.String():   waiting[WorkloadStreamDemand],
			WorkloadStreamPrefetch.String(): waiting[WorkloadStreamPrefetch],
			WorkloadDownload.String():       waiting[WorkloadDownload],
			WorkloadBackground.String():     waiting[WorkloadBackground],
		},
		"admission":                      admissionStats,
		"stream_backup_spillovers_total": c.streamBackupSpillovers.Load(),
	}

	stats["pool"] = poolStats
	stats["providers"] = providers

	return stats
}

func (c *Client) Stat(ctx context.Context, workload Workload, messageID string) (int, string, Answer, error) {
	if c.stopped() {
		return 0, "", Failed(), task.ErrStopped
	}

	var num int
	var id string
	answer, err := c.ExecuteArticle(ctx, workload, func(conn *Connection) error {
		n, echoed, statErr := conn.Stat(messageID)
		if statErr != nil {
			return statErr
		}
		num = n
		id = echoed
		return nil
	})
	return num, id, answer, err
}

type batchStatState struct {
	sawNotFound bool
	sawOtherErr bool
	lastErr     error
	exclusions  providerExclusions
}

type providerExclusions struct {
	hosts     map[string]struct{}
	backbones map[string]struct{}
}

func (e *providerExclusions) excludeHost(host string) {
	if host == "" {
		return
	}
	if e.hosts == nil {
		e.hosts = make(map[string]struct{})
	}
	e.hosts[host] = struct{}{}
}

func (e *providerExclusions) excludeBackbone(backbone string) {
	backbone = normalizeBackbone(backbone)
	if backbone == "" {
		return
	}
	if e.backbones == nil {
		e.backbones = make(map[string]struct{})
	}
	e.backbones[backbone] = struct{}{}
}

func (e *providerExclusions) excludes(provider config.UsenetProvider) bool {
	// Fast path: the overwhelming majority of acquisitions happen with
	// no exclusions in flight (first attempt before any failover). Skip
	// the map lookups and backbone work entirely.
	if e.hosts == nil && e.backbones == nil {
		return false
	}
	if _, ok := e.hosts[provider.Host]; ok {
		return true
	}
	// Backbone is pre-normalized at NewClient time, so no per-call
	// strings.ToLower / TrimSpace allocation here.
	if provider.Backbone == "" {
		return false
	}
	_, ok := e.backbones[provider.Backbone]
	return ok
}

func normalizeBackbone(backbone string) string {
	return strings.ToLower(strings.TrimSpace(backbone))
}

func excludeForArticleNotFound(exclusions *providerExclusions, provider config.UsenetProvider) {
	if exclusions == nil {
		return
	}
	// Backbone is pre-normalized at NewClient time, so we read it raw.
	if provider.Backbone != "" {
		exclusions.excludeBackbone(provider.Backbone)
		return
	}
	exclusions.excludeHost(provider.Host)
}

// BatchStat checks the availability of many message IDs using NNTP STAT and
// stops queued work after the first article is definitively missing.
func (c *Client) BatchStat(ctx context.Context, messageIDs []string) (*BatchStatResult, error) {
	if c.stopped() {
		return nil, task.ErrStopped
	}
	if len(messageIDs) == 0 {
		return &BatchStatResult{}, nil
	}

	workCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	// Per-chunk batch size is adaptive: we want enough chunks to keep
	// every pool worker busy on this BatchStat call, but not so few IDs
	// per chunk that we pay the per-chunk overhead (provider-acquire
	// round-trips, per-call slice allocations in batchStatAcrossProviders,
	// callback dispatch) on near-nothing.
	//
	// Ceiling: keeps cancellation latency and connection-drop blast
	// radius bounded for a single chunk's worth of STATs.
	// Floor: smaller than this and per-chunk overhead starts dominating
	// the actual STAT round-trip.
	const (
		statBatchSize    = 50
		statBatchMinSize = 10
	)
	batchSize := pickStatBatchSize(len(messageIDs), c.repairPool.Capacity(), statBatchSize, statBatchMinSize)

	type chunk struct {
		startIdx   int
		messageIDs []string
	}
	chunks := make([]chunk, 0, (len(messageIDs)+batchSize-1)/batchSize)
	for i := 0; i < len(messageIDs); i += batchSize {
		end := min(i+batchSize, len(messageIDs))
		chunks = append(chunks, chunk{startIdx: i, messageIDs: messageIDs[i:end]})
	}

	allResults := make([]StatResult, len(messageIDs))
	for i, msgID := range messageIDs {
		allResults[i].MessageID = msgID
	}

	// Each chunk submits to the shared RepairPool. Concurrency is bounded
	// by the pool's capacity, NOT by a per-call pool — so M concurrent
	// BatchStat calls share the same pool.Capacity() slots instead of
	// each spinning up its own bank-sized pool.
	// Tasks write disjoint index ranges of allResults; the only shared
	// mutable state is the early-bailout cancel.
	markChunkErr := func(startIdx, n int, e error) {
		e = errorUnlessBailedOut(workCtx, e)
		for i := startIdx; i < startIdx+n; i++ {
			allResults[i].Available = false
			allResults[i].Error = e
		}
	}
	var wg sync.WaitGroup
	for _, ch := range chunks {
		wg.Add(1)
		err := c.repairPool.Submit(workCtx, ch.messageIDs, func(results []StatResult, taskErr error) {
			defer wg.Done()
			if taskErr != nil {
				// Mirrors the previous behaviour: a chunk-level connection
				// error fails the whole chunk (partial results discarded).
				markChunkErr(ch.startIdx, len(ch.messageIDs), taskErr)
				return
			}
			copyStatResults(workCtx, allResults[ch.startIdx:], results)
			// Bail out the rest of the sample as soon as one segment is
			// definitively missing — not-found on every provider, so the
			// terminal classification carries an ArticleNotFound error.
			// Per-segment provider failover has already completed inside
			// this chunk before we get here, so this never short-circuits
			// failover.
			if slices.ContainsFunc(results, isDefinitiveMiss) {
				cancel(errStatBailout)
			}
		})
		if err != nil {
			// Submit refused the chunk — caller's ctx expired before a slot
			// freed, or the pool is shutting down. Synthesize a chunk-wide
			// error so the result vector still has the right shape.
			markChunkErr(ch.startIdx, len(ch.messageIDs), err)
			wg.Done()
		}
	}
	wg.Wait()

	return summarizeStatResults(allResults), nil
}

var errStatBailout = errors.New("not checked: another article is already missing")

func errorUnlessBailedOut(workCtx context.Context, err error) error {
	if errors.Is(err, context.Canceled) && errors.Is(context.Cause(workCtx), errStatBailout) {
		return errStatBailout
	}
	return err
}

func copyStatResults(workCtx context.Context, dst, results []StatResult) {
	for i, r := range results {
		if !r.Available {
			r.Error = errorUnlessBailedOut(workCtx, r.Error)
		}
		dst[i] = r
	}
}

func isDefinitiveMiss(r StatResult) bool {
	return !r.Available && IsArticleNotFoundError(r.Error)
}

// summarizeStatResults counts found and failed results. Article-not-found
// doesn't count as an error for the caller's availability decision; only
// true connection/protocol failures do.
func summarizeStatResults(results []StatResult) *BatchStatResult {
	summary := &BatchStatResult{Results: results, TotalCount: len(results)}
	for _, r := range results {
		switch {
		case r.Available:
			summary.FoundCount++
		case errors.Is(r.Error, errStatBailout):
			summary.CancelledCount++
		case r.Error != nil && !IsArticleNotFoundError(r.Error):
			summary.ErrorCount++
		}
	}
	return summary
}

func (c *Client) batchStatAcrossProviders(ctx context.Context, messageIDs []string) ([]StatResult, error) {
	results := make([]StatResult, len(messageIDs))
	states := make([]batchStatState, len(messageIDs))
	unresolved := make([]int, len(messageIDs))
	for i, msgID := range messageIDs {
		results[i].MessageID = msgID
		unresolved[i] = i
	}

	for _, provider := range c.providers {
		if len(unresolved) == 0 {
			break
		}
		if ctx.Err() != nil {
			return results, ctx.Err()
		}

		queryIdxs := make([]int, 0, len(unresolved))
		chunkIDs := make([]string, 0, len(unresolved))
		for _, idx := range unresolved {
			if !states[idx].exclusions.excludes(provider) {
				queryIdxs = append(queryIdxs, idx)
				chunkIDs = append(chunkIDs, messageIDs[idx])
			}
		}
		if len(queryIdxs) == 0 {
			continue
		}

		providerResults, err := c.batchStatOnProvider(ctx, provider, chunkIDs)
		for queryPos, idx := range queryIdxs {
			if queryPos < len(providerResults) && providerResults[queryPos].Available {
				results[idx] = providerResults[queryPos]
				continue
			}
			states[idx].recordMiss(provider, providerResults, queryPos, err)
		}
		unresolved = slices.DeleteFunc(unresolved, func(idx int) bool { return results[idx].Available })
	}

	for _, idx := range unresolved {
		results[idx].Available = false
		results[idx].Error = states[idx].finalError(results[idx].MessageID)
	}
	return results, nil
}

func (st *batchStatState) recordErr(err error) {
	st.sawOtherErr = true
	if st.lastErr != nil && !errors.Is(st.lastErr, context.Canceled) && !errors.Is(st.lastErr, errStatBailout) &&
		(errors.Is(err, context.Canceled) || errors.Is(err, errStatBailout)) {
		return
	}
	st.lastErr = err
}

// recordMiss books a provider's non-positive answer (or missing answer) for
// one message ID.
func (st *batchStatState) recordMiss(
	provider config.UsenetProvider,
	providerResults []StatResult,
	queryPos int,
	batchErr error,
) {
	if queryPos >= len(providerResults) {
		err := batchErr
		if err == nil {
			err = NewConnectionError(
				fmt.Errorf("provider %s returned incomplete batch results", provider.Host),
			)
		}
		st.recordErr(err)
		return
	}
	res := providerResults[queryPos]
	if IsArticleNotFoundError(res.Error) {
		st.sawNotFound = true
		excludeForArticleNotFound(&st.exclusions, provider)
		return
	}
	switch {
	case res.Error != nil:
		st.recordErr(res.Error)
	case batchErr != nil:
		st.recordErr(batchErr)
	default:
		st.recordErr(NewConnectionError(
			fmt.Errorf("provider %s returned an empty STAT result for %s", provider.Host, res.MessageID),
		))
	}
}

// finalError is the verdict for a message ID no provider confirmed.
func (st *batchStatState) finalError(messageID string) error {
	switch {
	case st.sawNotFound && !st.sawOtherErr:
		return classifyNNTPError(codeNoSuchArticle, fmt.Sprintf("segment %s not found on any provider", messageID))
	case st.lastErr != nil:
		return st.lastErr
	case st.sawNotFound:
		return NewConnectionError(fmt.Errorf(
			"segment %s not found on some providers but could not be verified on others", messageID))
	default:
		return NewConnectionError(fmt.Errorf("segment %s could not be verified on any provider", messageID))
	}
}

const statPipelineDepth = 16

func (c *Client) batchStatOnProvider(
	ctx context.Context,
	provider config.UsenetProvider,
	messageIDs []string,
) ([]StatResult, error) {
	// A background worker returns its connection after every shallow pipeline.
	// This bounds the delay seen by a stream that arrives while all provider
	// slots are busy without reintroducing one RTT per STAT.
	results := make([]StatResult, 0, len(messageIDs))
	for start := 0; start < len(messageIDs); start += statPipelineDepth {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		end := min(start+statPipelineDepth, len(messageIDs))
		conn, providerCfg, err := c.getConnectionFromProvider(ctx, WorkloadBackground, provider)
		if err != nil {
			return results, err
		}

		cancelFinished := make(chan struct{})
		stopCancel := context.AfterFunc(ctx, func() {
			defer close(cancelFinished)
			_ = conn.Close()
		})
		window, statErr := conn.StatBatch(messageIDs[start:end])
		if !stopCancel() {
			// The callback has started. Wait until it has closed the connection
			// before returnOrReleaseConn can inspect and potentially pool it.
			<-cancelFinished
			statErr = blameCancel(ctx, window, statErr)
		}
		results = append(results, window...)
		if statErr != nil {
			c.release(conn)
			return results, statErr
		}
		c.returnOrReleaseConn(conn, providerCfg)
	}
	return results, nil
}

func blameCancel(ctx context.Context, window []StatResult, statErr error) error {
	if !errors.Is(statErr, net.ErrClosed) {
		return statErr
	}
	for i := range window {
		if errors.Is(window[i].Error, net.ErrClosed) {
			window[i].Error = ctx.Err()
		}
	}
	return ctx.Err()
}

// findProvider resolves a provider by its canonical or public ID. A bare host
// is accepted as a fallback when exactly one provider uses that host; with two
// accounts on the same host it returns nil rather than guessing.
func (c *Client) findProvider(key string) *config.UsenetProvider {
	var hostMatch *config.UsenetProvider
	hostMatches := 0
	for i := range c.providers {
		if c.providers[i].ID() == key || c.providers[i].PublicID() == key {
			return &c.providers[i]
		}
		if c.providers[i].Host == key {
			hostMatch = &c.providers[i]
			hostMatches++
		}
	}
	if hostMatches == 1 {
		return hostMatch
	}
	return nil
}

// SpeedTest runs a speed test for a specific provider, identified by
// config.UsenetProvider.PublicID() or ID(). A bare host is accepted for
// compatibility with older callers as long as only one provider uses that host.
func (c *Client) SpeedTest(ctx context.Context, providerID string, messageID string) SpeedTestResult {
	result := SpeedTestResult{
		Provider: providerID,
		TestedAt: time.Now(),
	}

	targetProvider := c.findProvider(providerID)
	if targetProvider == nil {
		result.Error = "provider not found"
		c.speedTestResults.Store(providerID, result)
		return result
	}
	// Store under the canonical ID so Stats() finds it regardless of how
	// the caller named the provider, while keeping raw usernames out of the
	// returned result payload.
	providerID = targetProvider.ID()
	result.Provider = targetProvider.PublicID()

	// Acquire through the pool so the test counts against the provider's
	// connection cap — a direct dial could exceed max_connections by one,
	// which strict providers answer with 502 for the whole account. A
	// healthy connection goes back to the pool warm when the test is done.
	conn, providerCfg, err := c.getConnectionFromProvider(ctx, WorkloadBackground, *targetProvider)
	if err != nil {
		result.Error = speedTestFailure("connection failed", err, *targetProvider)
		c.speedTestResults.Store(providerID, result)
		return result
	}

	// Measure the ping round-trip time with the monotonic clock.
	pingStart := time.Now()
	if pingErr := conn.ping(c.pingTimeout); pingErr != nil {
		c.release(conn)
		result.Error = speedTestFailure("ping failed", pingErr, *targetProvider)
		c.speedTestResults.Store(providerID, result)
		return result
	}
	result.LatencyMs = time.Since(pingStart).Milliseconds()

	// If no messageID provided, just return latency
	if messageID == "" {
		c.put(conn, providerCfg)
		c.speedTestResults.Store(providerID, result)
		return result
	}

	// Download the segment to measure actual speed
	downloadStart := time.Now()
	data, err := conn.GetBody(messageID)
	downloadDuration := time.Since(downloadStart)

	if err != nil {
		c.release(conn)
		result.Error = speedTestFailure("download failed", err, *targetProvider)
		c.speedTestResults.Store(providerID, result)
		return result
	}
	c.put(conn, providerCfg)

	result.BytesRead = int64(len(data))

	// Calculate speed in MB/s
	if downloadDuration.Seconds() > 0 {
		const bytesPerMB = 1 << 20
		result.SpeedMBps = float64(result.BytesRead) / downloadDuration.Seconds() / bytesPerMB
	}

	c.speedTestResults.Store(providerID, result)
	return result
}

// GetSpeedTestResults returns all stored speed test results.
func (c *Client) GetSpeedTestResults() map[string]SpeedTestResult {
	results := make(map[string]SpeedTestResult)
	c.speedTestResults.Range(func(host string, result SpeedTestResult) bool {
		results[host] = result
		return true
	})
	return results
}

// GetSpeedTestResult returns the speed test result for a specific provider,
// keyed by config.UsenetProvider.ID().
func (c *Client) GetSpeedTestResult(providerID string) (SpeedTestResult, bool) {
	return c.speedTestResults.Load(providerID)
}

// speedTestFailure renders a failed speed-test step for the result and for
// /api/stats. Authentication and permission refusals collapse to a fixed
// message: the server's text routinely echoes the account name back (481/502).
// Any other message has the provider's credentials masked before it is kept.
func speedTestFailure(step string, err error, provider config.UsenetProvider) string {
	if nntpErr, ok := errors.AsType[*Error](err); ok {
		switch nntpErr.Type {
		case ErrorTypeAuthentication:
			return step + ": authentication failed"
		case ErrorTypePermissionDenied:
			return step + ": permission denied"
		case ErrorTypeUnknown, ErrorTypeConnection, ErrorTypeTimeout, ErrorTypeArticleNotFound,
			ErrorTypeGroupNotFound, ErrorTypeServerBusy, ErrorTypeInvalidCommand, ErrorTypeProtocol,
			ErrorTypeYencDecode:
		}
	}
	message := err.Error()
	if provider.Username != "" {
		message = strings.ReplaceAll(message, provider.Username, utils.MaskIdentity(provider.Username))
	}
	if provider.Password != "" {
		message = strings.ReplaceAll(message, provider.Password, "***")
	}
	return step + ": " + message
}

// openConnections counts the established connections that are not closed,
// dropping closed ones from the live set as it sees them. Close is idempotent
// and every discard path ends in it, so each connection leaves the count
// exactly once, whichever path closed it.
func (c *Client) openConnections() int {
	open := 0
	c.live.Range(func(key, _ any) bool {
		if conn, ok := key.(*Connection); ok && !conn.IsClosed() {
			open++
		} else {
			c.live.Delete(key)
		}
		return true
	})
	return open
}
