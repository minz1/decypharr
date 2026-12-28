package manager_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sirrobot01/appendstore"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/kvstore"
	"github.com/sirrobot01/decypharr/pkg/manager/managertest"
)

func TestOrphanStagedNZBsNeedACompleteQueueScan(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		record []byte
		kept   bool
	}{
		{name: "undecodable queue record", record: []byte{0xff, 0xff, 0xff}, kept: true},
		{name: "every record read", kept: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := managertest.Store(t, func(cfg *config.Config) {
				cfg.Usenet.Providers = []config.UsenetProvider{
					{Host: "127.0.0.1", Port: 1, Username: "u", Password: "p", MaxConnections: 1},
				}
			})
			dir := store.Get().Dir()
			if tc.record != nil {
				putQueueRecord(t, filepath.Join(dir, "db"), "bad", tc.record)
			}
			staged := filepath.Join(dir, "usenet", "nzbs", "job.queued")
			if err := os.MkdirAll(filepath.Dir(staged), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(staged, []byte("<nzb/>"), 0o600); err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-2 * time.Hour)
			if err := os.Chtimes(staged, old, old); err != nil {
				t.Fatal(err)
			}

			managertest.NewOn(t, store)

			_, err := os.Stat(staged)
			if kept := err == nil; kept != tc.kept {
				t.Fatalf("staged NZB kept = %t (%v), want %t", kept, err, tc.kept)
			}
		})
	}
}

func putQueueRecord(t *testing.T, dbDir, key string, value []byte) {
	t.Helper()
	if err := os.MkdirAll(dbDir, 0o750); err != nil {
		t.Fatal(err)
	}
	queue, err := kvstore.Open(filepath.Join(dbDir, "queue.db"), appendstore.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err = queue.Put(key, value, nil); err != nil {
		t.Fatal(err)
	}
	if err = queue.Close(); err != nil {
		t.Fatal(err)
	}
}
