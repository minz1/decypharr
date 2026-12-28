//go:build linux || (darwin && amd64)

package hanwen

import (
	"context"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/rs/zerolog"

	internalconfig "github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/logger"
	"github.com/sirrobot01/decypharr/internal/task"
	"github.com/sirrobot01/decypharr/pkg/manager"
	"github.com/sirrobot01/decypharr/pkg/manager/managertest"
	mountconfig "github.com/sirrobot01/decypharr/pkg/mount/dfs/config"
	"github.com/sirrobot01/decypharr/pkg/mount/dfs/vfs"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

func TestReaddirLeavesOutDeletedFiles(t *testing.T) {
	t.Parallel()
	mgr, _ := managertest.New(t, nil)
	entry := &storage.Entry{
		Protocol: internalconfig.ProtocolTorrent,
		InfoHash: "test-hash",
		Name:     "test-entry",
		Files: map[string]*storage.File{
			"kept.mkv": {Name: "kept.mkv", Size: 1, InfoHash: "test-hash", AddedOn: time.Unix(1_700_000_000, 0)},
			"gone.mkv": {Name: "gone.mkv", Size: 1, InfoHash: "test-hash", Deleted: true},
		},
	}
	if err := mgr.Storage().AddOrUpdate(entry); err != nil {
		t.Fatal(err)
	}
	fuseConfig := mountconfig.DefaultFuseConfig()
	fuseConfig.CacheDir = t.TempDir()
	root := task.NewRoot(context.WithoutCancel(t.Context()), "test", zerolog.Nop())
	t.Cleanup(func() {
		ctx, cancel := task.Detached(t.Context(), 10*time.Second)
		defer cancel()
		if err := root.Stop(ctx); err != nil {
			t.Error(err)
		}
	})
	vfsManager, err := vfs.NewManager(root.Child("vfs"), mgr, fuseConfig, logger.Discard())
	if err != nil {
		t.Fatal(err)
	}
	d := newDir(vfsManager, "test-entry", "/__all__/test-entry", LevelFile, 0, fuseConfig, zerolog.Nop(), nil)

	stream, errno := d.Readdir(t.Context())
	if errno != 0 {
		t.Fatalf("Readdir errno = %v", errno)
	}
	var names []string
	for stream.HasNext() {
		dirEntry, nextErrno := stream.Next()
		if nextErrno != 0 {
			t.Fatalf("Next errno = %v", nextErrno)
		}
		names = append(names, dirEntry.Name)
	}
	if want := []string{"kept.mkv"}; !slices.Equal(names, want) {
		t.Errorf("Readdir listed %q, want %q", names, want)
	}
	if _, errno = d.lookupChild("gone.mkv"); errno != syscall.ENOENT {
		t.Errorf("lookup of the deleted file = %v, want ENOENT", errno)
	}
	if _, errno = d.lookupChild("kept.mkv"); errno != 0 {
		t.Errorf("lookup of the kept file = %v", errno)
	}
}

func TestListingPublishedAfterAnInvalidationIsNotServed(t *testing.T) {
	t.Parallel()
	root := NewDir(nil, "", LevelRoot, 0, &mountconfig.FuseConfig{}, zerolog.Nop(), nil)
	group, ok := root.newNode(testDirInfo(t)).(*Dir)
	if !ok {
		t.Fatal("expected a directory node")
	}
	for name, invalidate := range map[string]func(){
		"the directory itself": group.Refresh,
		"its mount root":       root.Refresh,
	} {
		group.level = -1
		generation := group.invalidations.Load()
		invalidate()
		group.publishListing(generation, []manager.FileInfo{*testDirInfo(t)})
		if _, errno := group.lookupChild(testDirInfo(t).Name()); errno == 0 {
			t.Errorf("after invalidating %s, a listing read before it was served", name)
		}
	}

	group.publishListing(group.invalidations.Load(), []manager.FileInfo{*testDirInfo(t)})
	if _, errno := group.lookupChild(testDirInfo(t).Name()); errno != 0 {
		t.Errorf("a current listing was not served: %v", errno)
	}
}

func testDirInfo(t *testing.T) *manager.FileInfo {
	t.Helper()
	var managerInstance manager.Manager
	return managerInstance.RootInfo()
}
