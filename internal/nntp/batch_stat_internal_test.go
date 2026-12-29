package nntp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/task"
)

const (
	batchTestIDs   = 40
	batchTestChunk = 10
)

type chunkAnswer func(ctx context.Context, ids []string) ([]StatResult, error)

func foundChunk(_ context.Context, ids []string) ([]StatResult, error) {
	results := make([]StatResult, len(ids))
	for i, id := range ids {
		results[i] = StatResult{MessageID: id, Available: true}
	}
	return results, nil
}

func missingFirstOnceIdle(ctx context.Context, ids []string) ([]StatResult, error) {
	synctest.Wait()
	results, err := foundChunk(ctx, ids)
	results[0] = StatResult{MessageID: ids[0], Error: classifyNNTPError(codeNoSuchArticle, "gone")}
	return results, err
}

func brokenChunk(context.Context, []string) ([]StatResult, error) {
	return nil, NewConnectionError(errors.New("connection reset"))
}

func untilCancelled(ctx context.Context, _ []string) ([]StatResult, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func busyAfterBailout(ctx context.Context, ids []string) ([]StatResult, error) {
	<-ctx.Done()
	results, err := foundChunk(ctx, ids)
	for i := range results {
		results[i] = StatResult{MessageID: ids[i], Error: classifyNNTPError(codeServiceDown, "busy")}
	}
	return results, err
}

func brokenAfterBailout(ctx context.Context, ids []string) ([]StatResult, error) {
	<-ctx.Done()
	return brokenChunk(ctx, ids)
}

func cancelledMidPipeline(ctx context.Context, ids []string) ([]StatResult, error) {
	<-ctx.Done()
	results, err := foundChunk(ctx, ids)
	for i := range results[1:] {
		results[i+1] = StatResult{MessageID: ids[i+1], Error: ctx.Err()}
	}
	return results, err
}

func TestBatchStatSeparatesBailoutFromErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		capacity int
		answers  []chunkAnswer
		want     BatchStatResult
	}{
		{
			name: "in flight chunks are cancelled", capacity: 4,
			answers: []chunkAnswer{missingFirstOnceIdle, untilCancelled, untilCancelled, untilCancelled},
			want:    BatchStatResult{FoundCount: 9, CancelledCount: 30},
		},
		{
			name: "queued chunks are cancelled", capacity: 1,
			answers: []chunkAnswer{missingFirstOnceIdle},
			want:    BatchStatResult{FoundCount: 13, CancelledCount: 26},
		},
		{
			name: "a pipeline cut short by the bailout is cancelled", capacity: 4,
			answers: []chunkAnswer{missingFirstOnceIdle, cancelledMidPipeline, foundChunk, foundChunk},
			want:    BatchStatResult{FoundCount: 30, CancelledCount: 9},
		},
		{
			name: "an answered error merged after the bailout is an error", capacity: 4,
			answers: []chunkAnswer{missingFirstOnceIdle, busyAfterBailout, brokenAfterBailout, untilCancelled},
			want:    BatchStatResult{FoundCount: 9, ErrorCount: 20, CancelledCount: 10},
		},
		{
			name: "an error before the bailout is an error", capacity: 4,
			answers: []chunkAnswer{missingFirstOnceIdle, brokenChunk, untilCancelled, foundChunk},
			want:    BatchStatResult{FoundCount: 19, ErrorCount: 10, CancelledCount: 10},
		},
		{
			name: "errors without a miss are errors", capacity: 4,
			answers: []chunkAnswer{brokenChunk, foundChunk, brokenChunk, foundChunk},
			want:    BatchStatResult{FoundCount: 20, ErrorCount: 20},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				g := task.NewRoot(t.Context(), "test", zerolog.Nop())
				defer stopRepairGroup(t, g)
				ids := make([]string, batchTestIDs)
				for i := range ids {
					ids[i] = fmt.Sprintf("%d@batch", i)
				}
				c := newAcquireTestClient(t, newTestPool(1))
				c.repairPool = newTestRepairPool(
					g,
					tc.capacity,
					func(ctx context.Context, chunk []string) ([]StatResult, error) {
						return tc.answers[slices.Index(ids, chunk[0])/batchTestChunk](ctx, chunk)
					},
				)
				got, err := c.BatchStat(t.Context(), ids)
				if err != nil {
					t.Fatal(err)
				}
				if got.TotalCount != batchTestIDs || got.FoundCount != tc.want.FoundCount ||
					got.ErrorCount != tc.want.ErrorCount || got.CancelledCount != tc.want.CancelledCount {
					t.Fatalf("found %d, errors %d, cancelled %d of %d, want %d, %d, %d of %d", got.FoundCount,
						got.ErrorCount, got.CancelledCount, got.TotalCount, tc.want.FoundCount, tc.want.ErrorCount,
						tc.want.CancelledCount, batchTestIDs)
				}
				if got.AllAvailable() {
					t.Fatal("a batch with unchecked articles was reported as available")
				}
			})
		})
	}
}

func TestBatchStatCountsTheCallersOwnCancelAsErrors(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := task.NewRoot(t.Context(), "test", zerolog.Nop())
		defer stopRepairGroup(t, g)
		c := newAcquireTestClient(t, newTestPool(1))
		c.repairPool = newTestRepairPool(g, 1, untilCancelled)
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			synctest.Wait()
			cancel()
		}()
		got, err := c.BatchStat(ctx, []string{"a@batch", "b@batch"})
		if err != nil {
			t.Fatal(err)
		}
		if got.ErrorCount != 2 || got.CancelledCount != 0 {
			t.Fatalf("errors %d, cancelled %d, want 2 and 0", got.ErrorCount, got.CancelledCount)
		}
	})
}

func TestBatchStatPreservesProviderErrorOverBailoutCancel(t *testing.T) {
	t.Parallel()
	id := "a@batch"
	var state batchStatState
	state.recordErr(classifyNNTPError(codeServiceDown, "busy"))
	state.recordErr(errStatBailout)
	got := summarizeStatResults([]StatResult{{MessageID: id, Error: state.finalError(id)}})
	if got.ErrorCount != 1 || got.CancelledCount != 0 {
		t.Fatalf("errors %d, cancelled %d; want 1 and 0", got.ErrorCount, got.CancelledCount)
	}
}
