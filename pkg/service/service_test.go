package service_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/logger"
	"github.com/sirrobot01/decypharr/internal/task"
	"github.com/sirrobot01/decypharr/pkg/library/librarytest"
	"github.com/sirrobot01/decypharr/pkg/service"
	"github.com/sirrobot01/decypharr/pkg/service/servicetest"
)

const hash = "0123456789abcdef0123456789abcdef01234567"

func TestStartServesTheStoredLibrary(t *testing.T) {
	t.Parallel()
	svc := servicetest.New(t, nil, librarytest.Item(hash, "Movie", librarytest.File("movie.mkv", 5)))
	entry, found := svc.Library.EntryByFolder("Movie")
	if !found || entry.ID != hash {
		t.Fatalf("EntryByFolder = %+v, %t", entry, found)
	}
	if !filepath.IsAbs(entry.MountPath) {
		t.Fatalf("mount path %q is not absolute", entry.MountPath)
	}
}

func TestStartAdmitsGrabsForAProfile(t *testing.T) {
	t.Parallel()
	svc := servicetest.New(t, nil)
	added, err := svc.Runtime.Commander().Add(t.Context(), api.AddRequest{
		Protocol: grab.ProtocolTorrent, Category: "sonarr", ReleaseName: "Show", InfoHash: hash,
		Magnet: "magnet:?xt=urn:btih:" + hash,
	})
	if err != nil || added.Grab.State.ID == "" {
		t.Fatalf("Add = %+v, %v", added, err)
	}
	held, err := svc.Runtime.Grabs(t.Context(), store.GrabFilter{})
	if err != nil || len(held) != 1 {
		t.Fatalf("Grabs = %d, %v", len(held), err)
	}
}

func TestStartRefusesALibraryThatWasNotMigrated(t *testing.T) {
	t.Parallel()
	cfg := servicetest.Config(t, nil)
	legacy := service.LegacyStoreDir(cfg.Get())
	if err := os.MkdirAll(legacy, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "entries.db"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := task.NewRoot(context.WithoutCancel(t.Context()), "test", zerolog.Nop())
	defer root.Close()
	if _, err := service.Start(root, cfg, logger.Discard()); !errors.Is(err, service.ErrNotMigrated) {
		t.Fatalf("Start = %v, want ErrNotMigrated", err)
	}
	if _, err := os.Stat(service.DatabasePath(cfg.Get())); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused start left a database: %v", err)
	}
}

func TestPruneMarksOnlyWhatNoLinkReaches(t *testing.T) {
	t.Parallel()
	const other = "89abcdef0123456789abcdef0123456789abcdef"
	roots, mount := t.TempDir(), t.TempDir()
	link := filepath.Join(roots, "movie.mkv")
	if err := os.Symlink(filepath.Join(mount, "__all__", "Movie", "movie.mkv"), link); err != nil {
		t.Fatal(err)
	}
	svc := servicetest.New(t, func(cfg *config.Config) {
		cfg.Mount.MountPath = mount
		cfg.Prune = config.Prune{
			Enabled: true, Mode: config.PruneModeDelete, Interval: "1h", Grace: "168h", Roots: []string{roots},
		}
	},
		librarytest.Item(hash, "Movie", librarytest.File("movie.mkv", 5)),
		librarytest.Item(other, "Unused", librarytest.File("unused.mkv", 5)),
	)
	status, err := svc.Prune(t.Context(), false)
	if err != nil || status.Links != 1 || status.Referenced != 1 || status.Marked != 1 || status.Deleted != 0 {
		t.Fatalf("Prune = %+v, %v", status, err)
	}
	_, candidates, err := svc.PruneStatus(t.Context())
	if err != nil || len(candidates) != 1 || candidates[0].ItemID != other {
		t.Fatalf("PruneStatus = %+v, %v", candidates, err)
	}
	if err = os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if status, err = svc.Prune(t.Context(), true); err == nil || status.Aborted == "" {
		t.Fatalf("Prune of a root without links = %+v, %v, want it to stop", status, err)
	}
}

func TestPruneIsRefusedWhenItIsOff(t *testing.T) {
	t.Parallel()
	if _, err := servicetest.New(t, nil).Prune(t.Context(), false); !errors.Is(err, service.ErrPruneDisabled) {
		t.Fatalf("Prune = %v, want ErrPruneDisabled", err)
	}
}

func TestDeletingAnItemDropsItFromTheLibrary(t *testing.T) {
	t.Parallel()
	svc := servicetest.New(t, nil, librarytest.Item(hash, "Movie", librarytest.File("movie.mkv", 5)))
	if err := svc.DeleteItem(t.Context(), "unknown", "test"); !errors.Is(err, service.ErrNoItem) {
		t.Fatalf("DeleteItem of an unknown item = %v, want ErrNoItem", err)
	}
	if err := svc.DeleteItem(t.Context(), hash, "test"); err != nil {
		t.Fatal(err)
	}
	if _, found, err := svc.Store.GetLibraryItem(t.Context(), hash); found || err != nil {
		t.Fatalf("the item is still stored: %t, %v", found, err)
	}
}

func TestDeletingAGrabKeepsItsLibraryItemUnlessAsked(t *testing.T) {
	t.Parallel()
	for name, withItem := range map[string]bool{"keep": false, "remove": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			svc := servicetest.New(t, nil, librarytest.Item(hash, "Movie", librarytest.File("movie.mkv", 5)))
			added, err := svc.Runtime.Commander().Add(t.Context(), api.AddRequest{
				Protocol: grab.ProtocolTorrent, Category: "sonarr", ReleaseName: "Movie", InfoHash: hash,
				Magnet: "magnet:?xt=urn:btih:" + hash,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err = svc.DeleteGrab(t.Context(), added.Grab.State.ID, withItem, "test"); err != nil {
				t.Fatal(err)
			}
			if _, found, getErr := svc.Store.GetLibraryItem(t.Context(), hash); found == withItem || getErr != nil {
				t.Fatalf("the item is stored: %t, %v", found, getErr)
			}
		})
	}
	if err := servicetest.New(t, nil).
		DeleteGrab(t.Context(), "unknown", false, "test"); !errors.Is(
		err,
		service.ErrNoGrab,
	) {
		t.Fatalf("DeleteGrab of an unknown grab = %v, want ErrNoGrab", err)
	}
}
