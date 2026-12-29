package service

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/bandwidth"
	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/arr"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/outbox"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
	coreusenet "github.com/sirrobot01/decypharr/internal/core/usenet"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/task"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/library"
	"github.com/sirrobot01/decypharr/pkg/strm"
	"github.com/sirrobot01/decypharr/pkg/usenet"
)

const arrTimeout = 30 * time.Second

func (s *Service) newRuntime() (*runtime.Runtime, error) {
	cfg := s.booted
	root, err := MountRoot(cfg)
	if err != nil {
		return nil, err
	}
	downloads, err := filepath.Abs(cfg.DownloadFolder)
	if err != nil {
		return nil, err
	}
	s.references = newReferences(cfg.Prune.Roots, root)
	built := runtime.Config{
		Store: s.Store, Profiles: s.Profiles, DownloadRoot: downloads,
		MountRoot: filepath.Join(root, library.EntryAllFolder),
		DirMode:   cfg.SharedDirModeValue(), FileMode: cfg.SharedFileModeValue(),
		Stager: api.NewFileStager(filepath.Join(cfg.Dir(), stagingDir)), Providers: s.providers(), Arrs: s.arrs(),
		Manifests: s.Manifests, UsenetRules: s.usenetRules, StreamURL: s.StreamURL,
		LinkDownloader: pacedDownloader{fetch: runtime.NewHTTPDownloader(), limiter: s.Bandwidth},
		Outbox: runtime.OutboxConfig{Breaker: outbox.BreakerConfig{
			Window: cfg.Repair.WindowDuration(), Threshold: cfg.Repair.BreakerThreshold,
		}},
		Timing: s.timing(), Limits: runtime.Limits{Downloads: cfg.MaxActiveDownloads},
		OnMove: s.grabMoved, OnRepairStart: s.repairs.begin, OnRepair: s.repaired, OnPrune: s.references.pruned,
		Logger: s.logs.New("core"), CommandLogger: s.commandLogger(),
	}
	if cfg.Prune.Enabled {
		built.References = s.references
	}
	if err = s.wireUsenet(&built); err != nil {
		return nil, err
	}
	return runtime.New(built)
}

func (s *Service) wireUsenet(built *runtime.Config) error {
	prober := runtime.ProberConfig{Providers: built.Providers}
	if s.Usenet != nil {
		articles := coreusenet.NewNNTPArticles(s.Usenet.Client())
		pipeline, err := coreusenet.NewPipeline(articles, s.Manifests, coreusenet.Config{
			Connections: s.booted.Usenet.ProcessingMaxConnections,
		})
		if err != nil {
			return err
		}
		built.Usenet, built.UsenetDownloader = pipeline, articleDownloader{usenet: s.Usenet}
		prober.Manifests, prober.Articles = s.Manifests, articles
	}
	standard, err := runtime.NewProber(prober)
	built.Prober = standard
	return err
}

func (s *Service) commandLogger() *slog.Logger {
	return slog.New(zerolog.NewSlogHandler(s.logs.New("api")))
}

func (s *Service) timing() runtime.Timing {
	cfg := s.booted
	out := runtime.Timing{
		StopTimeout: coreStopTimeout, PruneInterval: cfg.Prune.IntervalDuration(),
		Deadlines: grab.Deadlines{
			Stalled: optionalDuration(
				cfg.RemoveStalledAfter,
			),
			Preparing: optionalDuration(cfg.Usenet.ProcessingTimeout),
		},
	}
	if cfg.Repair.Enabled {
		out.RepairInterval = cfg.Repair.IntervalDuration()
	}
	if cfg.Prune.Enabled {
		out.PruneRetention = cfg.Prune.GraceDuration()
		if cfg.Prune.Mode == config.PruneModeReport {
			out.PruneRetention = math.MaxInt64
		}
	}
	return out
}

func optionalDuration(value string) time.Duration {
	parsed, err := utils.ParseDuration(value)
	if err != nil {
		return 0
	}
	return max(parsed, 0)
}

func (s *Service) StreamURL(itemID string, file store.LibraryFile) string {
	cfg := s.Config.Get()
	return strm.FileURL(strm.BaseURL(cfg), cfg.Strm.Secret, itemID, file.ID, file.Name)
}

func (s *Service) usenetRules(grab.Admission) coreusenet.Rules {
	cfg := s.Config.Get()
	return coreusenet.Rules{
		Allowed: cfg.AllowedExt, MinSize: cfg.GetMinFileSize(), MaxSize: cfg.GetMaxFileSize(),
		AllowSamples: cfg.AllowSamples,
	}
}

func (s *Service) arrs() map[string]outbox.ArrClient {
	out := map[string]outbox.ArrClient{}
	for _, held := range s.Profiles.Profiles() {
		if held.Arr == nil {
			continue
		}
		client, err := arr.NewClient(arr.Config{
			Name: held.Name, Type: held.Arr.Type, Host: held.Arr.Host, APIKey: held.Arr.Key(os.Getenv),
			HTTP: utils.NewHTTPClient(s.TLS, arrTimeout), Logger: s.logs.New("arr"),
		})
		if err != nil {
			s.log.Error().
				Err(err).
				Str("profile", held.Name).
				Msg("Could not set up an Arr; its failures stay undelivered")
			continue
		}
		out[held.Name] = client
	}
	return out
}

func (s *Service) startUsenet(g *task.Group) error {
	if len(s.booted.Usenet.Providers) == 0 {
		return nil
	}
	client, err := usenet.New(g, s.booted, s.Manifests, s.logs, nntp.WithBandwidth(s.Bandwidth))
	if err != nil {
		return err
	}
	s.Usenet = client
	return nil
}

func (s *Service) articles() library.Articles {
	if s.Usenet == nil {
		return nil
	}
	return s.Usenet
}

type articleDownloader struct{ usenet *usenet.Usenet }

func (d articleDownloader) Download(ctx context.Context, request runtime.DownloadRequest, into io.Writer) error {
	if request.NZBMetaID == "" {
		return errors.New("the release has no manifest")
	}
	return d.usenet.Download(ctx, usenet.Source{
		MetaID: request.NZBMetaID, FileID: request.File.ID,
		Files: []store.LibraryFileSnapshot{
			{
				ID:        request.File.ID,
				Name:      request.File.Name,
				RelPath:   request.File.RelPath,
				SizeBytes: request.File.SizeBytes,
			},
		},
	}, into, nil)
}

type pacedDownloader struct {
	fetch   runtime.Downloader
	limiter *bandwidth.Limiter
}

func (d pacedDownloader) Download(ctx context.Context, request runtime.DownloadRequest, into io.Writer) error {
	return d.fetch.Download(ctx, request, pacedWriter{ctx: ctx, into: into, limiter: d.limiter})
}

type pacedWriter struct {
	ctx     context.Context
	into    io.Writer
	limiter *bandwidth.Limiter
}

func (w pacedWriter) Write(data []byte) (int, error) {
	if err := w.limiter.Wait(w.ctx, len(data)); err != nil {
		return 0, err
	}
	return w.into.Write(data)
}
