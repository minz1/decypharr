package nntp

import (
	"context"
	"testing"
	"time"
)

func waitForQueued(t *testing.T, c *Client, workload Workload) {
	t.Helper()
	poll := time.NewTicker(time.Millisecond)
	defer poll.Stop()
	giveUp := time.After(5 * time.Second)
	for {
		if waiting, _ := c.queueSnapshot(); waiting[workload] == 1 {
			return
		}
		select {
		case <-poll.C:
		case <-giveUp:
			t.Fatalf("no %s request is waiting for a connection", workload)
		}
	}
}

func TestEndingThePaceQueuesAWaitingRequestAsPlayback(t *testing.T) {
	t.Parallel()
	pp := newTestPool(1)
	c := newAcquireTestClient(t, pp)
	pp.slots <- struct{}{}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pace, unpace := context.WithCancel(ctx)
	defer unpace()
	done := make(chan error, 1)
	go func() {
		_, err := c.ExecuteArticle(WithPace(ctx, pace), WorkloadStreamPrefetch, func(*Connection) error { return nil })
		done <- err
	}()
	waitForQueued(t, c, WorkloadStreamPrefetch)
	unpace()
	waitForQueued(t, c, WorkloadStreamDemand)

	conn := newPipeConnection(t, true)
	pp.mu.Lock()
	pp.conns = append(pp.conns, c.acquireConnectionEntry(conn, pp.config, time.Now()))
	pp.mu.Unlock()
	c.releaseSlot(pp)
	if err := <-done; err != nil {
		t.Fatalf("request after its pace ended: %v", err)
	}
	snap := c.admission[WorkloadStreamPrefetch].snapshot()
	if snap.failed != 0 {
		t.Errorf("stream_prefetch failed = %d, want 0 after pace promotion", snap.failed)
	}
	if snap.canceled != 1 {
		t.Errorf("stream_prefetch canceled = %d, want 1 after pace promotion", snap.canceled)
	}
}

func TestCanceledWaiterNeverCountsAsAdmissionFailure(t *testing.T) {
	t.Parallel()
	pp := newTestPool(1)
	c := newAcquireTestClient(t, pp)
	// Do not fill pp.slots; let scanEligible attempt getOrCreateFromPool on an
	// already-canceled context so any dial error must be classified as canceled.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err := c.waitForConnection(ctx, WorkloadStreamPrefetch, []*ProviderPool{pp}, nil)
	if err == nil {
		t.Fatal("waitForConnection succeeded on canceled context")
	}
	snap := c.admission[WorkloadStreamPrefetch].snapshot()
	if snap.failed != 0 {
		t.Errorf("failed = %d, want 0 on canceled context", snap.failed)
	}
	if snap.canceled != 1 {
		t.Errorf("canceled = %d, want 1 on canceled context", snap.canceled)
	}
}
