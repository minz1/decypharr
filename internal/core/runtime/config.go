package runtime

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outbox"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/provider"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/core/usenet"
	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
)

type UsenetPipeline interface {
	Run(ctx context.Context, request usenet.Request) usenet.PipelineResult
}

type OutboxConfig struct {
	Breaker        outbox.BreakerConfig
	Backoff        outbox.Backoff
	MaxAttempts    outbox.MaxAttempts
	BatchSize      int
	PollInterval   time.Duration
	HandlerTimeout time.Duration
}

type Config struct {
	Store        *store.Store
	Profiles     profile.Registry
	DownloadRoot string
	MountRoot    string
	DirMode      fs.FileMode
	FileMode     fs.FileMode
	Stager       api.Stager
	Providers    []provider.Client
	Arrs         map[string]outbox.ArrClient

	Usenet      UsenetPipeline
	UsenetRules func(admission grab.Admission) usenet.Rules
	Manifests   *meta.Store

	StreamURL        func(itemID string, file store.LibraryFile) string
	LinkDownloader   Downloader
	UsenetDownloader Downloader
	References       ReferenceChecker
	Prober           Prober

	Outbox OutboxConfig
	Timing Timing
	Limits Limits

	OnMove        func(from, to grab.State)
	OnRepair      func(run RepairRun, report RepairReport, err error)
	OnPrune       func(report PruneReport, err error)
	Now           func() time.Time
	NewID         func() string
	Logger        zerolog.Logger
	CommandLogger *slog.Logger
}

type Timing struct {
	Deadlines           grab.Deadlines
	Poll                time.Duration
	RetryBase           time.Duration
	RetryMax            time.Duration
	ReapBase            time.Duration
	ReapMax             time.Duration
	AccountPause        time.Duration
	SubmitTimeout       time.Duration
	SubmitGrace         time.Duration
	PollTimeout         time.Duration
	ProbeTimeout        time.Duration
	DownloadStall       time.Duration
	StoreTimeout        time.Duration
	StopTimeout         time.Duration
	Housekeeping        time.Duration
	FailedRetention     time.Duration
	OutboxDoneRetention time.Duration
	OutboxDeadRetention time.Duration
	OrphanMinAge        time.Duration
	PruneRetention      time.Duration
	PruneInterval       time.Duration
	RepairInterval      time.Duration
	SwitchGrace         time.Duration
}

type Limits struct {
	Placements     int
	UsenetRuns     int
	UsenetAttempts int
	ActionAttempts int
	Downloads      int
}

const (
	defaultSubmitting          = 10 * time.Minute
	defaultPreparing           = time.Hour
	defaultThrottled           = time.Minute
	defaultThrottledMax        = 30 * time.Minute
	defaultStalled             = 6 * time.Hour
	defaultAwaitingLinks       = time.Hour
	defaultPoll                = 10 * time.Second
	defaultRetryBase           = 5 * time.Second
	defaultRetryMax            = 5 * time.Minute
	defaultReapBase            = time.Second
	defaultReapMax             = time.Minute
	defaultAccountPause        = 5 * time.Minute
	defaultSubmitTimeout       = 2 * time.Minute
	defaultSubmitGrace         = 15 * time.Second
	defaultPollTimeout         = time.Minute
	defaultProbeTimeout        = time.Minute
	defaultDownloadStall       = 2 * time.Minute
	defaultStoreTimeout        = 15 * time.Second
	defaultStopTimeout         = 45 * time.Second
	defaultHousekeeping        = 10 * time.Minute
	defaultFailedRetention     = 72 * time.Hour
	defaultOutboxDoneRetention = 7 * 24 * time.Hour
	defaultOutboxDeadRetention = 30 * 24 * time.Hour
	defaultOrphanMinAge        = 24 * time.Hour
	defaultPruneInterval       = time.Hour
	defaultSwitchGrace         = 10 * time.Minute
	addSettle                  = 90 * time.Second
	stopShare                  = 2

	defaultDirMode  = fs.ModeSetgid | 0o770
	defaultFileMode = 0o660

	defaultPlacements     = 5
	defaultUsenetRuns     = 2
	defaultUsenetAttempts = 5
	defaultActionAttempts = 10
	defaultDownloads      = 5
)

func (t Timing) withDefaults() (Timing, error) {
	for name, limit := range map[string]struct {
		value    *time.Duration
		fallback time.Duration
	}{
		"submitting deadline":     {&t.Deadlines.Submitting, defaultSubmitting},
		"preparing deadline":      {&t.Deadlines.Preparing, defaultPreparing},
		"throttled deadline":      {&t.Deadlines.Throttled, defaultThrottled},
		"longest throttle":        {&t.Deadlines.ThrottledMax, defaultThrottledMax},
		"stalled deadline":        {&t.Deadlines.Stalled, defaultStalled},
		"awaiting links deadline": {&t.Deadlines.AwaitingLinks, defaultAwaitingLinks},
		"poll interval":           {&t.Poll, defaultPoll},
		"retry base":              {&t.RetryBase, defaultRetryBase},
		"longest retry":           {&t.RetryMax, defaultRetryMax},
		"reap base":               {&t.ReapBase, defaultReapBase},
		"longest reap wait":       {&t.ReapMax, defaultReapMax},
		"account pause":           {&t.AccountPause, defaultAccountPause},
		"submit timeout":          {&t.SubmitTimeout, defaultSubmitTimeout},
		"submit grace":            {&t.SubmitGrace, defaultSubmitGrace},
		"poll timeout":            {&t.PollTimeout, defaultPollTimeout},
		"probe timeout":           {&t.ProbeTimeout, defaultProbeTimeout},
		"download stall":          {&t.DownloadStall, defaultDownloadStall},
		"store timeout":           {&t.StoreTimeout, defaultStoreTimeout},
		"stop timeout":            {&t.StopTimeout, defaultStopTimeout},
		"housekeeping interval":   {&t.Housekeeping, defaultHousekeeping},
		"failed retention":        {&t.FailedRetention, defaultFailedRetention},
		"outbox done retention":   {&t.OutboxDoneRetention, defaultOutboxDoneRetention},
		"outbox dead retention":   {&t.OutboxDeadRetention, defaultOutboxDeadRetention},
		"orphan minimum age":      {&t.OrphanMinAge, defaultOrphanMinAge},
		"prune interval":          {&t.PruneInterval, defaultPruneInterval},
		"switch grace":            {&t.SwitchGrace, defaultSwitchGrace},
		"prune retention":         {&t.PruneRetention, 0},
		"repair interval":         {&t.RepairInterval, 0},
	} {
		if *limit.value < 0 {
			return Timing{}, fmt.Errorf("the %s is negative", name)
		}
		if *limit.value == 0 {
			*limit.value = limit.fallback
		}
	}
	t.SubmitGrace = min(t.SubmitGrace, t.StopTimeout/stopShare)
	return t, nil
}

func (l Limits) withDefaults() (Limits, error) {
	for _, limit := range []struct {
		value    *int
		fallback int
	}{
		{&l.Placements, defaultPlacements},
		{&l.UsenetRuns, defaultUsenetRuns},
		{&l.UsenetAttempts, defaultUsenetAttempts},
		{&l.ActionAttempts, defaultActionAttempts},
		{&l.Downloads, defaultDownloads},
	} {
		if *limit.value < 0 {
			return Limits{}, errors.New("a limit is negative")
		}
		if *limit.value == 0 {
			*limit.value = limit.fallback
		}
	}
	return l, nil
}

func (c Config) withDefaults() (Config, error) {
	var problems []error
	require := func(ok bool, problem string) {
		if !ok {
			problems = append(problems, errors.New(problem))
		}
	}
	require(c.Store != nil, "no store")
	require(c.Stager != nil, "no stager")
	require(filepath.IsAbs(c.MountRoot), "the mount root is not an absolute path")
	require(c.StreamURL != nil, "no stream URL builder")
	if c.Usenet != nil {
		require(c.Manifests != nil, "a usenet pipeline needs the manifest store")
		require(c.UsenetRules != nil, "a usenet pipeline needs file rules")
	}
	c.DirMode = cmp.Or(c.DirMode, defaultDirMode)
	c.FileMode = cmp.Or(c.FileMode, defaultFileMode)
	if c.Now == nil {
		c.Now = time.Now
	}
	var timingErr, limitsErr error
	c.Timing, timingErr = c.Timing.withDefaults()
	c.Limits, limitsErr = c.Limits.withDefaults()
	return c, errors.Join(append(problems, timingErr, limitsErr)...)
}

func (t Timing) retry(tries int) time.Duration { return backoff(t.RetryBase, t.RetryMax, tries) }

func (t Timing) reap(tries int) time.Duration { return backoff(t.ReapBase, t.ReapMax, tries) }

func backoff(base, ceiling time.Duration, tries int) time.Duration {
	wait := min(base, ceiling)
	for range tries - 1 {
		if wait >= ceiling {
			break
		}
		wait = min(ceiling, wait+wait)
	}
	return wait
}
