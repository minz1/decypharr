package server

import (
	"testing"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/core/store"
	"github.com/sirrobot01/decypharr/internal/logger"
	"github.com/sirrobot01/decypharr/pkg/service"
	"github.com/sirrobot01/decypharr/pkg/service/servicetest"
)

func testService(
	t *testing.T, edit func(*config.Config), items ...store.LibraryItemSnapshot,
) (*service.Service, *config.Store) {
	t.Helper()
	svc := servicetest.New(t, edit, items...)
	return svc, svc.Config
}

func testServer(t *testing.T, svc *service.Service) *Server {
	t.Helper()
	server, err := New(t.Context(), svc, logger.Discard(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func arrProfile(name, host, key string) profile.Profile {
	return profile.Profile{Name: name, Category: name, DownloadAction: profile.ActionSymlink, Arr: &profile.ArrConfig{
		Type: profile.ArrType(name), Host: host, APIKey: key,
	}}
}
