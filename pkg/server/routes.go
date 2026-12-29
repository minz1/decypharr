package server

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

const gzipLevel = 5

func (s *Server) WebRoutes() http.Handler {
	r := chi.NewRouter()
	r.Use(s.sameOriginMiddleware)

	// Apply setup redirect middleware globally
	r.Use(s.setupRedirectMiddleware)

	// Static assets - always public
	assetGzip := middleware.Compress(gzipLevel, "text/css", "text/javascript", "application/javascript")
	pageGzip := middleware.Compress(gzipLevel, "text/html")
	r.With(assetGzip).Handle("/assets/vite/*",
		http.StripPrefix(s.urlBase+"assets/vite/", s.assets.handler("/assets/vite", mustSub(s.static, "vite"))))
	r.Handle("/images/*", http.StripPrefix(s.urlBase+"images/", s.assets.handler("/images", embeddedImages())))

	// Public routes - no auth needed
	r.Get("/version", s.handleGetVersion)
	r.With(pageGzip).Get("/login", s.LoginHandler)
	r.Post("/login", s.LoginHandler)
	r.With(pageGzip).Get("/register", s.RegisterHandler)
	r.Post("/register", s.RegisterHandler)
	r.Post("/skip-auth", s.skipAuthHandler)

	// Setup wizard - public, no auth required
	r.With(pageGzip).Get("/setup", s.SetupHandler)
	r.Post("/api/setup/complete", s.setupCompleteHandler)

	// Protected routes - require auth
	r.Group(func(r chi.Router) {
		r.Use(s.authMiddleware)
		// Web pages
		r.Post("/logout", s.LogoutHandler)
		r.With(pageGzip).Get("/", s.IndexHandler)
		r.With(pageGzip).Get("/browse", s.BrowseHandler)
		r.With(pageGzip).Get("/download", s.DownloadHandler)
		r.With(pageGzip).Get("/repair", s.RepairHandler)
		r.With(pageGzip).Get("/stats", s.StatsHandler)
		r.With(pageGzip).Get("/settings", s.ConfigHandler)

		// API routes
		r.Route("/api", func(r chi.Router) {
			r.Get("/profiles", s.handleGetProfiles)
			r.Post("/add", s.handleAddContent)

			r.Get("/prune/status", s.handlePruneStatus)
			r.Post("/prune/run", s.handlePruneRun)

			r.Get("/repair/status", s.handleRepairStatus)
			r.Post("/repair/run", s.handleRunRepair)
			r.Post("/repair/stop", s.handleStopRepair)
			r.Get("/repair/runs", s.handleListRepairRuns)
			r.Get("/repair/health", s.handleListEntryHealth)
			r.Get("/repair/health/{name}", s.handleGetEntryHealth)
			r.Post("/repair/health/{name}/check", s.handleCheckEntry)

			r.Get("/torrents", s.handleGetTorrents)
			r.Delete("/torrents/{id}", s.handleDeleteTorrent)
			r.Delete("/torrents", s.handleDeleteTorrents)

			// Browse - WebDAV-style hierarchical file browser
			r.Route("/browse", func(r chi.Router) {
				// Hierarchical browse endpoints
				r.Get(
					"/",
					s.handleBrowseMount,
				) // Mount: groups (__all__, __bad__, etc.)
				r.Get("/{group}", s.handleBrowseGroup)                             // Group: torrents
				r.Get("/{group}/{subgroup}/{torrent}", s.handleBrowseTorrentFiles) // Torrent files (with subgroup)
				r.Get(
					"/{group}/{torrent}",
					s.handleBrowseTorrentFiles,
				) // Torrent files (without subgroup) - This route needs to come after the subgroup route

				// Torrent operations
				r.Delete("/torrents/{id}", s.handleDeleteBrowseTorrent)
				r.Delete("/torrents/batch", s.handleBatchDeleteBrowseTorrents)

				// File download
				r.Get("/download/{torrent}/{file}", s.handleDownloadFile)
			})

			// STRM reconciler
			r.Post("/strm/regenerate", s.handleStrmRegenerate)

			// Config/Auth
			r.Get("/config", s.handleGetConfig)
			r.Post("/config", s.handleUpdateConfig)
			r.Post("/virtual-folders/preview", s.handlePreviewVirtualFolder)
			r.Post("/mount/cache/cleanup", s.handleRunMountCacheCleanup)
			r.Post("/mount/cache/purge", s.handlePurgeMountCache)
			r.Post("/refresh-token", s.handleRefreshAPIToken)
			r.Post("/update-auth", s.handleUpdateAuth)
		})
	})

	return r
}
