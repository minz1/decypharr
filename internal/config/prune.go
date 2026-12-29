package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/sirrobot01/decypharr/internal/utils"
)

const (
	minPruneGrace    = time.Hour
	maxPruneInterval = 24 * time.Hour
)

type PruneMode string

const (
	PruneModeReport PruneMode = "report"
	PruneModeDelete PruneMode = "delete"
)

type Prune struct {
	Enabled  bool      `json:"enabled,omitempty"`
	Mode     PruneMode `json:"mode,omitempty"`
	Interval string    `json:"interval,omitempty"`
	Grace    string    `json:"grace,omitempty"`
	Roots    []string  `json:"roots,omitempty"`
}

func (p Prune) IsZero() bool {
	return !p.Enabled && p.Mode == "" && p.Interval == "" && p.Grace == "" && len(p.Roots) == 0
}

func (p Prune) GraceDuration() time.Duration { return durationOrZero(p.Grace) }

func (p Prune) IntervalDuration() time.Duration { return durationOrZero(p.Interval) }

func (c *Config) applyPruneDefaults() {
	if c.Prune.Mode == "" {
		c.Prune.Mode = PruneModeReport
	}
	if c.Prune.Interval == "" {
		c.Prune.Interval = "1h"
	}
	if c.Prune.Grace == "" {
		c.Prune.Grace = "168h"
	}
}

func (p Prune) validate(strmEnabled bool) error {
	if !p.Enabled {
		return nil
	}
	if strmEnabled {
		return errors.New("prune cannot be enabled together with STRM")
	}
	if p.Mode != PruneModeReport && p.Mode != PruneModeDelete {
		return fmt.Errorf("prune mode %q must be %q or %q", p.Mode, PruneModeReport, PruneModeDelete)
	}
	interval, err := utils.ParseDuration(p.Interval)
	if err != nil {
		return fmt.Errorf("prune interval: %w", err)
	}
	if interval <= 0 || interval > maxPruneInterval {
		return fmt.Errorf("prune interval %q must be positive and at most %s", p.Interval, maxPruneInterval)
	}
	grace, err := utils.ParseDuration(p.Grace)
	if err != nil {
		return fmt.Errorf("prune grace: %w", err)
	}
	if grace < minPruneGrace {
		return fmt.Errorf("prune grace %q must be at least %s", p.Grace, minPruneGrace)
	}
	if grace < 2*interval {
		return fmt.Errorf("prune grace %q must be at least twice the interval %q", p.Grace, p.Interval)
	}
	if len(p.Roots) == 0 {
		return errors.New("prune requires at least one root")
	}
	for _, r := range p.Roots {
		if !filepath.IsAbs(r) || filepath.Clean(r) != r || r == "/" {
			return fmt.Errorf("prune root %q must be a clean absolute path other than /", r)
		}
	}
	return nil
}
