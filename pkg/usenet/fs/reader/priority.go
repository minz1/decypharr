package reader

import (
	"context"
	"sync"

	"github.com/sirrobot01/decypharr/internal/nntp"
)

type Priority struct {
	idle    nntp.Workload
	mu      sync.Mutex
	waiting bool
	signal  chan struct{}
}

func NewDownloadPriority() *Priority { return newPriority(nntp.WorkloadDownload) }

func NewReadAheadPriority() *Priority { return newPriority(nntp.WorkloadStreamPrefetch) }

func newPriority(idle nntp.Workload) *Priority {
	return &Priority{idle: idle, signal: make(chan struct{})}
}

func (p *Priority) SetWaiting(waiting bool) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.waiting == waiting {
		return
	}
	p.waiting = waiting
	if waiting {
		close(p.signal)
	} else {
		p.signal = make(chan struct{})
	}
}

func (p *Priority) Waiting() bool {
	if p == nil {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.waiting
}

func (p *Priority) raised() <-chan struct{} {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.signal
}

func (p *Priority) workload() nntp.Workload {
	if p.Waiting() {
		return nntp.WorkloadStreamDemand
	}
	return p.idle
}

type priorityKey struct{}

func WithPriority(ctx context.Context, p *Priority) context.Context {
	return context.WithValue(ctx, priorityKey{}, p)
}

func PriorityFrom(ctx context.Context) *Priority {
	p, _ := ctx.Value(priorityKey{}).(*Priority)
	return p
}
