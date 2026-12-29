package decypharr

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strconv"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/logger"
	"github.com/sirrobot01/decypharr/internal/task"
	"github.com/sirrobot01/decypharr/pkg/library"
	"github.com/sirrobot01/decypharr/pkg/mount"
	"github.com/sirrobot01/decypharr/pkg/mount/dfs"
	"github.com/sirrobot01/decypharr/pkg/mount/external"
	"github.com/sirrobot01/decypharr/pkg/mount/rclone"
	"github.com/sirrobot01/decypharr/pkg/server"
	"github.com/sirrobot01/decypharr/pkg/server/webdav"
	"github.com/sirrobot01/decypharr/pkg/service"
	"github.com/sirrobot01/decypharr/pkg/share"
	"github.com/sirrobot01/decypharr/pkg/version"
)

// Start runs decypharr from the data folder dataDir until ctx is cancelled or
// a service fails. Each generation loads the configuration and builds its own
// object graph under its own task root; a requested restart drains the
// generation, re-reads the configuration and starts the next one. A failed
// generation ends the process with its error, so the service manager restarts
// it.
func Start(ctx context.Context, dataDir string) error {
	if umaskStr := os.Getenv("UMASK"); umaskStr != "" {
		umask, err := strconv.ParseInt(umaskStr, 8, 32)
		if err != nil {
			return fmt.Errorf("invalid UMASK value: %s", umaskStr)
		}
		SetUmask(int(umask))
	}

	// chi's method table is process state: register the WebDAV verbs once,
	// before any generation builds its routers.
	webdav.RegisterMethods()

	// The rotating log file outlives generations: every component logger of
	// every generation shares this one rotator.
	logFile, err := logger.OpenRotatingFile(dataDir)
	if err != nil {
		return err
	}
	defer func() { _ = logFile.Close() }()

	return supervisor{
		load: func() (*config.Config, error) { return config.Load(dataDir, os.LookupEnv) },
		logs: func(cfg *config.Config) *logger.Factory {
			return logger.NewFactory(cfg.LogLevel, os.Stdout, logFile)
		},
		build:         buildServices,
		drainDeadline: generationDrainDeadline,
	}.run(ctx)
}

// buildServices starts one generation's services as children of gen.root.
// Children stop newest first, so they are created in dependency order:
//
//	service → http → mount{run, stopping} → share{export, nfs, smb}
//
// The share servers read through the library, so they stop first; then the
// mount, whose "stopping" child arms the mount's 8s slice before the mount's
// own stop begins; then the server; the service, which holds the grab actors
// and the stores, stops last.
func buildServices(gen *generation, cfg *config.Config, logs *logger.Factory) (func(), error) {
	root := gen.root
	store := config.NewStore(cfg)
	slice := newMountSlice(gen)
	cleanup := func() {
		slice.release()
		runtime.GC() // refresh GC once the generation is gone
	}

	svc, err := service.Start(root.Child("service"), store, logs)
	if err != nil {
		return cleanup, err
	}

	// ascii banner
	fmt.Fprintf(os.Stdout, `
+-------------------------------------------------------+
|                                                       |
|  ╔╦╗╔═╗╔═╗╦ ╦╔═╗╦ ╦╔═╗╦═╗╦═╗                          |
|   ║║║╣ ║  └┬┘╠═╝╠═╣╠═╣╠╦╝╠╦╝ (%s)        |
|  ═╩╝╚═╝╚═╝ ┴ ╩  ╩ ╩╩ ╩╩╚═╩╚═                          |
|                                                       |
+-------------------------------------------------------+
|  Log Level: %s                                        |
+-------------------------------------------------------+
`, version.GetInfo(), cfg.LogLevel)

	svc.SetMount(newMount(svc, cfg, logs))
	shares := &shareStates{}
	srv, err := server.New(root.Context(), svc, logs, shares.accessState())
	if err != nil {
		return cleanup, err
	}
	srv.SetRestartFunc(gen.RequestRestart)
	srv.SetTaskSnapshot(root.Snapshot)
	srv.SetActorSnapshot(svc.Runtime.Actors)
	srv.SetRefusals(refusals(gen, svc))
	srv.SetStopContext(gen.stopContext)
	gen.OnRestartRejected(func(cause error) { store.MarkRestartFailed(cause) })

	if err = srv.Start(root.Child("http")); err != nil {
		return cleanup, err
	}
	if err = startMountGroup(root, svc.Mount(), slice, srv.Stopped(), logs.New("mount")); err != nil {
		return cleanup, err
	}
	return cleanup, startShares(root.Child("share"), shares, svc.Library, cfg, logs)
}

// refusals lists every state machine's refused illegal moves: the service's
// machines, its mount's, and the generation's own.
func refusals(gen *generation, svc interface{ Refusals() map[string]uint64 }) func() map[string]uint64 {
	return func() map[string]uint64 {
		out := svc.Refusals()
		out["generation"] = gen.Refused()
		return out
	}
}

// startShares starts NFS and SMB, when enabled, over one shared export. The
// export is created first so it stops last: NFS and SMB export the same
// catalog through one cache, and a second cache over the same directory would
// delete the first one's files. Each started server's group is recorded in
// states for the stats collector.
func startShares(
	g *task.Group, states *shareStates, catalog *library.Library, cfg *config.Config, logs *logger.Factory,
) error {
	if !cfg.NFS.Enabled && !cfg.SMB.Enabled {
		return nil
	}
	export, err := share.NewExport(g.Child("export"), catalog, cfg.ShareCache, logs.New("share"))
	if err != nil {
		return err
	}
	if cfg.NFS.Enabled {
		nfs := share.NewNFS(catalog, export, cfg.NFS, cfg.Dir(), logs.New("nfs"))
		group := g.Child("nfs")
		states.setNFS(group)
		if err = group.GoCritical("serve", nfs.Start); err != nil {
			return err
		}
	}
	if cfg.SMB.Enabled {
		smb := share.NewSMB(export, cfg.SMB, logs.New("smb"))
		group := g.Child("smb")
		states.setSMB(group)
		if err = group.GoCritical("serve", smb.Start); err != nil {
			return err
		}
	}
	return nil
}

// newMount builds the mount manager the configuration asks for. It is handed
// over as is: the HTTP API finds the DFS cache operations by type assertion on
// it, so it must not be wrapped.
func newMount(svc *service.Service, cfg *config.Config, logs *logger.Factory) mount.Manager {
	switch cfg.Mount.Type {
	case config.MountTypeRclone:
		return rclone.NewManager(svc.TLS, cfg, logs.New("rclone"))
	case config.MountTypeDFS:
		return dfs.NewManager(svc.Library, cfg, logs)
	case config.MountTypeExternalRclone:
		return external.NewManager(svc.TLS, cfg, logs.New("external"))
	case config.MountTypeNone:
		return mount.None()
	default:
		return mount.None()
	}
}
