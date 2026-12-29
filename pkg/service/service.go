package service

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/puzpuzpuz/xsync/v4"
	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/bandwidth"
	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
	"github.com/sirrobot01/decypharr/internal/logger"
	"github.com/sirrobot01/decypharr/internal/task"
	debridtypes "github.com/sirrobot01/decypharr/pkg/debrid/types"
	"github.com/sirrobot01/decypharr/pkg/library"
	"github.com/sirrobot01/decypharr/pkg/mount"
	"github.com/sirrobot01/decypharr/pkg/notifications"
	"github.com/sirrobot01/decypharr/pkg/strm/export"
	"github.com/sirrobot01/decypharr/pkg/usenet"
)

const (
	DatabaseName = "decypharr.db"

	stagingDir      = "staging"
	defaultMountDir = "mount"
	coreStopTimeout = 15 * time.Second
)

type Service struct {
	Config        *config.Store
	Runtime       *runtime.Runtime
	Store         *store.Store
	Manifests     *meta.Store
	Library       *library.Library
	Profiles      profile.Registry
	Usenet        *usenet.Usenet
	Bandwidth     *bandwidth.Limiter
	Notifications *notifications.Service
	Exporter      *export.Reconciler
	TLS           *tls.Config
	StartedAt     time.Time

	log         zerolog.Logger
	logs        *logger.Factory
	booted      *config.Config
	accounts    []debridAccount
	stream      *http.Client
	speedTests  *xsync.Map[string, debridtypes.SpeedTestResult]
	mounted     atomic.Pointer[mountHolder]
	references  *references
	background  *task.Group
	inspections inspections
	repairs     *repairLog
}

type mountHolder struct{ manager mount.Manager }

func DatabasePath(cfg *config.Config) string { return filepath.Join(cfg.Dir(), DatabaseName) }

func ManifestDir(cfg *config.Config) string { return filepath.Join(cfg.Dir(), "usenet", "meta") }

func Start(g *task.Group, cfg *config.Store, logs *logger.Factory) (*Service, error) {
	booted := cfg.Get()
	if err := refuseUnmigrated(booted); err != nil {
		return nil, err
	}
	tlsConfig, err := booted.TLSClientConfig()
	if err != nil {
		return nil, err
	}
	registry, err := booted.Registry()
	if err != nil {
		return nil, err
	}
	limiter := bandwidth.New(booted.GetMaxDownloadSpeed())
	s := &Service{
		Config: cfg, Profiles: registry, Bandwidth: limiter, TLS: tlsConfig,
		StartedAt: time.Now(), log: logs.New("service"), logs: logs, booted: booted,
		stream:      streamingClient(tlsConfig, limiter),
		speedTests:  xsync.NewMap[string, debridtypes.SpeedTestResult](),
		inspections: newInspections(),
		repairs:     &repairLog{},
	}
	s.SetMount(mount.None())
	if err = s.openStores(g); err != nil {
		return nil, err
	}
	s.Notifications = notifications.New(
		g.Child("notifications"), &booted.Notifications, tlsConfig, logs.New("notifications"))
	if err = s.startUsenet(g.Child("usenet")); err != nil {
		return nil, err
	}
	s.accounts = s.debridAccounts()
	if s.Runtime, err = s.newRuntime(); err != nil {
		return nil, err
	}
	return s, s.start(g)
}

func (s *Service) openStores(g *task.Group) error {
	held, err := store.Open(g.Context(), DatabasePath(s.booted))
	if err != nil {
		return err
	}
	manifests, err := meta.Open(ManifestDir(s.booted))
	if err != nil {
		return errors.Join(err, held.Close())
	}
	s.Store, s.Manifests = held, manifests
	err = g.Root().Finally("stores", func() error { return errors.Join(manifests.Close(), held.Close()) })
	if err != nil {
		return errors.Join(err, manifests.Close(), held.Close())
	}
	return nil
}

func (s *Service) start(g *task.Group) error {
	core, shelf := g.Child("core"), g.Child("library")
	s.background = g.Child("background")
	opened, err := library.Open(g.Context(), library.Config{
		Source: s.Runtime, Providers: s.providerNames(), Folders: s.booted.VirtualFolders,
		Links: library.NewLinks(s.linkAccounts(), nil, s.logs.New("links")), Articles: s.articles(),
		StreamClient: s.streamClient(), OnChange: s.libraryChanged, OnBroken: s.inspect,
		Logger: s.logs.New("library"),
	})
	if err != nil {
		return err
	}
	s.Library = opened
	s.references.follow(opened)
	s.Exporter = export.NewReconciler(
		g.Child("strm"), s.Config, opened, s.openForExport, s.logs.New("strm"))
	if err = shelf.Go("watch", opened.Watch); err != nil {
		return err
	}
	if err = core.Go("drain", func(ctx context.Context) error {
		<-ctx.Done()
		s.Runtime.Drain()
		return nil
	}); err != nil {
		return err
	}
	if err = s.Runtime.Start(core.Context()); err != nil {
		return err
	}
	if err = core.GoCritical("runtime", s.Runtime.Wait); err != nil {
		return err
	}
	s.Exporter.SweepAsync("startup")
	return nil
}

func (s *Service) SetMount(manager mount.Manager) {
	if manager == nil {
		manager = mount.None()
	}
	s.mounted.Store(&mountHolder{manager: manager})
}

func (s *Service) Mount() mount.Manager { return s.mounted.Load().manager }

func (s *Service) RefreshMount() error {
	dirs := strings.FieldsFunc(s.Config.Get().RefreshDirs, func(r rune) bool { return r == ',' || r == '&' })
	if len(dirs) == 0 {
		dirs = []string{library.EntryAllFolder}
	}
	return s.Mount().Refresh(dirs)
}

func (s *Service) ApplyVirtualFolders(folders []config.VirtualFolder) error {
	if err := s.Library.ApplyVirtualFolders(folders); err != nil {
		return err
	}
	return s.Mount().Refresh([]string{""})
}

func (s *Service) libraryChanged(changed, removed []*library.Entry) {
	for _, entry := range changed {
		s.Exporter.SyncEntryAsync(entry)
	}
	for _, entry := range removed {
		s.Exporter.RemoveEntryAsync(entry)
	}
	s.behind("refresh the mount", func(context.Context) error { return s.RefreshMount() })
}

func (s *Service) behind(name string, work func(ctx context.Context) error) {
	if err := s.background.Go(name, work); err != nil {
		s.log.Debug().Err(err).Str("task", name).Msg("Skipped: the service is stopping")
	}
}

func (s *Service) Uptime() time.Duration { return time.Since(s.StartedAt) }

func (s *Service) Refusals() map[string]uint64 {
	out := map[string]uint64{"notifications": s.Notifications.Refused()}
	if reporter, ok := s.Mount().(mount.RefusalReporter); ok {
		maps.Copy(out, reporter.Refusals())
	}
	return out
}

func (s *Service) Clients() map[string]*DebridClient {
	out := make(map[string]*DebridClient, len(s.accounts))
	for _, account := range s.accounts {
		if account.info != nil {
			out[account.config.Name] = account.info
		}
	}
	return out
}

func (s *Service) providerNames() []string {
	out := make([]string, 0, len(s.booted.Debrids)+1)
	for _, held := range s.booted.Debrids {
		out = append(out, held.Name)
	}
	return out
}

func MountRoot(cfg *config.Config) (string, error) {
	root, err := filepath.Abs(cmp.Or(cfg.Mount.MountPath, filepath.Join(cfg.Dir(), defaultMountDir)))
	if err != nil {
		return "", fmt.Errorf("find the mount root: %w", err)
	}
	return root, nil
}

func (s *Service) streamClient() *http.Client { return s.stream }
