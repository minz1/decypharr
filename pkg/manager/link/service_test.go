package link_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/puzpuzpuz/xsync/v4"
	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/customerror"

	debrid "github.com/sirrobot01/decypharr/pkg/debrid/common"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
	"github.com/sirrobot01/decypharr/pkg/manager/link"
	"github.com/sirrobot01/decypharr/pkg/repair"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

// linkClient serves a download link for any file that carries a locator.
type linkClient struct {
	debrid.Client

	url string
}

func (c *linkClient) GetDownloadLink(_ context.Context, _ string, file *types.File) (types.DownloadLink, error) {
	return types.DownloadLink{
		Debrid:       "fake",
		Filename:     file.Name,
		Link:         file.Link,
		ID:           file.ID,
		DownloadLink: c.url + "/" + file.ID,
	}, nil
}

func testEntry(withLocators bool) *storage.Entry {
	entry := &storage.Entry{
		InfoHash:       "hash",
		Name:           "Entry",
		ActiveProvider: "fake",
		Files:          map[string]*storage.File{},
		Providers: map[string]*storage.ProviderEntry{
			"fake": {Provider: "fake", ID: "torrent", Files: map[string]*storage.ProviderFile{}},
		},
	}
	for _, name := range []string{"a.mkv", "b.mkv"} {
		entry.Files[name] = &storage.File{Name: name, Size: 1}
		file := &storage.ProviderFile{}
		if withLocators {
			file.ID = "id-" + name
		}
		entry.Providers["fake"].Files[name] = file
	}
	return entry
}

// A placement refresh resolves the link from the refreshed entry and leaves
// the caller's entry untouched: streams share that pointer and read it
// concurrently.
func TestRefreshDoesNotOverwriteSharedEntry(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	clients := xsync.NewMap[string, debrid.Client]()
	clients.Store("fake", &linkClient{url: server.URL})
	refresher := func(context.Context, string) (*storage.Entry, error) { return testEntry(true), nil }
	service := link.New(clients, refresher, nil, nil, server.Client(), 0, nil, zerolog.Nop())

	shared := testEntry(false)
	var wg sync.WaitGroup
	for _, name := range []string{"a.mkv", "b.mkv"} {
		wg.Go(func() {
			dl, err := service.GetLink(t.Context(), shared, name)
			if err != nil {
				t.Errorf("GetLink(%s): %v", name, err)
				return
			}
			if dl.ID != "id-"+name {
				t.Errorf("GetLink(%s) used locator %q, want the refreshed one", name, dl.ID)
			}
		})
		wg.Go(func() {
			_ = shared.Name
			_ = shared.Providers["fake"].Files[name].ID
		})
	}
	wg.Wait()

	for name, file := range shared.Providers["fake"].Files {
		if file.ID != "" {
			t.Fatalf("shared entry file %s was overwritten with locator %q", name, file.ID)
		}
	}
}

// headServer answers HEAD on every link with first, then 200 OK, and
// counts the requests.
func headServer(t *testing.T, first int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(first)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	return server, &calls
}

func (c *linkClient) DeleteLink(context.Context, types.DownloadLink) error { return nil }

func newHeadService(server *httptest.Server) *link.Service {
	clients := xsync.NewMap[string, debrid.Client]()
	clients.Store("fake", &linkClient{url: server.URL})
	return link.New(clients, nil, nil, nil, server.Client(), 0, nil, zerolog.Nop())
}

// A bare 400 or 404 on the validation HEAD comes from the CDN: the link
// rotated or isn't served yet (TorBox answers 400 right after an instant
// "downloaded"). As on the streaming path, fetch the link again instead of
// failing the file for good.
func TestGetLinkRefetchesOnCDNReject(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusBadRequest, http.StatusNotFound} {
		server, _ := headServer(t, status)
		service := newHeadService(server)
		if _, err := service.GetLink(t.Context(), testEntry(true), "a.mkv"); err != nil {
			t.Errorf("GetLink after a CDN %d: %v", status, err)
		}
	}
}

// A failed validation is remembered only briefly: repeat reads inside the
// window don't hit the CDN again, and after it the link is checked afresh,
// so one bad HEAD cannot fail the file until a restart.
func TestGetLinkRechecksFailureAfterTTL(t *testing.T) {
	t.Parallel()
	server, heads := headServer(t, http.StatusMethodNotAllowed)
	service := newHeadService(server)
	entry := testEntry(true)

	if _, err := service.GetLink(t.Context(), entry, "a.mkv"); err == nil {
		t.Fatal("first GetLink passed a 405 HEAD")
	}
	if _, err := service.GetLink(t.Context(), entry, "a.mkv"); err == nil || heads.Load() != 1 {
		t.Fatalf("repeat inside the window: err=%v, HEADs=%d, want the cached failure and 1 HEAD", err, heads.Load())
	}
	link.SetFailureTTL(service, 0)
	if _, err := service.GetLink(t.Context(), entry, "a.mkv"); err != nil {
		t.Fatalf("GetLink after the window still fails though the link recovered: %v", err)
	}
}

// A CDN that keeps rejecting a link costs one refetch, not one per read:
// the replacement is checked once and its failure reused like any other.
func TestGetLinkRemembersARejectedReplacement(t *testing.T) {
	t.Parallel()
	var heads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		heads.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)
	service := newHeadService(server)
	entry := testEntry(true)

	for range 3 {
		if _, err := service.GetLink(t.Context(), entry, "a.mkv"); err == nil {
			t.Fatal("GetLink passed a link the CDN rejects")
		}
	}
	if got := heads.Load(); got != 2 {
		t.Fatalf("HEADs = %d, want 2 (original + replacement, then the cached failure)", got)
	}
}

// failingClient answers every link request with err, or an empty link.
type failingClient struct {
	debrid.Client

	err error
}

func (c *failingClient) GetDownloadLink(context.Context, string, *types.File) (types.DownloadLink, error) {
	return types.DownloadLink{}, c.err
}

// A read of an entry marked bad fails for good, so streams don't retry it.
func TestGetLinkOnBadEntryIsPermanent(t *testing.T) {
	t.Parallel()
	for name, clientErr := range map[string]error{
		"hoster unavailable": customerror.ErrHosterUnavailable,
		"empty link":         nil,
	} {
		clients := xsync.NewMap[string, debrid.Client]()
		clients.Store("fake", &failingClient{err: clientErr})
		service := link.New(clients, nil, nil, nil, http.DefaultClient, 0, nil, zerolog.Nop())
		entry := testEntry(true)
		entry.Bad = true

		_, err := service.GetLink(t.Context(), entry, "a.mkv")
		if linkErr := link.GetLinkError(err); linkErr == nil || !linkErr.IsPermanent() {
			t.Errorf("%s: GetLink on a bad entry = %v, want a permanent link error", name, err)
		}
	}
}

// emptyLinkClient answers every link request with an empty link.
type emptyLinkClient struct {
	debrid.Client
}

func (emptyLinkClient) GetDownloadLink(context.Context, string, *types.File) (types.DownloadLink, error) {
	return types.DownloadLink{}, nil
}

// A bad entry whose provider serves the file again reads normally: nothing else may clear Bad.
func TestGetLinkOfBadEntryReadsOnceProviderRecovers(t *testing.T) {
	t.Parallel()
	server, _ := headServer(t, http.StatusOK)
	entry := testEntry(true)
	entry.Bad = true

	if _, err := newHeadService(server).GetLink(t.Context(), entry, "a.mkv"); err != nil {
		t.Fatalf("GetLink on a recovered bad entry = %v, want a link", err)
	}
}

func TestADeferredReinsertIsRetryableAndGivesNothingUp(t *testing.T) {
	t.Parallel()
	for name, clientErr := range map[string]error{
		"hoster unavailable": customerror.ErrHosterUnavailable,
		"empty link":         nil,
	} {
		clients := xsync.NewMap[string, debrid.Client]()
		clients.Store("fake", &failingClient{err: clientErr})
		reinserts := 0
		deferred := func(context.Context, *storage.Entry) (*storage.Entry, error) {
			reinserts++
			return nil, &repair.DeferredError{
				Until:   time.Now().Add(time.Hour),
				Refusal: customerror.ErrHosterUnavailable,
			}
		}
		giveUp := func(*storage.Entry) { t.Errorf("%s: a deferred repair gave up", name) }
		service := link.New(clients, nil, deferred, giveUp, http.DefaultClient, 0, nil, zerolog.Nop())

		_, err := service.GetLink(t.Context(), testEntry(true), "a.mkv")

		linkErr := link.GetLinkError(err)
		if linkErr == nil || !linkErr.ShouldRetry() || !errors.Is(err, repair.ErrRepairDeferred) {
			t.Errorf("%s: GetLink = %v, want a retryable deferred repair", name, err)
		}
		if reinserts != 1 {
			t.Errorf("%s: re-insertions = %d, want 1", name, reinserts)
		}
	}
}

// Running out of re-insertion attempts hands the entry to the give-up callback once.
func TestGivingUpOnEmptyLinksCallsGiveUp(t *testing.T) {
	t.Parallel()
	clients := xsync.NewMap[string, debrid.Client]()
	clients.Store("fake", emptyLinkClient{})
	repaired := func(_ context.Context, entry *storage.Entry) (*storage.Entry, error) { return entry, nil }
	var gaveUp []*storage.Entry
	giveUp := func(entry *storage.Entry) { gaveUp = append(gaveUp, entry) }
	service := link.New(clients, nil, repaired, giveUp, http.DefaultClient, 0, nil, zerolog.Nop())
	entry := testEntry(true)

	if _, err := service.GetLink(t.Context(), entry, "a.mkv"); err == nil {
		t.Fatal("GetLink with only empty links succeeded")
	}
	if len(gaveUp) != 1 || gaveUp[0] != entry {
		t.Fatalf("give-up calls = %d, want 1 with the entry", len(gaveUp))
	}
}

type countingClient struct {
	linkClient

	minted  atomic.Int32
	deleted atomic.Int32
}

func (c *countingClient) GetDownloadLink(ctx context.Context, id string, file *types.File) (types.DownloadLink, error) {
	c.minted.Add(1)
	return c.linkClient.GetDownloadLink(ctx, id, file)
}

func (c *countingClient) DeleteLink(context.Context, types.DownloadLink) error {
	c.deleted.Add(1)
	return nil
}

func TestPassingValidationFailureKeepsTheLink(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			var healthy atomic.Bool
			cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if healthy.Load() {
					return
				}
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(status)
			}))
			t.Cleanup(cdn.Close)

			client := &countingClient{url: cdn.URL}
			clients := xsync.NewMap[string, debrid.Client]()
			clients.Store("fake", client)
			service := link.New(clients, nil, nil, nil, cdn.Client(), 0, nil, zerolog.Nop())

			_, err := service.GetLink(t.Context(), testEntry(true), "a.mkv")
			linkErr := link.GetLinkError(err)
			if linkErr == nil {
				t.Fatalf("GetLink() error = %v, want a link error", err)
			}
			if status == http.StatusTooManyRequests && linkErr.RetryAfter != time.Minute {
				t.Fatalf("RetryAfter = %s", linkErr.RetryAfter)
			}
			if client.minted.Load() != 1 || client.deleted.Load() != 0 {
				t.Fatalf("minted %d and deleted %d links, want 1 and 0", client.minted.Load(), client.deleted.Load())
			}

			healthy.Store(true)
			if _, recovered := service.GetLink(t.Context(), testEntry(true), "a.mkv"); recovered != nil {
				t.Fatalf("GetLink() after recovery error = %v", recovered)
			}
		})
	}
}
