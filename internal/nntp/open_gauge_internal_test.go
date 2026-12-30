package nntp

import (
	"net"
	"sync"
	"testing"
)

// gatedServer accepts one connection and sends its greeting only once greet is
// called, so a test can hold a dial inside its handshake.
type gatedServer struct {
	port     int
	accepted <-chan struct{}
	greet    func()
}

func startGatedGreetingServer(t *testing.T) gatedServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	accepted, release := make(chan struct{}), make(chan struct{})
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		close(accepted)
		<-release
		_, _ = conn.Write([]byte("200 ready\r\n"))
		buf := make([]byte, 64)
		for {
			if _, readErr := conn.Read(buf); readErr != nil {
				return
			}
		}
	}()
	var once sync.Once
	return gatedServer{
		port:     ln.Addr().(*net.TCPAddr).Port,
		accepted: accepted,
		greet:    func() { once.Do(func() { close(release) }) },
	}
}

type poolGauges struct{ open, created, active int }

func gauges(t *testing.T, c *Client) poolGauges {
	t.Helper()
	pool, ok := c.Stats()["pool"].(map[string]any)
	if !ok {
		t.Fatal("pool stats missing")
	}
	open, _ := pool["open"].(int)
	created, _ := pool["total_created"].(uint64)
	active, _ := pool["active"].(int)
	return poolGauges{open: open, created: int(created), active: active}
}

func TestOpenCountsOnlyEstablishedConnections(t *testing.T) {
	t.Parallel()
	srv := startGatedGreetingServer(t)
	t.Cleanup(srv.greet)
	c, _ := startLifecycleClient(t, lifecycleConfig(srv.port))

	type dialed struct {
		conn *Connection
		err  error
	}
	result := make(chan dialed, 1)
	go func() {
		conn, _, err := c.getConnectionFromProvider(t.Context(), WorkloadBackground, c.providers[0])
		result <- dialed{conn, err}
	}()

	<-srv.accepted // the slot is reserved and the dial is parked in the handshake
	if got := gauges(t, c); got != (poolGauges{open: 0, created: 0, active: 1}) {
		t.Fatalf("during the handshake: %+v, want open 0, created 0, active 1", got)
	}

	srv.greet()
	got := <-result
	if got.err != nil {
		t.Fatal(got.err)
	}
	if now := gauges(t, c); now.open != 1 || now.created != 1 {
		t.Fatalf("once established: %+v, want open 1, created 1", now)
	}

	c.release(got.conn)
	_ = got.conn.Close() // a second close must not count again
	if now := gauges(t, c); now != (poolGauges{open: 0, created: 1, active: 0}) {
		t.Fatalf("after close: %+v, want open 0, created 1, active 0", now)
	}
}
