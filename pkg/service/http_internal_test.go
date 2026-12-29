package service

import (
	"bufio"
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

func TestAStreamRequestThatIsNeverAnsweredTimesOut(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ours, theirs := net.Pipe()
		defer theirs.Close()
		transport := streamingTransport(&tls.Config{MinVersion: tls.VersionTLS12})
		defer transport.CloseIdleConnections()
		transport.Proxy = nil
		transport.DialContext = func(context.Context, string, string) (net.Conn, error) { return ours, nil }
		go func() { _, _ = http.ReadRequest(bufio.NewReader(theirs)) }()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://debrid.invalid/file", nil)
		if err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		response, err := transport.RoundTrip(request)
		if err == nil {
			_ = response.Body.Close()
			t.Fatal("an unanswered request returned a response")
		}
		if waited := time.Since(started); waited != streamAnswerTimeout {
			t.Fatalf("gave up after %v, want %v", waited, streamAnswerTimeout)
		}
	})
}
