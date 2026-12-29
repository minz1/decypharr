package manager

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/pkg/debrid/types"
	"github.com/sirrobot01/decypharr/pkg/repair"
)

func TestACooldownThatEndsDuringARunDoesNotExpireAFreshRefusal(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ending := decliner("ending")
		slow := &healProvider{}
		slow.submit = func(context.Context, *types.Torrent) (*types.Torrent, error) {
			time.Sleep(2 * time.Second)
			return nil, errors.New("slow refused")
		}
		h := newHealHarness(t, slow)
		h.fixer.manager.clients.Store("ending", ending)
		h.fixer.providerOrder = []string{"ending", "remaining"}
		h.fixer.repairs.fail(h.entry.InfoHash, "ending", time.Now().Add(time.Second-reinsertCooldown))

		_, err := h.fixer.FixTorrent(t.Context(), h.entry, false)

		if err == nil || errors.Is(err, repair.ErrRepairDeferred) {
			t.Fatalf("error = %v, want a give-up once both were asked", err)
		}
		if ending.submits.Load() != 1 {
			t.Fatalf("submits to the provider whose cooldown ended = %d, want 1", ending.submits.Load())
		}
		until, cooling := h.fixer.repairs.cooling(h.entry.InfoHash, "remaining", time.Now())
		if !cooling || time.Until(until) != reinsertCooldown {
			t.Fatalf("the fresh refusal cools until %v, %v; want the full cooldown", until, cooling)
		}
	})
}

func TestShortenNeverEndsACooldownAtOrBeforeNow(t *testing.T) {
	t.Parallel()
	var table repairTable
	if err := table.open(t.TempDir()+"/"+cooldownFileName, time.Now(), zerolog.Nop()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = table.close() })
	now := time.Now()
	table.refuse("k", "a", now)

	for _, target := range []time.Time{now.Add(-time.Second), now} {
		table.shorten("k", []string{"a"}, target, now)
		if until, ok := table.cooling("k", "a", now); !ok || !until.Equal(now.Add(reinsertCooldown)) {
			t.Fatalf("shorten to %v left %v, %v; want the refusal untouched", target, until, ok)
		}
	}
}
