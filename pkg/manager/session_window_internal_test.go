package manager

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/puzpuzpuz/xsync/v4"

	"github.com/sirrobot01/decypharr/internal/config"
	debrid "github.com/sirrobot01/decypharr/pkg/debrid/common"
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
	data := testPattern(11_000)
	for name, tc := range map[string]struct {
		base, limit int64
		want        []string
	}{
		"whole file": {want: []string{"bytes=0-999", "bytes=1000-2999", "bytes=3000-6999", "bytes=7000-"}},
		"slice": {
			base: 500, limit: 10_000,
			want: []string{"bytes=500-1499", "bytes=1500-3499", "bytes=3500-7499", "bytes=7500-10499"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			size, stored := tc.limit, data
			if tc.limit == 0 {
				size, stored = 10_000, data[:10_000]
			}
			cdn := &rangeLog{data: stored}
			server := httptest.NewServer(http.HandlerFunc(cdn.handler))
			t.Cleanup(server.Close)

			var url atomic.Value
			url.Store(server.URL)
			tr := testTransport(server.Client(), &url, nil, nil)
			tr.base, tr.limit, tr.size, tr.window = tc.base, tc.limit, size, 1000

			got, err := io.ReadAll(newTestSession(t, tr, size))
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}
			if !bytes.Equal(got, data[tc.base:tc.base+size]) {
				t.Fatalf("read %d bytes that differ from the %d expected", len(got), size)
			}
			if ranges := cdn.requested(); !slices.Equal(ranges, tc.want) {
				t.Fatalf("ranges = %v, want %v", ranges, tc.want)
			}
		})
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

type providerClient struct {
	debrid.Client

	provider string
}

func (c providerClient) Config() config.Debrid { return config.Debrid{Provider: c.provider} }

func TestOnlyTorBoxReadsInWindows(t *testing.T) {
	t.Parallel()
	m := &Manager{clients: xsync.NewMap[string, debrid.Client]()}
	m.clients.Store("tb", providerClient{provider: "torbox"})
	m.clients.Store("rd", providerClient{provider: "realdebrid"})
	for name, want := range map[string]bool{"tb": true, "rd": false, "missing": false} {
		if got := m.billsRequestedRange(name); got != want {
			t.Errorf("billsRequestedRange(%q) = %v, want %v", name, got, want)
		}
	}
	if (&Manager{}).billsRequestedRange("tb") {
		t.Error("a manager without clients windows nothing")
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
	var url atomic.Value
	url.Store("http://cdn.test/file")
	tr := testTransport(&http.Client{Transport: dataWithEOF{cdn}}, &url, nil, nil)
	tr.size, tr.window = 3000, 1000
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
