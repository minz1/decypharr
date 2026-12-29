package config

import (
	"errors"
	"fmt"
	"time"

	"github.com/sirrobot01/decypharr/internal/utils"
)

const (
	defaultRepairInterval   = "24h"
	defaultBreakerWindow    = "1h"
	defaultBreakerThreshold = 10
	minRepairInterval       = 10 * time.Minute
)

type Repair struct {
	Enabled          bool   `json:"enabled,omitempty"`
	Interval         string `json:"interval,omitempty"`
	BreakerWindow    string `json:"breaker_window,omitempty"`
	BreakerThreshold int    `json:"breaker_threshold,omitempty"`
}

func (r Repair) IsZero() bool { return r == Repair{} }

func (r Repair) IntervalDuration() time.Duration { return durationOrZero(r.Interval) }

func (r Repair) WindowDuration() time.Duration { return durationOrZero(r.BreakerWindow) }

func durationOrZero(value string) time.Duration {
	parsed, err := utils.ParseDuration(value)
	if err != nil {
		return 0
	}
	return parsed
}

func (c *Config) applyRepairDefaults() {
	if c.Repair.Interval == "" {
		c.Repair.Interval = defaultRepairInterval
	}
	if c.Repair.BreakerWindow == "" {
		c.Repair.BreakerWindow = defaultBreakerWindow
	}
	if c.Repair.BreakerThreshold == 0 {
		c.Repair.BreakerThreshold = defaultBreakerThreshold
	}
}

func (r Repair) validate() error {
	if r.Enabled {
		interval, err := utils.ParseDuration(r.Interval)
		if err != nil {
			return fmt.Errorf("repair interval: %w", err)
		}
		if interval < minRepairInterval {
			return fmt.Errorf("repair interval %q must be at least %s", r.Interval, minRepairInterval)
		}
	}
	if r.BreakerWindow != "" {
		window, err := utils.ParseDuration(r.BreakerWindow)
		if err != nil {
			return fmt.Errorf("repair breaker_window: %w", err)
		}
		if window <= 0 {
			return fmt.Errorf("repair breaker_window %q must be positive", r.BreakerWindow)
		}
	}
	if r.BreakerThreshold < 0 {
		return errors.New("repair breaker_threshold must not be negative")
	}
	return nil
}
