package stats

import (
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/pkg/service/servicetest"
)

func TestSnapshotReportsDownloadSpeedAndCap(t *testing.T) {
	t.Parallel()
	svc := servicetest.New(t, func(cfg *config.Config) { cfg.MaxDownloadSpeed = "10MB" })
	c := &Collector{service: svc}
	svc.Bandwidth.Take(6 << 20)

	got := c.collect(t.Context()).ActiveStreams
	for deadline := time.After(3 * time.Second); got.Speed == 0; {
		select {
		case <-deadline:
			t.Fatal("Speed stayed 0 after a download")
		case <-time.After(50 * time.Millisecond):
			got = c.collect(t.Context()).ActiveStreams
		}
	}

	if want := svc.Config.Get().GetMaxDownloadSpeed(); want == 0 || got.MaxSpeed != want {
		t.Fatalf("MaxSpeed = %d, want %d", got.MaxSpeed, want)
	}
}
