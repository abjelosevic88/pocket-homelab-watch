package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	core "github.com/abjelosevic88/pocket-homelab-core/sdk"
	"github.com/abjelosevic88/pocket-homelab-watch/internal/store"
)

// Router builds the chi router.
func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	if s.cfg.TrustProxy {
		r.Use(middleware.RealIP)
	}
	r.Use(middleware.RequestID)
	r.Use(s.logging)
	r.Use(middleware.Recoverer)

	r.Get("/pocket-ask.js", s.core.AskWidget("watch"))
	r.Get("/healthz", s.handleHealth)
	r.Get("/readyz", s.handleReady)
	r.Get("/api/health", s.handleHealth)
	if s.cfg.MetricsEnabled {
		r.Get("/metrics", s.handleMetrics)
	}

	// Jellyfin apps (Wholphin, Pocket Homelab, Infuse) through Pocket Watch: no request timeout
	// so films stream for hours, while gzip-compressing JSON API payloads (~12x smaller over Wi-Fi)
	// and bypassing compression for video streams and binary artwork.
	r.With(gatewayGzipJSON).HandleFunc("/jellyfin/*", s.handleGateway)

	r.Route("/api/v1", func(r chi.Router) {
		// long-lived: video, images and subtitles must not hit the request timeout or be gzipped
		r.Group(func(r chi.Router) {
			r.Use(s.requireAuth)
			r.Get("/media/*", s.handleMedia)
			r.Head("/media/*", s.handleMedia)
			r.Get("/img/{id}/{type}", s.handleImage)
		})

		r.Group(func(r chi.Router) {
			r.Use(middleware.Compress(5))
			r.Use(middleware.Timeout(120 * time.Second))
			r.Post("/auth/login", s.handleLogin)
			r.Post("/auth/setup", s.handleSetup)
			r.Get("/auth/status", s.handleAuthStatus)
			r.Get("/auth/oidc/start", s.handleOIDCStart)
			r.Get("/auth/oidc/callback", s.handleOIDCCallback)

			r.Group(func(r chi.Router) {
				r.Use(s.requireAuth)
				r.Post("/auth/logout", s.handleLogout)
				r.Get("/auth/me", s.handleMe)
				r.Put("/auth/me", s.handleUpdateMe)
				r.Post("/client-error", s.handleClientError)

				r.Get("/connection", s.handleConnection)
				r.Put("/connection", s.handleConnect)
				r.Post("/connection/quick-connect", s.handleQuickConnectStart)
				r.Get("/connection/quick-connect", s.handleQuickConnectPoll)
				r.Post("/connection/scan", s.handleBundledScan)
				r.Get("/sources", s.handleListSources)
				r.Post("/sources", s.handleCreateSource)
				r.Put("/sources/{id}", s.handleUpdateSource)
				r.Delete("/sources/{id}", s.handleDeleteSource)
				r.Post("/sources/{id}/scan", s.handleScanSource)
				r.Get("/migrate/jellyfin/preview", s.handleMigrateJellyfinPreview)
				r.Post("/migrate/jellyfin", s.handleMigrateJellyfin)
				r.Post("/native/analyze", s.handleNativeAnalyze)
				r.Post("/native/quick-connect/authorize", s.handleNativeQuickConnectAuthorize)
				r.Get("/collections", s.handleListCollections)
				r.Post("/collections", s.handleCreateCollection)
				r.Get("/collections/{id}", s.handleGetCollection)
				r.Put("/collections/{id}", s.handleUpdateCollection)
				r.Delete("/collections/{id}", s.handleDeleteCollection)
				r.Post("/collections/{id}/items", s.handleAddCollectionItem)
				r.Delete("/collections/{id}/items/{itemId}", s.handleRemoveCollectionItem)
				r.Get("/playlists", s.handleListPlaylists)
				r.Post("/playlists", s.handleCreatePlaylist)
				r.Get("/playlists/{id}", s.handleGetPlaylist)
				r.Put("/playlists/{id}", s.handleUpdatePlaylist)
				r.Delete("/playlists/{id}", s.handleDeletePlaylist)
				r.Post("/playlists/{id}/items", s.handleAddPlaylistItem)
				r.Delete("/playlists/{id}/items/{itemId}", s.handleRemovePlaylistItem)
				r.Get("/sync", s.handleSyncStatus)
				r.Post("/sync", s.handleSyncNow)

				r.Get("/home", s.handleHome)
				r.Get("/dashboard", s.handleDashboard)
				r.Get("/day/{date}", s.handleDay)

				r.Get("/browse", s.handleBrowse)
				r.Get("/genres", s.handleGenres)
				r.Get("/search", s.handleSearch)
				r.Get("/titles/{id}", s.handleTitle)
				r.Get("/titles/{id}/episodes", s.handleEpisodes)
				r.Post("/titles/{id}/played", s.handlePlayed)
				r.Post("/titles/{id}/favorite", s.handleFavorite)
				r.Get("/leaving", s.handleLeaving)
				r.Post("/leaving/{id}", s.handleLeaveByHand)
				r.Delete("/leaving/{id}", s.handleCancelLeaving)
				r.Post("/leaving/{id}/keep", s.handleKeep)
				r.Get("/cleanup", s.handleCleanup)
				r.Put("/cleanup/settings", s.handleCleanupSettings)
				r.Post("/cleanup/rules", s.handleSaveRule)
				r.Put("/cleanup/rules/{id}", s.handleSaveRule)
				r.Delete("/cleanup/rules/{id}", s.handleDeleteRule)
				r.Post("/cleanup/preview", s.handlePreview)
				r.Post("/cleanup/run", s.handleRunCleanup)
				r.Delete("/cleanup/keeps/{id}", s.handleUnkeep)

				r.Post("/play/{id}", s.handlePlay)
				r.Post("/play/{id}/report", s.handleReport)
				r.Get("/play/{id}/subtitles/{index}", s.handleSubtitleTiming)
				r.Put("/play/{id}/subtitles/{index}/offset", s.handleSubtitleOffset)
				r.Post("/play/{id}/subtitles/{index}/save", s.handleSubtitleSave)
				r.Post("/play/{id}/subtitles/{index}/undo", s.handleSubtitleSave)

				r.Get("/history", s.handleHistory)
				r.Delete("/history/{id}", s.handleDeleteWatch)
				r.Get("/stats", s.handleStats)

				r.Get("/watchlist", s.handleWatchlist)
				r.Post("/watchlist", s.handleAddWatchlist)
				r.Delete("/watchlist/{id}", s.handleRemoveWatchlist)

				r.Get("/discover", s.handleDiscover)
				r.Get("/discover/{type}/{tmdb}", s.handleDiscoverTitle)
				r.Get("/requests", s.handleRequests)
				r.Post("/requests", s.handleRequest)
				r.Delete("/requests/{id}", s.handleCancelRequest)
				r.Get("/upcoming", s.handleUpcoming)

				r.Post("/tonight", s.handleTonight)
				r.Get("/ai/status", s.handleAIStatus)
				r.Get("/ai/models", s.handleAIModels)
				r.Post("/integrations/test", s.handleIntegrationTest)
				r.Get("/services/status", s.handleServicesStatus)

				r.Get("/users", s.handleListUsers)
				r.Post("/users", s.handleCreateUser)
				r.Put("/users/{id}", s.handleUpdateUser)
				r.Delete("/users/{id}", s.handleDeleteUser)

				r.Get("/settings", s.handleGetSettings)
				r.Put("/settings", s.handlePutSettings)
				r.Get("/settings/system", s.handleSystemInfo)

				r.Get("/tokens", s.handleListTokens)
				r.Post("/tokens", s.handleCreateToken)
				r.Delete("/tokens/{id}", s.handleDeleteToken)

				r.Get("/backup", s.handleBackup)
				r.Get("/export.json", s.handleExportJSON)
				r.Get(strings.TrimPrefix(core.PortablePath, "/api/v1"), portable.Handler())
				r.Post("/import", s.handleImportJSON)

				// for Pocket Search, Pocket Day and Pocket Hub (capabilities.go)
				r.Get("/pocket/search", core.SearchHandler(s.pocketSearch))
				r.Get("/pocket/day/{date}", core.DayHandler(s.pocketDay))
				r.Get("/pocket/widget", core.WidgetHandler(s.pocketWidget))
			})
		})
	})

	r.NotFound(s.handleSPA)
	return r
}

// ---------- helpers ----------

// gatewayGzipJSON gzips JSON API responses on /jellyfin/* (e.g. /Items/Latest, /UserItems/Resume,
// /Shows/*/Episodes) while passing video streams, HLS segments, subtitles and images untouched.
func gatewayGzipJSON(next http.Handler) http.Handler {
	gz := middleware.Compress(5)(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		low := strings.ToLower(r.URL.Path)
		if strings.Contains(low, "/videos/") || strings.Contains(low, "/images/") || strings.Contains(low, "/audio/") || strings.Contains(low, "/download") {
			next.ServeHTTP(w, r)
			return
		}
		gz.ServeHTTP(w, r)
	})
}

func (s *Server) logging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		next.ServeHTTP(ww, r)
		s.requests.Add(1)
		if ww.Status() >= 500 {
			s.errors.Add(1)
		}
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			return
		}
		s.log.Debug("http", "method", r.Method, "path", r.URL.Path, "status", ww.Status(), "dur", time.Since(start).String(), "ip", r.RemoteAddr)
	})
}

type apiError struct {
	Error string `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, apiError{Error: msg})
}

func (s *Server) fail(w http.ResponseWriter, err error, context string) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not found")
		return
	case errors.Is(err, store.ErrConflict), errors.Is(err, core.ErrOperationConflict):
		writeErr(w, http.StatusConflict, "already exists")
		return
	}
	s.log.Error(context, "err", err)
	writeErr(w, http.StatusInternalServerError, context+": "+err.Error())
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 32<<20))
	return dec.Decode(v)
}

// decodeKeys decodes JSON into v and also reports which top-level keys were
// present, so PUT handlers can tell "not sent" from "sent empty".
func decodeKeys(r *http.Request, v any) (map[string]bool, error) {
	b, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	keys := make(map[string]bool, len(raw))
	for k := range raw {
		keys[k] = true
	}
	return keys, json.Unmarshal(b, v)
}

func idParam(r *http.Request, name string) int64 {
	n, _ := strconv.ParseInt(chi.URLParam(r, name), 10, 64)
	return n
}

func queryInt(r *http.Request, name string) int {
	n, _ := strconv.Atoi(r.URL.Query().Get(name))
	return n
}

func queryBool(r *http.Request, name string) bool {
	v := strings.ToLower(r.URL.Query().Get(name))
	return v == "1" || v == "true" || v == "yes"
}

func validDate(s string) bool {
	if s == "" {
		return true
	}
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

// ---------- health / metrics ----------

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"core_outbox": s.coreOutboxHealth(r.Context()), "status": "ok", "version": Version, "uptime": time.Since(s.started).Round(time.Second).String()})
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DB.PingContext(r.Context()); err != nil {
		writeErr(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	counts := s.store.Counts(ctx)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	fmt.Fprintf(w, "# HELP pocket_watch_info Build info.\n# TYPE pocket_watch_info gauge\npocket_watch_info{version=%q} 1\n", Version)
	fmt.Fprintf(w, "# HELP pocket_watch_uptime_seconds Process uptime.\n# TYPE pocket_watch_uptime_seconds gauge\npocket_watch_uptime_seconds %d\n", int(time.Since(s.started).Seconds()))
	fmt.Fprintf(w, "# HELP pocket_watch_http_requests_total HTTP requests served.\n# TYPE pocket_watch_http_requests_total counter\npocket_watch_http_requests_total %d\n", s.requests.Load())
	fmt.Fprintf(w, "# HELP pocket_watch_http_errors_total HTTP 5xx responses.\n# TYPE pocket_watch_http_errors_total counter\npocket_watch_http_errors_total %d\n", s.errors.Load())
	fmt.Fprintf(w, "# HELP pocket_watch_rows Rows per table.\n# TYPE pocket_watch_rows gauge\n")
	for k, v := range counts {
		fmt.Fprintf(w, "pocket_watch_rows{table=%q} %d\n", k, v)
	}
}

// ---------- static / SPA ----------

func (s *Server) handleSPA(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	if s.webFS == nil {
		http.Error(w, "web UI not built (run `make web`)", http.StatusNotFound)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	if path == "" {
		path = "index.html"
	}
	if f, err := s.webFS.Open(path); err == nil {
		f.Close()
		if strings.HasPrefix(path, "assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		http.FileServerFS(s.webFS).ServeHTTP(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	r.URL.Path = "/"
	http.FileServerFS(s.webFS).ServeHTTP(w, r)
}

// handleClientError logs a crash the web app caught (ErrorBoundary).
func (s *Server) handleClientError(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Where   string `json:"where"`
		Message string `json:"message"`
		Stack   string `json:"stack"`
		URL     string `json:"url"`
	}
	_ = decode(r, &in)
	s.log.Warn("web app error", "where", trim(in.Where, 60), "message", trim(in.Message, 500), "url", trim(in.URL, 200), "stack", trim(in.Stack, 2000))
	w.WriteHeader(http.StatusNoContent)
}
