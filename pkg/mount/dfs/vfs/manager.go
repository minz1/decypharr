package vfs

import (
	"context"
	"errors"
	"fmt"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/logger"
	"github.com/sirrobot01/decypharr/internal/task"
	"github.com/sirrobot01/decypharr/pkg/library"
	"github.com/sirrobot01/decypharr/pkg/mount/dfs/config"
)

// Manager manages VFS lifecycle.
type Manager struct {
	catalog *library.Library
	cache   *Cache
	logger  zerolog.Logger
}

// getFileAttempts bounds GetFile's retries against a janitor tearing the
// file's cache item down.
const getFileAttempts = 8

// NewManager creates a new VFS manager.
func NewManager(
	g *task.Group,
	catalog *library.Library,
	config *config.FuseConfig,
	logs *logger.Factory,
) (*Manager, error) {
	cache, err := NewCache(g, catalog, config, logs.New("dfs"))
	if err != nil {
		return nil, fmt.Errorf("failed to create cache: %w", err)
	}

	m := &Manager{
		catalog: catalog,
		cache:   cache,
		logger:  logs.New("vfs"),
	}

	return m, nil
}

// SetStopSlice gives the cache the generation's mount slice.
func (m *Manager) SetStopSlice(s task.Slice) { m.cache.SetStopSlice(s) }

func (m *Manager) Library() *library.Library {
	return m.catalog
}

// GetFile returns a file handle for reading. When the cache is at capacity,
// it returns a DirectStreamFile that fetches directly from the network without
// writing to disk, so reads degrade gracefully rather than failing with EIO.
func (m *Manager) GetFile(info *library.FileInfo) (File, error) {
	entry, err := m.catalog.EntryForFile(info)
	if err != nil {
		return nil, err
	}
	direct := func() File {
		return newDirectStreamFile(m.catalog, entry, info.Name(), info.Size(), m.cache.config.Retries)
	}
	// Cache disabled or over eviction threshold: bypass disk caching entirely.
	// The existing CacheItem (if any) stays alive until its last handle is
	// released; this handle just skips it and streams directly.
	if m.cache.config.DisableCache || m.cache.IsOverBudget() {
		m.logger.Info().
			Str("entry", info.Parent()).
			Str("file", info.Name()).
			Bool("disabled", m.cache.config.DisableCache).
			Msg("cache over budget, serving direct")
		return direct(), nil
	}

	// NewStreamingFile returns nil when the item was claimed for teardown by
	// the cache janitor between our GetItem and Open; GetItem waits such an
	// item out, so a retry gets a fresh one. The claim/delete pair is
	// near-instantaneous, so the loop is bounded in practice.
	for range getFileAttempts {
		item, getItemErr := m.cache.GetItem(entry, info.Name(), info.Size())
		if errors.Is(getItemErr, errOtherFile) {
			m.logger.Info().Str("entry", info.Parent()).Str("file", info.Name()).
				Msg("the cache still holds an earlier file under this name, serving direct")
			return direct(), nil
		}
		if getItemErr != nil {
			return nil, fmt.Errorf("failed to get cache item: %w", getItemErr)
		}
		if sf := NewStreamingFile(item); sf != nil {
			return sf, nil
		}
	}
	return nil, fmt.Errorf(
		"file %s: cache item kept being torn down; giving up",
		buildCacheKey(entry.ID, info.Name()),
	)
}

func (m *Manager) Remove(ctx context.Context, info *library.FileInfo) error {
	return m.catalog.RemoveEntry(ctx, info, "removed on the mount")
}

// Close shuts down the manager.
func (m *Manager) Close() error {
	// Close cache
	if m.cache != nil {
		return m.cache.Close()
	}

	return nil
}

// GetStats returns manager statistics.
func (m *Manager) GetStats() map[string]any {
	stats := map[string]any{
		"type":         "dfs",
		"ready":        true,
		"enabled":      true,
		"total_files":  int32(0),
		"active_files": int32(0),
	}

	// Add cache stats
	if m.cache != nil {
		stats["total_files"] = m.cache.totalFiles.Load()
		stats["active_files"] = m.cache.activeFiles.Load()
		for k, v := range m.cache.GetStats() {
			stats["cache_"+k] = v
		}
	}

	return stats
}

func (m *Manager) CleanupCache() map[string]any {
	if m.cache == nil {
		return map[string]any{
			"cleanup_status": "unsupported",
			"cleanup_result": "cache is not initialized",
		}
	}
	return m.cache.RunCleanup()
}

func (m *Manager) PurgeCache() map[string]any {
	if m.cache == nil {
		return map[string]any{
			"purge_status": "unsupported",
			"purge_result": "cache is not initialized",
		}
	}
	return m.cache.PurgeCache()
}
