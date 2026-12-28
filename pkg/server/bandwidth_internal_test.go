package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/pkg/manager/managertest"
)

func TestSavedSpeedCapAppliesWithoutARestart(t *testing.T) {
	t.Parallel()
	mgr, store := managertest.New(t, func(cfg *config.Config) { cfg.MaxDownloadSpeed = "10MB" })
	server := &Server{manager: mgr, config: store, logger: zerolog.Nop()}
	want := store.Get().GetMaxDownloadSpeed()
	if got := mgr.Bandwidth().Limit(); want == 0 || got != want {
		t.Fatalf("cap at start = %d, want %d", got, want)
	}

	if postConfig(t, server, []byte(`{"max_download_speed":"20MB"}`)) {
		t.Fatal("changing the speed cap restarted services")
	}
	if got := mgr.Bandwidth().Limit(); got != 2*want {
		t.Fatalf("cap after the save = %d, want %d", got, 2*want)
	}

	if postConfig(t, server, []byte(`{"max_download_speed":""}`)) {
		t.Fatal("removing the speed cap restarted services")
	}
	if got := mgr.Bandwidth().Limit(); got != 0 {
		t.Fatalf("cap after it was removed = %d, want 0", got)
	}
}

func TestInvalidSpeedCapIsRefused(t *testing.T) {
	t.Parallel()
	mgr, store := managertest.New(t, func(cfg *config.Config) { cfg.MaxDownloadSpeed = "10MB" })
	server := &Server{manager: mgr, config: store, logger: zerolog.Nop()}
	before := mgr.Bandwidth().Limit()
	response := httptest.NewRecorder()
	server.handleUpdateConfig(
		response,
		httptest.NewRequest(http.MethodPost, "/api/config", strings.NewReader(`{"max_download_speed":"fast"}`)),
	)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("POST status = %d, want 400", response.Code)
	}
	if got := mgr.Bandwidth().Limit(); got != before || store.Get().MaxDownloadSpeed != "10MB" {
		t.Fatalf("cap = %d (%q), want it unchanged", got, store.Get().MaxDownloadSpeed)
	}
}

func TestOldConnectionSettingSavesWithoutARestart(t *testing.T) {
	t.Parallel()
	mgr, store := managertest.New(t, nil)
	server := &Server{manager: mgr, config: store, logger: zerolog.Nop()}
	processing := store.Get().Usenet.ProcessingMaxConnections
	if postConfig(t, server, []byte(`{"usenet":{"max_connections":40}}`)) {
		t.Fatal("the retired usenet.max_connections restarted services")
	}
	if got := store.Get().Usenet.ProcessingMaxConnections; got != processing {
		t.Fatalf("processing connections = %d, want %d", got, processing)
	}
}

func TestSetupAcceptsTheRetiredReaderConnections(t *testing.T) {
	t.Parallel()
	store := managertest.Store(t, nil)
	server := newTestServer(t, store)
	server.SetRestartFunc(func() {})
	body := `{"auth":{"username":"admin","password":"secret"},` +
		`"usenet":{"host":"news.example.com","port":563,"username":"u","password":"p",` +
		`"max_connections":20,"reader_connections":40},` +
		`"download":{"download_folder":"` + t.TempDir() + `"}}`
	response := httptest.NewRecorder()
	server.setupCompleteHandler(
		response,
		httptest.NewRequest(http.MethodPost, "/api/setup/complete", strings.NewReader(body)),
	)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d (%s), want 202", response.Code, response.Body.String())
	}
	usenet := store.Get().Usenet
	if len(usenet.Providers) != 1 || usenet.Providers[0].MaxConnections != 20 {
		t.Fatalf("providers = %+v, want one with 20 connections", usenet.Providers)
	}
	if usenet.ProcessingMaxConnections != config.DefaultProcessingMaxConnections {
		t.Fatalf("processing connections = %d, want the default", usenet.ProcessingMaxConnections)
	}
}
