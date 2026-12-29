package server

import (
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/api/qbit"
	"github.com/sirrobot01/decypharr/internal/core/api/sabnzbd"
	"github.com/sirrobot01/decypharr/internal/logger"
	"github.com/sirrobot01/decypharr/pkg/service"
)

type liveVerifier struct{ config *config.Store }

func (v liveVerifier) Required() bool { return v.config.Get().UseAuth }

func (v liveVerifier) VerifyLogin(username, password string) bool {
	return v.config.Get().VerifyAuth(username, password)
}

func (v liveVerifier) VerifyToken(token string) bool { return v.config.Get().VerifyToken(token) }

type compatAPIs struct {
	qbit    http.Handler
	sabnzbd http.Handler
	fetcher api.Fetcher
}

func newCompatAPIs(svc *service.Service, logs *logger.Factory) (compatAPIs, error) {
	cfg := svc.Config.Get()
	root, err := filepath.Abs(cfg.DownloadFolder)
	if err != nil {
		return compatAPIs{}, err
	}
	gate, err := api.NewGate(liveVerifier{config: svc.Config}, svc.Profiles, os.Getenv)
	if err != nil {
		return compatAPIs{}, err
	}
	sessions, err := api.NewSessions([]byte(cfg.SecretKey()), 0, nil)
	if err != nil {
		return compatAPIs{}, err
	}
	fetcher := api.NewFetcher(cfg.NZBUserAgent)
	commander := svc.Runtime.Commander()
	torrents, torrentErr := qbit.New(qbit.Config{
		Reader: svc.Store, Commander: commander, Profiles: svc.Profiles, Gate: gate, Sessions: sessions,
		Fetcher: fetcher, DownloadRoot: root, MaxActiveDownloads: cfg.MaxActiveDownloads,
		Logger: slog.New(zerolog.NewSlogHandler(logs.New("qbit"))),
	})
	nzbs, nzbErr := sabnzbd.New(sabnzbd.Config{
		Reader: svc.Store, Commander: commander, Profiles: svc.Profiles, Gate: gate, Fetcher: fetcher,
		DownloadRoot: root, Logger: slog.New(zerolog.NewSlogHandler(logs.New("sabnzbd"))),
	})
	return compatAPIs{qbit: torrents, sabnzbd: nzbs, fetcher: fetcher}, errors.Join(torrentErr, nzbErr)
}
