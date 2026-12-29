package bandwidth

import (
	"context"
	"io"
	"net/http"
	"sync"
	"time"
)

const (
	minBurst     = 256 << 10
	burstDivisor = 4
	speedWindow  = 3
)

type second struct {
	unix  int64
	bytes int64
}

type Limiter struct {
	mu      sync.Mutex
	limit   int64
	balance float64
	settled time.Time
	changed chan struct{}
	seconds [speedWindow + 1]second
}

func New(bytesPerSecond int64) *Limiter {
	l := &Limiter{changed: make(chan struct{})}
	l.SetLimit(bytesPerSecond)
	return l
}

func (l *Limiter) SetLimit(bytesPerSecond int64) {
	l.SetLimitFrom(func() int64 { return bytesPerSecond })
}

func (l *Limiter) SetLimitFrom(current func() int64) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	bytesPerSecond := max(current(), 0)
	if l.limit == bytesPerSecond {
		return
	}
	l.limit = bytesPerSecond
	l.balance = burst(bytesPerSecond)
	l.settled = time.Now()
	close(l.changed)
	l.changed = make(chan struct{})
}

func (l *Limiter) Limit() int64 {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.limit
}

func (l *Limiter) Speed() int64 {
	if l == nil {
		return 0
	}
	now := time.Now().Unix()
	l.mu.Lock()
	defer l.mu.Unlock()
	var total int64
	for _, s := range l.seconds {
		if s.unix >= now-speedWindow && s.unix < now {
			total += s.bytes
		}
	}
	return total / speedWindow
}

func (l *Limiter) Take(n int) {
	if l == nil || n <= 0 {
		return
	}
	l.charge(int64(n))
}

func (l *Limiter) Wait(ctx context.Context, n int) error {
	if l == nil || n <= 0 {
		return nil
	}
	delay, changed := l.charge(int64(n))
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-changed:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *Limiter) Body(ctx context.Context, r io.ReadCloser) io.ReadCloser {
	if l == nil {
		return r
	}
	return &body{ReadCloser: r, ctx: ctx, limiter: l}
}

func (l *Limiter) Transport(rt http.RoundTripper) http.RoundTripper {
	return &transport{next: rt, limiter: l}
}

func (l *Limiter) charge(n int64) (time.Duration, <-chan struct{}) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.countLocked(now.Unix(), n)
	if l.limit == 0 {
		return 0, nil
	}
	earned := now.Sub(l.settled).Seconds() * float64(l.limit)
	l.balance = min(l.balance+earned, burst(l.limit)) - float64(n)
	l.settled = now
	if l.balance >= 0 {
		return 0, nil
	}
	return time.Duration(-l.balance / float64(l.limit) * float64(time.Second)), l.changed
}

func (l *Limiter) countLocked(unix, n int64) {
	s := &l.seconds[unix%int64(len(l.seconds))]
	if s.unix != unix {
		*s = second{unix: unix}
	}
	s.bytes += n
}

func burst(limit int64) float64 {
	return float64(max(limit/burstDivisor, minBurst))
}

type body struct {
	io.ReadCloser

	ctx     context.Context
	limiter *Limiter
}

func (b *body) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if waitErr := b.limiter.Wait(b.ctx, n); waitErr != nil && err == nil {
		err = waitErr
	}
	return n, err
}

type transport struct {
	next    http.RoundTripper
	limiter *Limiter
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = t.limiter.Body(req.Context(), resp.Body)
	return resp, nil
}

func (t *transport) CloseIdleConnections() {
	if closer, ok := t.next.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

type limiterKey struct{}

func NewContext(ctx context.Context, l *Limiter) context.Context {
	return context.WithValue(ctx, limiterKey{}, l)
}

func FromContext(ctx context.Context) *Limiter {
	l, _ := ctx.Value(limiterKey{}).(*Limiter)
	return l
}
