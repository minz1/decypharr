package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/pkg/service"
	"github.com/sirrobot01/decypharr/pkg/service/servicetest"
)

func seedDebugOutboxServer(t *testing.T, count int) *Server {
	t.Helper()
	cfg := servicetest.Config(t, func(c *config.Config) {
		c.UseAuth = true
		c.Auth = &config.Auth{TokenOnly: true, APIToken: "debug-token"}
	})
	held, err := store.Open(t.Context(), service.DatabasePath(cfg.Get()))
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC().Add(-time.Hour)
	future := time.Now().UTC().Add(24 * time.Hour)
	for i := range count {
		var intent grab.Intent
		if i%2 == 0 {
			intent = grab.ReacquireLibraryFile(
				"sonarr", "usenet", fmt.Sprintf("item-%d", i%3), fmt.Sprintf("file-%d", i),
				fmt.Sprintf("occ-%d", i), "missing",
			)
		} else {
			intent = grab.Intent{
				Kind:        grab.IntentDirCleanup,
				GrabID:      fmt.Sprintf("grab-%d", i),
				DownloadDir: fmt.Sprintf("/downloads/g-%d", i),
				Reason:      "cleanup",
			}
		}
		if _, err = held.EnqueueIntent(t.Context(), store.OutboxIntent{
			Intent:        intent,
			CreatedAt:     base.Add(time.Duration(i) * time.Millisecond),
			NextAttemptAt: future,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err = held.Close(); err != nil {
		t.Fatal(err)
	}
	return testServer(t, servicetest.On(t, cfg))
}

func getDebugOutbox(t *testing.T, srv *Server, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.Header.Set("Authorization", "Bearer debug-token")
	rec := httptest.NewRecorder()
	srv.router.ServeHTTP(rec, req)
	return rec
}

func TestDebugOutboxDefaultLimitAndPagination(t *testing.T) {
	t.Parallel()
	const totalSeeded = 125
	srv := seedDebugOutboxServer(t, totalSeeded)

	// Default request bounds output to defaultOutboxLimit and sets pagination headers.
	rec := getDebugOutbox(t, srv, "/debug/outbox")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var firstPage []outboxView
	if err := json.Unmarshal(rec.Body.Bytes(), &firstPage); err != nil {
		t.Fatal(err)
	}
	if len(firstPage) != defaultOutboxLimit {
		t.Fatalf("default page len = %d, want %d", len(firstPage), defaultOutboxLimit)
	}
	if got := rec.Header().Get("X-Total-Count"); got != strconv.Itoa(totalSeeded) {
		t.Errorf("X-Total-Count = %q, want %d", got, totalSeeded)
	}
	if got := rec.Header().Get("X-Limit"); got != strconv.Itoa(defaultOutboxLimit) {
		t.Errorf("X-Limit = %q, want %d", got, defaultOutboxLimit)
	}
	if got := rec.Header().Get("X-Offset"); got != "0" {
		t.Errorf("X-Offset = %q, want 0", got)
	}

	// Second page with explicit limit and offset returns the remaining items.
	rec = getDebugOutbox(t, srv, "/debug/outbox?limit=50&offset=100")
	if rec.Code != http.StatusOK {
		t.Fatalf("second page status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var secondPage []outboxView
	if err := json.Unmarshal(rec.Body.Bytes(), &secondPage); err != nil {
		t.Fatal(err)
	}
	if len(secondPage) != totalSeeded-defaultOutboxLimit {
		t.Fatalf("second page len = %d, want %d", len(secondPage), totalSeeded-defaultOutboxLimit)
	}
	if got := rec.Header().Get("X-Offset"); got != "100" {
		t.Errorf("X-Offset = %q, want 100", got)
	}

	// Limit above maxOutboxLimit is clamped to maxOutboxLimit.
	rec = getDebugOutbox(t, srv, "/debug/outbox?limit=9999")
	if rec.Code != http.StatusOK {
		t.Fatalf("clamped limit status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("X-Limit"); got != strconv.Itoa(maxOutboxLimit) {
		t.Errorf("clamped X-Limit = %q, want %d", got, maxOutboxLimit)
	}
	var all []outboxView
	if err := json.Unmarshal(rec.Body.Bytes(), &all); err != nil {
		t.Fatal(err)
	}
	if len(all) != totalSeeded {
		t.Errorf("clamped len = %d, want %d", len(all), totalSeeded)
	}
}

func TestDebugOutboxFiltersAndRejectsInvalidParams(t *testing.T) {
	t.Parallel()
	srv := seedDebugOutboxServer(t, 10)

	// Filter by kind and state.
	rec := getDebugOutbox(t, srv, "/debug/outbox?kind=dir_cleanup&state=pending&limit=2")
	if rec.Code != http.StatusOK {
		t.Fatalf("filtered status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var views []outboxView
	if err := json.Unmarshal(rec.Body.Bytes(), &views); err != nil {
		t.Fatal(err)
	}
	if len(views) != 2 {
		t.Fatalf("filtered len = %d, want 2", len(views))
	}
	for _, view := range views {
		if view.Kind != grab.IntentDirCleanup || view.State != store.IntentPending {
			t.Errorf("unexpected view = %+v", view)
		}
	}
	if got := rec.Header().Get("X-Total-Count"); got != "5" {
		t.Errorf("filtered X-Total-Count = %q, want 5", got)
	}

	// Filtered second page with offset preserves consistent X-Total-Count and paged slice.
	rec = getDebugOutbox(t, srv, "/debug/outbox?kind=dir_cleanup&limit=2&offset=4")
	if rec.Code != http.StatusOK {
		t.Fatalf("filtered offset status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var lastPage []outboxView
	if err := json.Unmarshal(rec.Body.Bytes(), &lastPage); err != nil {
		t.Fatal(err)
	}
	if len(lastPage) != 1 || lastPage[0].Kind != grab.IntentDirCleanup {
		t.Fatalf("filtered offset page = %+v, want 1 dir_cleanup item", lastPage)
	}
	if got := rec.Header().Get("X-Total-Count"); got != "5" {
		t.Errorf("filtered offset X-Total-Count = %q, want 5", got)
	}
	if got := rec.Header().Get("X-Offset"); got != "4" {
		t.Errorf("filtered offset X-Offset = %q, want 4", got)
	}

	// Reject invalid limit and offset query parameters.
	for _, target := range []string{
		"/debug/outbox?limit=0",
		"/debug/outbox?limit=-5",
		"/debug/outbox?limit=abc",
		"/debug/outbox?offset=-1",
		"/debug/outbox?offset=xyz",
	} {
		bad := getDebugOutbox(t, srv, target)
		if bad.Code != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400", target, bad.Code)
		}
	}
}
