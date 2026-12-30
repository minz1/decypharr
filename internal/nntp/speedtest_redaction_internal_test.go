package nntp

import (
	"bufio"
	"encoding/json"
	"net"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/internal/config"
)

// startRejectingServer greets, then answers every AUTHINFO command with the
// given status line followed by the account name it was sent, the way servers
// echo the rejected user.
func startRejectingServer(t *testing.T, status string) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = conn.Write([]byte("200 ready\r\n"))
				reader := bufio.NewReader(conn)
				for {
					line, readErr := reader.ReadString('\n')
					if readErr != nil {
						return
					}
					if user, found := strings.CutPrefix(strings.TrimSpace(line), "AUTHINFO USER "); found {
						_, _ = conn.Write([]byte(status + " Invalid user " + user + "\r\n"))
					}
				}
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestSpeedTestNeverStoresTheAccountNameFromAnAuthRejection(t *testing.T) {
	t.Parallel()
	const username = "secret-nntp-user"
	for name, row := range map[string]struct{ status, want string }{
		"authentication rejected": {"481", "connection failed: authentication failed"},
		"permission denied":       {"502", "connection failed: permission denied"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			port := startRejectingServer(t, row.status)
			c, _ := startLifecycleClient(t, &config.Config{Usenet: config.Usenet{Providers: []config.UsenetProvider{
				{Host: "127.0.0.1", Port: port, Username: username, Password: "hunter2", MaxConnections: 1},
			}}})

			result := c.SpeedTest(t.Context(), c.providers[0].ID(), "")
			if result.Error != row.want {
				t.Fatalf("SpeedTest error = %q, want %q", result.Error, row.want)
			}
			raw, err := json.Marshal(c.Stats())
			if err != nil {
				t.Fatal(err)
			}
			for _, leaked := range []string{username, "hunter2"} {
				if strings.Contains(result.Error, leaked) || strings.Contains(string(raw), leaked) {
					t.Fatalf("%q leaked through the result %q or Stats() %s", leaked, result.Error, raw)
				}
			}
			if !strings.Contains(string(raw), row.want) {
				t.Fatalf("Stats() lost the speed-test failure %q: %s", row.want, raw)
			}
		})
	}
}

func TestSpeedTestMasksCredentialsInOtherFailures(t *testing.T) {
	t.Parallel()
	provider := config.UsenetProvider{Username: "secret-nntp-user", Password: "hunter2"}
	err := NewConnectionError(&net.OpError{Op: "dial", Err: net.UnknownNetworkError("as secret-nntp-user/hunter2")})
	got := speedTestFailure("connection failed", err, provider)
	if strings.Contains(got, provider.Username) || strings.Contains(got, provider.Password) {
		t.Fatalf("credentials leaked: %q", got)
	}
}
