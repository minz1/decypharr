package stats

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/utils"
	debridTypes "github.com/sirrobot01/decypharr/pkg/debrid/types"
	"github.com/sirrobot01/decypharr/pkg/library"
	"github.com/sirrobot01/decypharr/pkg/mount"
	"github.com/sirrobot01/decypharr/pkg/service"
)

// The states an access entry reports.
const (
	ShareRunning  = "running"
	ShareFailed   = "failed"
	ShareStopped  = "stopped"
	ShareDisabled = "disabled"
)

// AccessState reports the NFS and SMB servers' run states (ShareRunning,
// ShareFailed or ShareStopped) as the owner of their task groups sees them.
// The collector reports ShareDisabled itself for a server the configuration
// turns off.
type AccessState func() (nfs, smb string)

// Collector owns the cached stats snapshot and the HTTP handler.
type Collector struct {
	service *service.Service
	logger  zerolog.Logger
	access  AccessState

	mu       sync.RWMutex
	snapshot *Snapshot

	// Cached debrid profiles with TTL
	profileMu      sync.RWMutex
	profileCache   map[string]*debridTypes.Profile
	profileFetched time.Time
	profileTTL     time.Duration
}

const (
	// profileTTL is how long debrid profiles are cached between refreshes.
	profileTTL = time.Minute
	// refreshInterval is how often the background loop rebuilds the snapshot.
	refreshInterval = 5 * time.Second
	bytesPerMB      = 1 << 20

	HealthGood = "healthy"
	HealthBad  = "broken"
)

// New creates a Collector. Run starts its background refresh. A nil access
// leaves the NFS and SMB state out of the snapshot.
func New(
	ctx context.Context,
	svc *service.Service,
	log zerolog.Logger,
	access AccessState,
) *Collector {
	c := &Collector{
		access:       access,
		service:      svc,
		logger:       log,
		profileCache: make(map[string]*debridTypes.Profile),
		profileTTL:   profileTTL,
	}
	// Build an initial snapshot synchronously so the first request is served immediately.
	c.snapshot = c.collect(ctx)
	return c
}

// Run refreshes the snapshot in the background and returns when ctx is done.
// The caller owns the goroutine, so run it as a task of the owning group.
func (c *Collector) Run(ctx context.Context) {
	c.loop(ctx)
}

// Snapshot returns the latest cached snapshot (zero-alloc per call).
func (c *Collector) Snapshot() *Snapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.snapshot
}

// Refresh rebuilds and stores a fresh snapshot immediately.
func (c *Collector) Refresh(ctx context.Context) *Snapshot {
	snap := c.collect(ctx)
	c.mu.Lock()
	c.snapshot = snap
	c.mu.Unlock()
	return snap
}

// Handler returns an [http.HandlerFunc] that serves the cached snapshot as JSON.
func (c *Collector) Handler() http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		snap := c.Snapshot()
		utils.JSONResponse(w, snap, http.StatusOK)
	}
}

// loop refreshes the snapshot on a timer.
func (c *Collector) loop(ctx context.Context) {
	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			snap := c.collect(ctx)
			c.mu.Lock()
			c.snapshot = snap
			c.mu.Unlock()
		}
	}
}

// collect builds a full Snapshot from all subsystems.
func (c *Collector) collect(ctx context.Context) *Snapshot {
	var memStats runtime.MemStats
	runtime.ReadMemStats(&memStats)

	uptime := c.service.Uptime()
	startTime := c.service.StartedAt
	cfg := c.service.Config.Get()

	snap := &Snapshot{}

	// --- System ---
	mb := func(b uint64) string { return fmt.Sprintf("%.2fMB", float64(b)/bytesPerMB) }
	snap.System = SystemStats{
		// This is Go runtime memory. Direct mmap allocations are excluded.
		MemoryUsed:     mb(memStats.Sys - memStats.HeapReleased),
		HeapAllocMB:    mb(memStats.HeapAlloc),
		HeapInuseMB:    mb(memStats.HeapInuse),
		HeapReleasedMB: mb(memStats.HeapReleased),
		SysMB:          mb(memStats.Sys),
		GCCycles:       memStats.NumGC,
		Goroutines:     runtime.NumGoroutine(),
		NumCPU:         runtime.NumCPU(),
		OS:             runtime.GOOS,
		Arch:           runtime.GOARCH,
		GoVersion:      runtime.Version(),
		UptimeSeconds:  int64(uptime.Seconds()),
		Uptime:         uptime.String(),
		StartTime:      startTime.Format("2006-01-02 15:04:05"),
	}
	if rss, err := processRSS(); err == nil {
		snap.System.ProcessRSSMB = mb(rss)
	}

	// --- Debrids ---
	snap.Debrids = c.collectDebrids(ctx, cfg)

	// --- Mount ---
	snap.Mount = collectMount(cfg, c.service.Mount())

	// --- Access servers (WebDAV) ---
	snap.Access = collectAccess(cfg, c.access)

	// --- Usenet ---
	if c.service.Usenet != nil {
		snap.Usenet = c.service.Usenet.Stats()
	}

	streams := c.service.Library.ActiveStreams()
	snap.ActiveStreams = ActiveStreamStats{
		Count:    len(streams),
		Speed:    c.service.Bandwidth.Speed(),
		MaxSpeed: c.service.Bandwidth.Limit(),
		Streams:  streams,
	}
	entries := c.service.Library.Entries()
	snap.Storage = StorageStats{DBSize: databaseSize(cfg), TotalEntries: len(entries)}
	snap.Queue = c.collectQueue(ctx)
	snap.Arrs = c.collectArrs()
	snap.Repair = c.collectRepair(cfg, entries)

	return snap
}

func databaseSize(cfg *config.Config) int64 {
	var total int64
	for _, suffix := range []string{"", "-wal"} {
		if info, err := os.Stat(service.DatabasePath(cfg) + suffix); err == nil {
			total += info.Size()
		}
	}
	return total
}

func (c *Collector) collectQueue(ctx context.Context) QueueStats {
	held, err := c.service.Runtime.Grabs(ctx, store.GrabFilter{})
	if err != nil {
		if ctx.Err() == nil {
			c.logger.Error().Err(err).Msg("Failed to list the grabs")
		}
		return QueueStats{}
	}
	var out QueueStats
	for _, snapshot := range held {
		switch snapshot.State.Phase {
		case grab.PhaseQueued, grab.PhaseThrottled:
			out.Pending++
		case grab.PhaseSubmitting, grab.PhaseProvider, grab.PhaseAwaitingLinks, grab.PhaseActing:
			out.Active++
		case grab.PhaseInvalid, grab.PhaseComplete, grab.PhaseFailed, grab.PhaseDeleting:
		}
	}
	return out
}

func (c *Collector) collectArrs() ArrStats {
	names := []string{}
	for _, held := range c.service.Profiles.Profiles() {
		if held.Arr != nil {
			names = append(names, held.Name)
		}
	}
	return ArrStats{Count: len(names), Names: names}
}

func (c *Collector) collectRepair(cfg *config.Config, entries []*library.Entry) RepairStats {
	out := RepairStats{Enabled: cfg.Repair.Enabled, Health: map[string]int{HealthGood: 0, HealthBad: 0}}
	for _, entry := range entries {
		if entry.Bad {
			out.Health[HealthBad]++
		} else {
			out.Health[HealthGood]++
		}
	}
	if last := c.service.RepairStatus().LastRun; last != nil {
		out.LastRun, out.LastError = &last.CompletedAt, last.Error
	}
	return out
}

// collectDebrids gathers debrid stats with cached profiles.
func (c *Collector) collectDebrids(ctx context.Context, cfg *config.Config) []debridTypes.Stats {
	profiles := c.getProfiles(ctx)

	clients, entries := c.service.Clients(), c.service.Library.Entries()
	ordered := make([]debridTypes.Stats, 0, len(clients))
	for _, held := range cfg.Debrids {
		client, known := clients[held.Name]
		if !known {
			continue
		}
		// Copy: cached profiles are shared with earlier snapshots that may be
		// encoding concurrently.
		profile := debridTypes.Profile{}
		if cached := profiles[held.Name]; cached != nil {
			profile = *cached
		}
		profile.Name = held.Name
		profile.Email = utils.MaskIdentity(profile.Email)
		if strings.Contains(profile.Username, "@") {
			profile.Username = utils.MaskIdentity(profile.Username)
		}
		stats := debridTypes.Stats{
			Profile:  &profile,
			Accounts: client.AccountStats(c.service.Library.AccountStates(held.Name)...),
		}
		for _, entry := range entries {
			if entry.Active.Provider == held.Name {
				stats.Library.Total++
				if entry.Bad {
					stats.Library.Bad++
				}
			}
		}
		stats.Library.ActiveLinks = c.service.Library.ActiveLinks(held.Name)
		if result, tested := c.service.DebridSpeedTest(held.Name); tested {
			stats.SpeedTestResult = &result
		}
		ordered = append(ordered, stats)
	}
	return ordered
}

// getProfiles returns cached debrid profiles, refreshing if stale.
func (c *Collector) getProfiles(ctx context.Context) map[string]*debridTypes.Profile {
	c.profileMu.RLock()
	if time.Since(c.profileFetched) < c.profileTTL && len(c.profileCache) > 0 {
		defer c.profileMu.RUnlock()
		return c.profileCache
	}
	c.profileMu.RUnlock()

	// Fetch fresh profiles
	fresh := make(map[string]*debridTypes.Profile)
	for name, client := range c.service.Clients() {
		profile, err := client.GetProfile(ctx)
		if err != nil {
			c.logger.Error().Err(err).Str("debrid", name).Msg("Failed to get debrid profile")
			// Use stale cache entry if available
			c.profileMu.RLock()
			if cached, ok := c.profileCache[name]; ok {
				fresh[name] = cached
			}
			c.profileMu.RUnlock()
			continue
		}
		fresh[name] = profile
	}

	c.profileMu.Lock()
	c.profileCache = fresh
	c.profileFetched = time.Now()
	c.profileMu.Unlock()

	return fresh
}

// collectAccess reports the network file servers (WebDAV, NFS, SMB) and how
// to reach them. Ports/paths only — the host is supplied by the dashboard.
func collectAccess(cfg *config.Config, access AccessState) AccessStats {
	webdavPath := strings.TrimSuffix(cfg.URLBase, "/") + "/webdav"
	var nfsState, smbState string
	if access != nil {
		nfsState, smbState = access()
		if !cfg.NFS.Enabled {
			nfsState = ShareDisabled
		}
		if !cfg.SMB.Enabled {
			smbState = ShareDisabled
		}
	}
	return AccessStats{
		WebDAV: WebDAVAccess{
			Enabled:      !cfg.DisableWebDav,
			Path:         webdavPath,
			Port:         cfg.Port,
			AuthRequired: cfg.UseAuth && cfg.EnableWebdavAuth,
		},
		NFS: NFSAccess{
			Enabled: cfg.NFS.Enabled,
			Port:    cfg.NFS.Port,
			State:   nfsState,
		},
		SMB: SMBAccess{
			Enabled:   cfg.SMB.Enabled,
			Port:      cfg.SMB.Port,
			ShareName: cfg.SMB.ShareName,
			Username:  cfg.SMB.Username,
			State:     smbState,
		},
	}
}

// collectMount gathers mount stats.
func collectMount(cfg *config.Config, mountMgr mount.Manager) MountStats {
	enabled := cfg.Mount.Type != config.MountTypeNone && cfg.Mount.Type != ""

	// A mount that is not ready still says why: its stats carry its state.
	ready := mountMgr.IsReady()
	mountStats := mountMgr.Stats()
	if mountStats == nil {
		out := MountStats{Ready: ready, Enabled: enabled}
		if ready {
			out.Type = mountMgr.Type()
			out.Error = "failed to get mount stats"
		}
		return out
	}

	state, _ := mountStats["state"].(string)
	return MountStats{
		Ready:   ready,
		Enabled: enabled,
		Type:    mountMgr.Type(),
		State:   state,
		Detail:  mountStats,
	}
}
