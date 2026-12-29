package manager

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/puzpuzpuz/xsync/v4"
	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	debrid "github.com/sirrobot01/decypharr/pkg/debrid/common"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
	"github.com/sirrobot01/decypharr/pkg/manager/link"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

type placementLinks struct {
	debrid.Client

	cdn string
}

func (c *placementLinks) Config() config.Debrid { return config.Debrid{Name: "fake"} }

func (c *placementLinks) GetDownloadLink(
	_ context.Context,
	id string,
	file *types.File,
) (types.DownloadLink, error) {
	return types.DownloadLink{Debrid: "fake", Filename: file.Name, DownloadLink: c.cdn + "/" + id}, nil
}

func (c *placementLinks) DeleteLink(context.Context, types.DownloadLink) error { return nil }

func placedEntry(placement string, byteRange *[2]int64) *storage.Entry {
	return &storage.Entry{
		InfoHash: droppedHash, Name: "release", Protocol: config.ProtocolTorrent, ActiveProvider: "fake",
		Files: map[string]*storage.File{"a.mkv": {Name: "a.mkv", Size: 10, ByteRange: byteRange}},
		Providers: map[string]*storage.ProviderEntry{
			"fake": {
				Provider: "fake", ID: placement,
				Files: map[string]*storage.ProviderFile{"a.mkv": {ID: placement + "-file"}},
			},
		},
	}
}

func newPlacedStreamManager(t *testing.T, held *storage.Entry) *Manager {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(server.Close)
	store, err := storage.NewStorage(t.TempDir(), storage.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err = store.AddOrUpdate(held); err != nil {
		t.Fatal(err)
	}
	clients := xsync.NewMap[string, debrid.Client]()
	clients.Store("fake", &placementLinks{cdn: server.URL})
	return &Manager{
		storage: store, clients: clients, streamClient: server.Client(), logger: zerolog.Nop(),
		linkService: link.New(clients, nil, nil, nil, server.Client(), 0, nil, zerolog.Nop()),
	}
}

func openTransport(t *testing.T, m *Manager, held *storage.Entry) *httpTransport {
	t.Helper()
	s, _, _, _, _, err := m.openSession(t.Context(), held, "a.mkv", 0, RewindOwnerApplication)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	transport, ok := s.t.(*httpTransport)
	if !ok {
		t.Fatalf("transport = %T", s.t)
	}
	return transport
}

func TestAnOpenStreamFollowsARepairToTheNewPlacement(t *testing.T) {
	t.Parallel()
	held := placedEntry("old", nil)
	m := newPlacedStreamManager(t, held)
	transport := openTransport(t, m, held)
	bad, err := transport.getLink(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err = m.storage.AddOrUpdate(placedEntry("new", nil)); err != nil {
		t.Fatal(err)
	}

	for name, fetch := range map[string]func() (types.DownloadLink, error){
		"refresh":   func() (types.DownloadLink, error) { return transport.refresh(t.Context(), bad) },
		"next open": func() (types.DownloadLink, error) { return transport.getLink(t.Context()) },
	} {
		got, fetchErr := fetch()
		if fetchErr != nil || !strings.HasSuffix(got.DownloadLink, "/new") {
			t.Errorf("%s: link = %q, %v; want the new placement", name, got.DownloadLink, fetchErr)
		}
	}
}

func TestAStreamDoesNotReadANewPlacementAtTheOldOffset(t *testing.T) {
	t.Parallel()
	held := placedEntry("old", &[2]int64{100, 109})
	m := newPlacedStreamManager(t, held)
	transport := openTransport(t, m, held)
	bad, err := transport.getLink(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err = m.storage.AddOrUpdate(placedEntry("new", nil)); err != nil {
		t.Fatal(err)
	}

	for name, fetch := range map[string]func() (types.DownloadLink, error){
		"refresh":   func() (types.DownloadLink, error) { return transport.refresh(t.Context(), bad) },
		"next open": func() (types.DownloadLink, error) { return transport.getLink(t.Context()) },
	} {
		got, fetchErr := fetch()
		linkErr := link.GetLinkError(fetchErr)
		if linkErr == nil || !linkErr.IsPermanent() {
			t.Errorf("%s: link = %q, %v; want the stream ended", name, got.DownloadLink, fetchErr)
		}
	}
	if reopened := openTransport(t, m, held); reopened.base != 0 || reopened.limit != 0 {
		t.Fatalf("reopened at base %d limit %d, want the new placement's layout", reopened.base, reopened.limit)
	}
}

func TestOpenStreamWithStaleSnapshotResolvesStoredFile(t *testing.T) {
	t.Parallel()
	stored := placedEntry("new", nil)
	m := newPlacedStreamManager(t, stored)
	m.activeStreams = xsync.NewMap[string, *ActiveStream]()
	stale := &storage.Entry{
		InfoHash:       stored.InfoHash,
		Name:           stored.Name,
		Protocol:       stored.Protocol,
		ActiveProvider: stored.ActiveProvider,
		Files:          map[string]*storage.File{},
	}

	stream, err := m.OpenStream(t.Context(), stale, "a.mkv", 0, "test")
	if err != nil {
		t.Fatalf("OpenStream with stale snapshot failed: %v", err)
	}
	if closeErr := stream.Close(); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
}

type providerNamedLinks struct {
	debrid.Client

	cdn      string
	name     string
	provider string
}

func (c *providerNamedLinks) Config() config.Debrid {
	return config.Debrid{Name: c.name, Provider: c.provider}
}

func (c *providerNamedLinks) GetDownloadLink(
	_ context.Context,
	id string,
	file *types.File,
) (types.DownloadLink, error) {
	return types.DownloadLink{Debrid: c.name, Filename: file.Name, DownloadLink: c.cdn + "/" + id}, nil
}

func (c *providerNamedLinks) DeleteLink(context.Context, types.DownloadLink) error { return nil }

func TestStreamSwitchesToBoundedRangesAfterRepairOntoTorBox(t *testing.T) {
	t.Parallel()
	var gotRanges []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		gotRanges = append(gotRanges, r.Header.Get("Range"))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("0123456789"))
	}))
	t.Cleanup(server.Close)

	store, err := storage.NewStorage(t.TempDir(), storage.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	initial := placedEntry("rd-1", nil)
	initial.Files["a.mkv"].Size = 64 * 1024 * 1024
	if err = store.AddOrUpdate(initial); err != nil {
		t.Fatal(err)
	}

	clients := xsync.NewMap[string, debrid.Client]()
	clients.Store("fake", &providerNamedLinks{cdn: server.URL, name: "fake", provider: "realdebrid"})
	clients.Store("tb", &providerNamedLinks{cdn: server.URL, name: "tb", provider: "torbox"})
	m := &Manager{
		storage: store, clients: clients, streamClient: server.Client(), logger: zerolog.Nop(),
		linkService: link.New(clients, nil, nil, nil, server.Client(), 0, nil, zerolog.Nop()),
	}

	transport := openTransport(t, m, initial)
	body, err := transport.open(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = body.Close()

	repaired := &storage.Entry{
		InfoHash: droppedHash, Name: "release", Protocol: config.ProtocolTorrent, ActiveProvider: "tb",
		Files: map[string]*storage.File{"a.mkv": {Name: "a.mkv", Size: 64 * 1024 * 1024}},
		Providers: map[string]*storage.ProviderEntry{
			"tb": {
				Provider: "tb", ID: "tb-1",
				Files: map[string]*storage.ProviderFile{"a.mkv": {ID: "tb-file"}},
			},
		},
	}
	if err = store.AddOrUpdate(repaired); err != nil {
		t.Fatal(err)
	}

	body, err = transport.open(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = body.Close()

	if len(gotRanges) != 2 || gotRanges[0] != "bytes=0-" || gotRanges[1] == "bytes=0-" {
		t.Fatalf("ranges = %v, want unbounded for fake then bounded for torbox", gotRanges)
	}
}
