package nntp

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
)

func newAcquireTestClient(t *testing.T, pp *ProviderPool) *Client {
	return newTestClient(t, &Client{
		pools:          map[string]*ProviderPool{pp.config.ID(): pp},
		orderedPools:   []*ProviderPool{pp},
		providers:      []config.UsenetProvider{pp.config},
		logger:         zerolog.Nop(),
		idleTimeout:    5 * time.Minute,
		staleThreshold: 60 * time.Second,
		pingInterval:   30 * time.Second,
	})
}

func newTieredAcquireTestClient(t *testing.T, primary, backup *ProviderPool, spillover time.Duration) *Client {
	return newTestClient(t, &Client{
		pools: map[string]*ProviderPool{
			primary.config.ID(): primary,
			backup.config.ID():  backup,
		},
		orderedPools:     []*ProviderPool{primary, backup},
		providers:        []config.UsenetProvider{primary.config, backup.config},
		logger:           zerolog.Nop(),
		idleTimeout:      5 * time.Minute,
		staleThreshold:   60 * time.Second,
		pingInterval:     30 * time.Second,
		streamBackupWait: spillover,
	})
}

// TestWaitForConnectionUnblocksOnRelease: with the pool saturated, an
// acquirer parks; releasing a slot (returning a healthy pooled connection)
// wakes exactly that acquirer, with no goroutine fan-out.
func TestWaitForConnectionUnblocksOnRelease(t *testing.T) {
	t.Parallel()
	pp := newTestPool(1)
	c := newAcquireTestClient(t, pp)

	// Saturate the pool: the one slot is taken by a fictitious user.
	pp.slots <- struct{}{}

	conn := newPipeConnection(t, true)

	type result struct {
		conn *Connection
		err  error
	}
	resCh := make(chan result, 1)
	go func() {
		got, _, err := c.getAnyAvailableConnection(context.Background(), WorkloadStreamDemand)
		resCh <- result{got, err}
	}()

	// The acquirer must be blocked while the pool is saturated.
	select {
	case r := <-resCh:
		t.Fatalf("acquisition returned while pool was saturated: %+v", r)
	case <-time.After(100 * time.Millisecond):
	}

	// The fictitious user returns a healthy connection to the pool.
	pp.mu.Lock()
	pp.conns = append(pp.conns, c.acquireConnectionEntry(conn, pp.config, time.Now()))
	pp.mu.Unlock()
	c.releaseSlot(pp)

	select {
	case r := <-resCh:
		if r.err != nil {
			t.Fatalf("acquisition failed after release: %v", r.err)
		}
		if r.conn != conn {
			t.Fatal("expected the pooled connection to be handed out")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("acquirer never woke after slot release")
	}
}

// TestWaitForConnectionCtxCancelUnblocks: a parked acquirer honors context
// cancellation promptly.
func TestWaitForConnectionCtxCancelUnblocks(t *testing.T) {
	t.Parallel()
	pp := newTestPool(1)
	c := newAcquireTestClient(t, pp)
	pp.slots <- struct{}{} // saturate

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, _, err := c.getAnyAvailableConnection(ctx, WorkloadStreamDemand)
		errCh <- err
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("acquirer did not honor cancellation")
	}
}

func TestStreamDemandSpillsToBackupAfterConfiguredWait(t *testing.T) {
	t.Parallel()
	primary := newTestPool(1)
	primary.config.Host = "primary"
	primary.slots <- struct{}{}
	backup := newTestPool(1)
	backup.config.Host = "backup"
	backup.config.Backup = true
	backupConn := newPipeConnection(t, true)
	poolEntry(backup, backupConn, 0)
	const spillover = 20 * time.Millisecond
	c := newTieredAcquireTestClient(t, primary, backup, spillover)

	started := time.Now()
	conn, provider, err := c.getAnyAvailableConnection(t.Context(), WorkloadStreamDemand)
	if err != nil {
		t.Fatal(err)
	}
	if provider != backup.config || conn != backupConn {
		t.Fatalf("got provider %q, want backup %q", provider.Host, backup.config.Host)
	}
	if elapsed := time.Since(started); elapsed < spillover {
		t.Fatalf("spilled to backup after %v, before configured wait %v", elapsed, spillover)
	}
	if got := c.streamBackupSpillovers.Load(); got != 1 {
		t.Fatalf("spillovers = %d, want 1", got)
	}
	c.put(conn, provider)
	c.releaseSlot(primary)
}

func TestOnlyStreamDemandCanSpillToBackup(t *testing.T) {
	t.Parallel()
	for _, workload := range []Workload{WorkloadStreamPrefetch, WorkloadDownload, WorkloadBackground} {
		t.Run(workload.String(), func(t *testing.T) {
			t.Parallel()
			primary := newTestPool(1)
			primary.config.Host = "primary"
			primary.slots <- struct{}{}
			backup := newTestPool(1)
			backup.config.Host = "backup"
			backup.config.Backup = true
			poolEntry(backup, newPipeConnection(t, true), 0)
			c := newTieredAcquireTestClient(t, primary, backup, time.Millisecond)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer cancel()

			_, _, err := c.getAnyAvailableConnection(ctx, workload)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("error = %v, want context deadline", err)
			}
			if got := c.streamBackupSpillovers.Load(); got != 0 {
				t.Fatalf("spillovers = %d, want 0", got)
			}
			if !backup.hasIdle() {
				t.Fatal("backup connection was consumed")
			}
			c.releaseSlot(primary)
		})
	}
}

// TestBodyJanitorClosesStalledConn: an armed body copy that stops
// progressing gets its connection closed; a disarmed connection is left
// alone.
func TestBodyJanitorClosesStalledConn(t *testing.T) {
	t.Parallel()
	stalledConn := newPipeConnection(t, true)
	idleConn := newPipeConnection(t, true)

	janitor := newBodyJanitor(newTestGroup(t))
	janitor.add(stalledConn)
	janitor.add(idleConn)
	defer janitor.remove(stalledConn)
	defer janitor.remove(idleConn)

	// Armed with a tiny idle deadline and stale progress.
	stalledConn.idleNS.Store(int64(time.Millisecond))
	stalledConn.lastProgressNS.Store(stalledConn.clock.now() - int64(time.Second))
	// Disarmed (no body copy in flight) — must be left alone regardless of
	// how old its progress mark is.
	idleConn.idleNS.Store(0)
	idleConn.lastProgressNS.Store(idleConn.clock.now() - int64(time.Hour))

	janitor.sweep()

	// The stalled connection's socket must be closed (a read fails
	// immediately instead of blocking).
	if _, err := stalledConn.conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("stalled connection was not closed by the janitor")
	}
	// The disarmed connection's socket must still be open: a read blocks
	// (nothing to deliver) rather than failing.
	readErr := make(chan error, 1)
	go func() {
		_, err := idleConn.conn.Read(make([]byte, 1))
		readErr <- err
	}()
	select {
	case err := <-readErr:
		t.Fatalf("disarmed connection was closed by the janitor: %v", err)
	case <-time.After(100 * time.Millisecond):
		// still open and blocked — correct; Cleanup closes it.
	}
}

// TestStreamDemandKeepsAPrimaryConnectionThatArrivesAfterTheWait: the primary
// dial completes after streamBackupWait has already elapsed. The connection was
// acquired, so it is returned; spilling over to the backup would orphan it and
// its pool slot.
func TestStreamDemandKeepsAPrimaryConnectionThatArrivesAfterTheWait(t *testing.T) {
	t.Parallel()
	srv := startGreetingServer(t, "200 ready\r\n")
	synctest.Test(t, func(t *testing.T) {
		const spillover = 20 * time.Millisecond
		primary := newTestPool(1)
		primary.config.Host, primary.config.Port = "127.0.0.1", srv.port
		primary.slots <- struct{}{}
		backup := newTestPool(1)
		backup.config.Host = "backup"
		backup.config.Backup = true
		poolEntry(backup, newPipeConnection(t, true), 0)
		c := newTieredAcquireTestClient(t, primary, backup, spillover)

		dialed, proceed := make(chan struct{}), make(chan struct{})
		c.afterDialStoreHook = func() {
			close(dialed)
			<-proceed
		}

		type acquired struct {
			conn     *Connection
			provider config.UsenetProvider
			err      error
		}
		result := make(chan acquired, 1)
		go func() {
			conn, provider, err := c.getAnyAvailableConnection(t.Context(), WorkloadStreamDemand)
			result <- acquired{conn, provider, err}
		}()
		synctest.Wait() // the acquirer is parked on the saturated primary tier
		c.releaseSlot(primary)
		<-dialed // the primary dial has a connection but has not returned it
		<-time.After(2 * spillover)
		synctest.Wait() // the wait budget has expired
		close(proceed)

		got := <-result
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.provider != primary.config {
			t.Fatalf("got provider %q, want the primary that acquired it", got.provider.Host)
		}
		if spills := c.streamBackupSpillovers.Load(); spills != 0 {
			t.Fatalf("spillovers = %d, want 0", spills)
		}
		if !backup.hasIdle() {
			t.Fatal("the backup connection was consumed")
		}
		if n := activeCount(primary); n != 1 {
			t.Fatalf("%d primary connections checked out, want the one returned", n)
		}
		c.put(got.conn, got.provider)
		if n := len(primary.slots); n != 0 {
			t.Fatalf("%d primary slots still held after the release", n)
		}
	})
}
