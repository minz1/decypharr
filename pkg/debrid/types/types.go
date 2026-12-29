package types

import (
	"sync"
	"time"
)

// File carries the path and assigned display name of a torrent file.
type File struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type LibraryStats struct {
	Total       int `json:"total"`
	Bad         int `json:"bad"`
	ActiveLinks int `json:"active_links"`
}

type Stats struct {
	Profile         *Profile         `json:"profile"`
	Library         LibraryStats     `json:"library"`
	Accounts        []map[string]any `json:"accounts"`
	SpeedTestResult *SpeedTestResult `json:"speed_test_result,omitempty"`
}

type Profile struct {
	Name       string    `json:"name"`
	ID         int64     `json:"id"`
	Username   string    `json:"username"`
	Email      string    `json:"email"`
	Points     int       `json:"points"`
	Type       string    `json:"type"`
	Premium    int64     `json:"premium"`
	Expiration time.Time `json:"expiration"`
}

// SpeedTestResult holds the result of a debrid provider speed test.
type SpeedTestResult struct {
	Provider  string    `json:"provider"`
	SpeedMBps float64   `json:"speed_mbps"`
	LatencyMs int64     `json:"latency_ms"`
	BytesRead int64     `json:"bytes_read"`
	TestedAt  time.Time `json:"tested_at"`
	Error     string    `json:"error,omitempty"`
}

// ProfileCache memoizes a provider profile and is safe for concurrent use.
// The zero value is empty and ready to use.
type ProfileCache struct {
	mu      sync.Mutex
	profile *Profile
	fetched time.Time
}

// Get returns the cached profile while it is younger than ttl (ttl <= 0 never
// expires) and otherwise refreshes it with fetch. Each caller receives its own
// copy, so callers may modify the result. The lock is held across fetch: a caller that arrives during a fetch waits
// for it and gets its result rather than making a second request (bounded by the fetch's own ctx and timeouts).
func (c *ProfileCache) Get(ttl time.Duration, fetch func() (*Profile, error)) (*Profile, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.profile == nil || (ttl > 0 && time.Since(c.fetched) >= ttl) {
		profile, err := fetch()
		if err != nil {
			return nil, err
		}
		c.profile, c.fetched = profile, time.Now()
	}
	profile := *c.profile
	return &profile, nil
}
