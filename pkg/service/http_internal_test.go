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

// The speed test is not bound by the FUSE read deadline: it keeps its original
// 20s handshake and 30s answer timeouts, while streaming stays at 10s and 15s.
func TestTheSpeedTestKeepsItsOwnTransportTimeouts(t *testing.T) {
	t.Parallel()
	client := speedTestDownloadClient(nil, nil, "")
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("speed test transport is a %T, want *http.Transport", client.Transport)
	}
	if got, want := transport.TLSHandshakeTimeout, 20*time.Second; got != want {
		t.Errorf("speed test TLS handshake timeout = %s, want %s", got, want)
	}
	if got, want := transport.ResponseHeaderTimeout, 30*time.Second; got != want {
		t.Errorf("speed test answer timeout = %s, want %s", got, want)
	}

	streaming := streamingTransport(&tls.Config{MinVersion: tls.VersionTLS12})
	defer streaming.CloseIdleConnections()
	if got, want := streaming.TLSHandshakeTimeout, 10*time.Second; got != want {
		t.Errorf("streaming TLS handshake timeout = %s, want %s", got, want)
	}
	if got, want := streaming.ResponseHeaderTimeout, 15*time.Second; got != want {
		t.Errorf("streaming answer timeout = %s, want %s", got, want)
	}
}
