package nntp

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
)

const (
	passwordWanted = "381 password required"
	loginAccepted  = "281 welcome"
	ready          = "200 ready"
)

func scriptedPort(t *testing.T, greeting string, replies ...string) int {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go answerInOrder(conn, append([]string{greeting}, replies...))
		}
	}()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatal("listener is not TCP")
	}
	return addr.Port
}

func answerInOrder(conn net.Conn, lines []string) {
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	for _, line := range lines {
		if _, err := conn.Write([]byte(line + "\r\n")); err != nil {
			return
		}
		if _, err := reader.ReadString('\n'); err != nil {
			return
		}
	}
	_, _ = io.Copy(io.Discard, reader)
}

func clientOf(t *testing.T, providers ...config.UsenetProvider) *Client {
	t.Helper()
	client, err := NewClient(
		newTestGroup(t), &config.Config{Usenet: config.Usenet{Providers: providers}}, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func statOnce(t *testing.T, client *Client) error {
	t.Helper()
	_, _, _, err := client.Stat(t.Context(), WorkloadDownload, "a@example")
	return err
}

func TestAConnectionLimitIsTransientAndADenialIsNot(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		greeting string
		replies  []string
		want     ErrorType
	}{
		"greeting 502 permission denied":     {greeting: "502 Permission denied", want: ErrorTypePermissionDenied},
		"greeting 502 access denied":         {greeting: "502 access denied", want: ErrorTypePermissionDenied},
		"greeting 502 without a reason":      {greeting: "502", want: ErrorTypePermissionDenied},
		"greeting 502 too many connections":  {greeting: "502 Too many connections", want: ErrorTypeServerBusy},
		"greeting 502 connection limit":      {greeting: "502 connection limit reached", want: ErrorTypeServerBusy},
		"greeting 502 max connections":       {greeting: "502 max connections for account", want: ErrorTypeServerBusy},
		"greeting 502 rate limit":            {greeting: "502 Rate limit, slow down", want: ErrorTypeServerBusy},
		"greeting 481":                       {greeting: "481 no such account", want: ErrorTypeAuthentication},
		"greeting 400":                       {greeting: "400 try later", want: ErrorTypeServerBusy},
		"greeting 503":                       {greeting: "503 maintenance", want: ErrorTypeServerBusy},
		"greeting unknown":                   {greeting: "hello", want: ErrorTypeConnection},
		"user 502 too many connections":      {ready, []string{"502 too many connections"}, ErrorTypeServerBusy},
		"user 502 permission denied":         {ready, []string{"502 Permission denied"}, ErrorTypePermissionDenied},
		"user 482":                           {ready, []string{"482 out of sequence"}, ErrorTypeAuthentication},
		"password 502 too many connections":  {ready, []string{passwordWanted, "502 Too many connections"}, ErrorTypeServerBusy},
		"password 502 account access denied": {ready, []string{passwordWanted, "502 Account denied"}, ErrorTypePermissionDenied},
		"password 481":                       {ready, []string{passwordWanted, "481 rejected"}, ErrorTypeAuthentication},
		"password 482":                       {ready, []string{passwordWanted, "482 rejected"}, ErrorTypeAuthentication},
		"stat 502 connection limit":          {ready, []string{passwordWanted, loginAccepted, "502 connection limit exceeded"}, ErrorTypeServerBusy},
		"stat 502 permission denied":         {ready, []string{passwordWanted, loginAccepted, "502 Permission denied"}, ErrorTypePermissionDenied},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := statOnce(t, clientOf(t, config.UsenetProvider{
				Host: "127.0.0.1", Port: scriptedPort(t, tc.greeting, tc.replies...),
				Username: "u", Password: "p", MaxConnections: 1,
			}))
			if !errors.Is(err, &Error{Type: tc.want}) {
				t.Fatalf("got %v, want a %s failure", err, tc.want)
			}
			transient := tc.want == ErrorTypeServerBusy || tc.want == ErrorTypeConnection
			if IsTransientError(err) != transient {
				t.Fatalf("transient = %v for %v, want %v", !transient, err, transient)
			}
		})
	}
}

func TestADenialHidesNoFailedDialOfAnotherProvider(t *testing.T) {
	t.Parallel()
	const denied = "502 Permission denied"
	for name, tc := range map[string]struct {
		first func(t *testing.T) int
		want  bool
	}{
		"dial refused": {deadPort, true},
		"greeted busy": {func(t *testing.T) int { return scriptedPort(t, "400 try later") }, true},
		"greeted with a denial": {
			func(t *testing.T) int { return scriptedPort(t, denied) }, false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := clientOf(t,
				config.UsenetProvider{Host: "127.0.0.1", Port: tc.first(t), MaxConnections: 1, Priority: 1},
				config.UsenetProvider{
					Host: "localhost", Port: scriptedPort(t, ready, denied, denied),
					MaxConnections: 1, Priority: 2,
				},
			)
			for _, when := range []string{"on the failed dial", "while the provider cools down"} {
				err := statOnce(t, client)
				if !errors.Is(err, &Error{Type: ErrorTypePermissionDenied}) {
					t.Fatalf("%s: error %v lost the denial", when, err)
				}
				if IsTransientError(err) != tc.want {
					t.Fatalf("%s: transient = %v for %v, want %v", when, !tc.want, err, tc.want)
				}
			}
		})
	}
}

type pipeConn struct {
	net.Conn

	onRead func(call int)
	reads  int
}

func (c *pipeConn) Read(p []byte) (int, error) {
	c.reads++
	if c.onRead != nil {
		c.onRead(c.reads)
	}
	n, err := c.Conn.Read(p)
	if errors.Is(err, io.ErrClosedPipe) {
		err = net.ErrClosed
	}
	return n, err
}

func TestACancelledPipelineKeepsTheAnswersItGot(t *testing.T) {
	t.Parallel()
	clientSide, serverSide := net.Pipe()
	t.Cleanup(func() { _ = serverSide.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	clientReadTwo := make(chan struct{})
	pc := &pipeConn{
		Conn: clientSide,
		onRead: func(call int) {
			if call == 2 {
				close(clientReadTwo)
			}
		},
	}
	conn := &Connection{
		conn:   pc,
		reader: bufio.NewReader(pc),
		writer: bufio.NewWriter(clientSide),
	}
	pp := newTestPool(1)
	poolEntry(pp, conn, 0)
	client := newAcquireTestClient(t, pp)
	ids := []string{"a@example", "b@example", "c@example", "d@example"}
	served := make(chan error, 1)
	go func() {
		err := readStatCommands(bufio.NewReader(serverSide), len(ids))
		if err == nil {
			_, err = io.WriteString(serverSide, "223 0 <a@example>\r\n503 busy\r\n")
		}
		if err == nil {
			<-clientReadTwo
			cancel()
		}
		served <- err
	}()

	results, err := client.batchStatOnProvider(ctx, pp.config, ids)

	if serveErr := <-served; serveErr != nil {
		t.Fatal(serveErr)
	}
	if !errors.Is(err, context.Canceled) || len(results) != len(ids) {
		t.Fatalf("got %d results with %v, want %d with a cancellation", len(results), err, len(ids))
	}
	if !results[0].Available || !errors.Is(results[1].Error, &Error{Type: ErrorTypeServerBusy}) {
		t.Fatalf("the answers received before the cancel were lost: %+v", results[:2])
	}
	for _, unread := range results[2:] {
		if !errors.Is(unread.Error, context.Canceled) {
			t.Fatalf("unread result %+v, want a cancellation", unread)
		}
	}
}
