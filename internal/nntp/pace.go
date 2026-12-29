package nntp

import (
	"context"

	"github.com/sirrobot01/decypharr/internal/config"
)

type paceKey struct{}

func WithPace(ctx, pace context.Context) context.Context {
	return context.WithValue(ctx, paceKey{}, pace)
}

func paceFrom(ctx context.Context) context.Context {
	pace, _ := ctx.Value(paceKey{}).(context.Context)
	return pace
}

func (c *Client) acquirePaced(
	ctx context.Context,
	workload Workload,
	st *failoverState,
) (*Connection, config.UsenetProvider, error) {
	pace := paceFrom(ctx)
	if pace == nil {
		return c.acquireForFailover(ctx, workload, st)
	}
	if pace.Err() == nil {
		acquireFailed := st.acquireFailed
		conn, provider, err := c.acquireForFailover(pace, workload, st)
		if err == nil || pace.Err() == nil || ctx.Err() != nil {
			return conn, provider, err
		}
		st.acquireFailed = acquireFailed
	}
	return c.acquireForFailover(ctx, WorkloadStreamDemand, st)
}

func paceOf(ctx context.Context, workload Workload) context.Context {
	if pace := paceFrom(ctx); pace != nil {
		return pace
	}
	if workload == WorkloadStreamDemand {
		return nil
	}
	return ctx
}
