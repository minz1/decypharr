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
	s, _, _, err := m.openSession(t.Context(), held, "a.mkv", 0, RewindOwnerApplication)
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
