package reader

import (
	"context"
	"sync/atomic"
)

type ReadAhead struct {
	pos  atomic.Int64
	end  atomic.Int64
	rate atomic.Int64
}

func (r *ReadAhead) Set(pos, end, rate int64) {
	r.pos.Store(pos)
	r.end.Store(end)
	r.rate.Store(rate)
}

func (r *ReadAhead) End() int64 { return r.end.Load() }

type readAheadKey struct{}

func WithReadAhead(ctx context.Context, r *ReadAhead) context.Context {
	return context.WithValue(ctx, readAheadKey{}, r)
}

func ReadAheadFrom(ctx context.Context) *ReadAhead {
	r, _ := ctx.Value(readAheadKey{}).(*ReadAhead)
	return r
}
