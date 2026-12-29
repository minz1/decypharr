package library

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/sirrobot01/decypharr/pkg/library/link"
)

type rangeLog struct {
	data []byte

	mu     sync.Mutex
	ranges []string
}

func (l *rangeLog) handler(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	l.ranges = append(l.ranges, r.Header.Get("Range"))
	l.mu.Unlock()
	http.ServeContent(w, r, "file", time.Time{}, bytes.NewReader(l.data))
}

func (l *rangeLog) requested() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.ranges)
}

func TestWindowedSessionAsksForGrowingBoundedRanges(t *testing.T) {
	t.Parallel()
	data := testPattern(10_000)
	cdn := &rangeLog{data: data}
	server := httptest.NewServer(http.HandlerFunc(cdn.handler))
	t.Cleanup(server.Close)

	got, err := io.ReadAll(newTestSession(t, windowedTransport(server.Client(), server.URL, 10_000), 10_000))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("ReadAll = %d bytes, %v", len(got), err)
	}
	want := []string{"bytes=0-999", "bytes=1000-2999", "bytes=3000-6999", "bytes=7000-"}
	if ranges := cdn.requested(); !slices.Equal(ranges, want) {
		t.Fatalf("ranges = %v, want %v", ranges, want)
	}
}

func windowedTransport(client *http.Client, url string, size int64) *httpTransport {
	return &httpTransport{
		client: client, size: size, window: 1000,
		getLink: func(context.Context) (Link, error) { return Link{URL: url, BillsRanges: true}, nil },
		refresh: func(context.Context, Link, *link.Error) error { return nil },
	}
}

func TestSessionFailsAtOnceOnALongThrottle(t *testing.T) {
	t.Parallel()
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(server.Close)

	var url atomic.Value
	url.Store(server.URL)
	_, err := io.ReadAll(newTestSession(t, testTransport(server.Client(), &url, nil, nil), 1000))
	if err == nil {
		t.Fatal("ReadAll passed a locked-out link")
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d, want 1", requests.Load())
	}
}

type dataWithEOF struct{ rangeLog *rangeLog }

func (d dataWithEOF) RoundTrip(req *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	d.rangeLog.handler(recorder, req)
	response := recorder.Result()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	response.Body = io.NopCloser(iotest.DataErrReader(bytes.NewReader(body)))
	return response, nil
}

func TestAWindowBoundaryOpensNothingUntilMoreIsRead(t *testing.T) {
	t.Parallel()
	cdn := &rangeLog{data: testPattern(3000)}
	tr := windowedTransport(&http.Client{Transport: dataWithEOF{cdn}}, "http://cdn.test/file", 3000)
	s := newTestSession(t, tr, 3000)

	got := make([]byte, 1000)
	if _, err := io.ReadFull(s, got); err != nil {
		t.Fatal(err)
	}
	if ranges := cdn.requested(); !slices.Equal(ranges, []string{"bytes=0-999"}) {
		t.Fatalf("ranges after the first window = %v, want only the first", ranges)
	}
	rest, err := io.ReadAll(s)
	if err != nil || !bytes.Equal(slices.Concat(got, rest), cdn.data) {
		t.Fatalf("ReadAll = %d bytes, %v", len(rest), err)
	}
}
