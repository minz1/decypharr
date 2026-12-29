package replay_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"
)

const readHeaderTimeout = time.Minute

var errRefused = errors.New("connection refused")

// pipeAddr names an in-memory listener.
type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }

func (a pipeAddr) String() string { return string(a) }

// pipeListener hands out the server ends of [net.Pipe] connections. Every wait in it is on a channel, so a
// testing/synctest bubble sees an idle server as durably blocked and can move its clock.
type pipeListener struct {
	addr    pipeAddr
	conns   chan net.Conn
	done    chan struct{}
	closing sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.closing.Do(func() { close(l.done) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return l.addr }

// network is a set of real net/http servers reached over in-memory pipes instead of sockets: the clients under
// test run their real transports, and the fake servers their real handlers, with no port and no wall clock.
type network struct {
	mu    sync.Mutex
	hosts map[string]*pipeListener
	halts []func()
}

func newNetwork() *network { return &network{hosts: map[string]*pipeListener{}} }

func (n *network) serve(host string, handler http.Handler) {
	listener := &pipeListener{addr: pipeAddr(host), conns: make(chan net.Conn), done: make(chan struct{})}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: readHeaderTimeout}
	server.SetKeepAlivesEnabled(false)
	var serving sync.WaitGroup
	serving.Go(func() { _ = server.Serve(listener) })
	n.mu.Lock()
	defer n.mu.Unlock()
	n.hosts[host] = listener
	n.halts = append(n.halts, func() {
		_ = server.Close()
		serving.Wait()
	})
}

func (n *network) close() {
	n.mu.Lock()
	halts := n.halts
	n.halts = nil
	n.mu.Unlock()
	for _, halt := range halts {
		halt()
	}
}

func (n *network) dial(ctx context.Context, _, address string) (net.Conn, error) {
	n.mu.Lock()
	listener := n.hosts[address]
	n.mu.Unlock()
	if listener == nil {
		return nil, errRefused
	}
	client, server := net.Pipe()
	select {
	case listener.conns <- server:
		return client, nil
	case <-listener.done:
	case <-ctx.Done():
	}
	_, _ = client.Close(), server.Close()
	return nil, errRefused
}

func (n *network) client() *http.Client {
	return &http.Client{Transport: &http.Transport{DialContext: n.dial, DisableKeepAlives: true}}
}
