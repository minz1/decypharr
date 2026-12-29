package parser

import (
	"context"
	"fmt"
	"io"
	"sort"
	"sync/atomic"

	"github.com/sourcegraph/conc/pool"
)

type articleReaderAt struct {
	ctx     context.Context
	source  ArticleSource
	layout  *segmentLayout
	workers int
	audit   *readAudit
}

type readAudit struct{ failed atomic.Bool }

func (a *readAudit) fail() {
	if a != nil {
		a.failed.Store(true)
	}
}

func (r *articleReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("negative archive read offset %d", off)
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off >= r.layout.size {
		return 0, io.EOF
	}
	first, bodies, err := r.load(off, min(off+int64(len(p)), r.layout.size))
	if err != nil {
		r.audit.fail()
		return 0, err
	}
	read := 0
	for i, body := range bodies {
		segment := r.layout.segments[first+i]
		if int64(len(body)) != segment.Bytes {
			r.audit.fail()
			return read, fmt.Errorf(
				"archive segment %s has %d of %d decoded bytes",
				segment.MessageID,
				len(body),
				segment.Bytes,
			)
		}
		start := r.layout.ends[first+i] - segment.Bytes
		read += copy(p[read:], body[off+int64(read)-start:])
	}
	if read != len(p) {
		return read, io.EOF
	}
	return read, nil
}

func (r *articleReaderAt) load(off, end int64) (int, [][]byte, error) {
	ends := r.layout.ends
	first := sort.Search(len(ends), func(i int) bool { return ends[i] > off })
	last := sort.Search(len(ends), func(i int) bool { return ends[i] >= end })

	bodies := make([][]byte, last-first+1)
	group := boundedPool(r.ctx, r.workers)
	for i := range bodies {
		group.Go(func(ctx context.Context) error {
			body, err := fetchSegmentData(ctx, r.source, r.layout.segments[first+i])
			bodies[i] = body
			return err
		})
	}
	return first, bodies, group.Wait()
}

func boundedPool(ctx context.Context, workers int) *pool.ContextPool {
	return pool.New().WithContext(ctx).WithCancelOnError().WithFirstError().WithMaxGoroutines(max(workers, 1))
}
