package torbox

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/request"
)

type queueState struct {
	creates, withdrawals atomic.Int32
	lookupFails          atomic.Bool
	withdrawFails        atomic.Bool
}

func queuedTorbox(t *testing.T, queuedID string, state *queueState) *Torbox {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/torrents/checkcached":
			_, _ = fmt.Fprint(w, `{"success":true,"data":{"abc":{"size":100}}}`)
		case "/api/torrents/createtorrent":
			if state.creates.Add(1) > 1 {
				_, _ = fmt.Fprint(w, `{"success":true,"data":{"torrent_id":17,"hash":"abc"}}`)
				return
			}
			_, _ = fmt.Fprintf(w, `{"success":true,"data":{%s"hash":"abc"}}`, queuedID)
		case "/api/queued/getqueued":
			if state.lookupFails.Load() {
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_, _ = fmt.Fprint(w, `{"success":true,"data":[{"id":55,"hash":"abc"}]}`)
		case "/api/queued/controlqueued":
			state.withdrawals.Add(1)
			_, _ = fmt.Fprintf(w, `{"success":%t,"detail":"no"}`, !state.withdrawFails.Load())
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return testTorbox(server.URL)
}

func TestAFailedQueueLookupIsNotAnAbsentQueuedAdd(t *testing.T) {
	t.Parallel()
	state := &queueState{}
	state.lookupFails.Store(true)
	provider := queuedTorbox(t, "", state)

	_, err := provider.SubmitMagnet(t.Context(), magnetTorrent())
	if _, ok := errors.AsType[*request.ThrottledError](err); !ok {
		t.Fatalf("SubmitMagnet() error = %v, want the lookup's ThrottledError", err)
	}
	state.lookupFails.Store(false)
	added, err := provider.SubmitMagnet(t.Context(), magnetTorrent())
	if err != nil || added.ID != "17" || state.withdrawals.Load() != 1 {
		t.Fatalf("retry = %v, %v after %d withdrawals, want the queued add withdrawn first",
			added, err, state.withdrawals.Load())
	}
}

func TestAnUnconfirmedWithdrawalStaysPending(t *testing.T) {
	t.Parallel()
	state := &queueState{}
	state.withdrawFails.Store(true)
	provider := queuedTorbox(t, `"queued_id":55,`, state)

	for range 2 {
		_, err := provider.SubmitMagnet(t.Context(), magnetTorrent())
		if !errors.Is(err, customerror.ErrTooManyActiveDownloads) {
			t.Fatalf("SubmitMagnet() error = %v, want the grab held back", err)
		}
	}
	if state.creates.Load() != 1 || state.withdrawals.Load() != 2 {
		t.Fatalf("%d adds and %d withdrawals, want no new add until the queued one is gone",
			state.creates.Load(), state.withdrawals.Load())
	}
	state.withdrawFails.Store(false)
	if added, err := provider.SubmitMagnet(t.Context(), magnetTorrent()); err != nil || added.ID != "17" {
		t.Fatalf("SubmitMagnet() = %v, %v after the withdrawal succeeded", added, err)
	}
}

func TestAFailedPresenceScanPublishesNothing(t *testing.T) {
	t.Parallel()
	for name, broken := range map[string]string{
		"error envelope":   `{"success":false,"error":"DATABASE_ERROR","data":null}`,
		"envelope no data": `{"success":true,"data":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("offset") == "0" {
					_, _ = fmt.Fprint(w, `{"success":true,"data":[{"id":1,"download_present":true}]}`)
					return
				}
				_, _ = fmt.Fprint(w, broken)
			}))
			t.Cleanup(server.Close)
			provider := testTorbox(server.URL)
			err := provider.CheckFile(t.Context(), "", "torbox://2/1")
			if err == nil || errors.Is(err, customerror.ErrHosterUnavailable) {
				t.Fatalf("CheckFile() error = %v, want the scan's error", err)
			}
			if provider.downloadPresent != nil {
				t.Fatalf("published %v from a broken scan", provider.downloadPresent)
			}
		})
	}
}
