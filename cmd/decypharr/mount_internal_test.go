package decypharr

import (
	"testing"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/logger"
	"github.com/sirrobot01/decypharr/pkg/service/servicetest"
)

func TestDFSMountKeepsItsCacheOperations(t *testing.T) {
	t.Parallel()
	svc := servicetest.New(t, func(cfg *config.Config) { cfg.Mount.Type = config.MountTypeDFS })
	svc.SetMount(newMount(svc, svc.Config.Get(), logger.Discard()))
	installed := svc.Mount()
	if _, ok := installed.(interface {
		CleanupCache() (map[string]any, error)
	}); !ok {
		t.Fatalf("%T lost CleanupCache", installed)
	}
	if _, ok := installed.(interface {
		PurgeCache() (map[string]any, error)
	}); !ok {
		t.Fatalf("%T lost PurgeCache", installed)
	}
}

func TestMountFollowsTheConfiguredType(t *testing.T) {
	t.Parallel()
	svc := servicetest.New(t, nil)
	for kind, want := range map[config.MountType]string{
		config.MountTypeNone: "none", "": "none", config.MountTypeDFS: "dfs",
		config.MountTypeRclone: "rclone", config.MountTypeExternalRclone: "external",
	} {
		cfg := *svc.Config.Get()
		cfg.Mount.Type = kind
		if got := newMount(svc, &cfg, logger.Discard()).Type(); got != want {
			t.Errorf("mount type %q builds %q, want %q", kind, got, want)
		}
	}
}
