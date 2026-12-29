package manager

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/pkg/debrid/providers/alldebrid"
	"github.com/sirrobot01/decypharr/pkg/debrid/providers/premiumize"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
	"github.com/sirrobot01/decypharr/pkg/manager/grab"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

type statusCheck func(*testing.T, string, *types.Torrent) (*types.Torrent, error)

func envelopeHost(t *testing.T, body string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func allDebridAccountError(t *testing.T, host string, torrent *types.Torrent) (*types.Torrent, error) {
	t.Helper()
	provider, err := alldebrid.New(config.Debrid{Name: "alldebrid", APIKey: "key"}, nil,
		types.ProviderOptions{Logger: zerolog.Nop()})
	if err != nil {
		t.Fatal(err)
	}
	provider.Host, provider.StatusHost = host, host
	return provider.CheckStatus(t.Context(), torrent)
}

func premiumizeQuotaError(t *testing.T, host string, torrent *types.Torrent) (*types.Torrent, error) {
	t.Helper()
	provider, err := premiumize.New(config.Debrid{Name: "premiumize", APIKey: "key"}, nil,
		types.ProviderOptions{Logger: zerolog.Nop()})
	if err != nil {
		t.Fatal(err)
	}
	provider.Host = host
	return provider.CheckStatus(t.Context(), torrent)
}

func accountErrors() map[string]struct {
	body  string
	check statusCheck
} {
	return map[string]struct {
		body  string
		check statusCheck
	}{
		"alldebrid account error": {
			`{"status":"error","error":{"code":"AUTH_BLOCKED","message":"blocked location"}}`, allDebridAccountError,
		},
		"premiumize quota": {`{"status":"error","code":"account_limit_reached"}`, premiumizeQuotaError},
	}
}

func TestAnAccountErrorAfterAnAddKeepsTheTorrent(t *testing.T) {
	t.Parallel()
	for name, tc := range accountErrors() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			host := envelopeHost(t, tc.body)
			var checkErr error
			provider := &addProvider{
				submit: func(_ context.Context, torrent *types.Torrent) (*types.Torrent, error) {
					return submittedTorrent(torrent)
				},
				check: func(_ context.Context, torrent *types.Torrent) (*types.Torrent, error) {
					checked, err := tc.check(t, host, torrent)
					checkErr = err
					return checked, err
				},
			}
			m := newAddTestManager(t, provider)
			msg := m.submitChild(t.Context(), submitCall(t))
			closePlacements(t, m)
			if checkErr == nil || transientStatusError(checkErr) {
				t.Fatalf("status check = %v, want an account error that is not transient", checkErr)
			}
			if msg.ev == nil || msg.ev.Outcome != grab.OutcomePlacement || msg.torrent == nil ||
				msg.torrent.Status != types.TorrentStatusDownloading || provider.deleted.Load() != 0 {
				t.Fatalf("submit result = %+v deletes = %d, want the torrent kept", msg.ev, provider.deleted.Load())
			}
		})
	}
}

func TestAnAccountErrorOnALaterPollKeepsTheTorrent(t *testing.T) {
	t.Parallel()
	for name, tc := range accountErrors() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, checkErr := tc.check(t, envelopeHost(t, tc.body), &types.Torrent{ID: "7"})
			provider := &failingStatusProvider{err: checkErr}
			m, entry := newDroppedTestManager(t, nil)
			m.store = testConfigStore(t, nil)
			m.clients.Store("provider", provider)
			entry.Protocol, entry.ActiveProvider = config.ProtocolTorrent, "provider"
			entry.State = storage.EntryStateDownloading
			entry.Providers = map[string]*storage.ProviderEntry{"provider": {Provider: "provider", ID: "7"}}
			msg := poll(t.Context(), m, entry)
			closePlacements(t, m)
			if checkErr == nil || msg.ev != nil || provider.deleted.Load() != 0 {
				t.Fatalf(
					"poll of %v = %+v deletes = %d, want the torrent kept",
					checkErr,
					msg.ev,
					provider.deleted.Load(),
				)
			}
		})
	}
}
