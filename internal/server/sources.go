package server

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/abjelosevic88/pocket-homelab-watch/internal/store"
)

// ---- Media folder sources (extra read-in-place Movies / Shows folders) ----

func (s *Server) handleListSources(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	srcs, err := s.store.ListNativeSources(ctx)
	if err != nil {
		s.fail(w, err, "sources")
		return
	}
	scanning, lastScan, lastErr := false, "", ""
	if s.native != nil {
		scanning, lastScan, lastErr = s.native.Status()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"movies": map[string]any{
			"name":       "Movies",
			"path":       s.cfg.MoviesDir,
			"count":      s.store.NativePrimaryCount(ctx, "Movie"),
			"last_scan":  lastScan,
			"last_error": lastErr,
		},
		"shows": map[string]any{
			"name":       "Shows",
			"path":       s.cfg.ShowsDir,
			"count":      s.store.NativePrimaryCount(ctx, "Series"),
			"episodes":   s.store.NativePrimaryCount(ctx, "Episode"),
			"last_scan":  lastScan,
			"last_error": lastErr,
		},
		"scanning": scanning,
		"sources":  srcs,
	})
}

func (s *Server) handleCreateSource(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	if u == nil || u.Role != "admin" {
		writeErr(w, http.StatusForbidden, "only admins can manage media folders")
		return
	}
	if s.native == nil {
		writeErr(w, http.StatusConflict, "the built-in Pocket library is not enabled")
		return
	}
	var in struct {
		Name string `json:"name"`
		Kind string `json:"kind"` // movie | series
		Path string `json:"path"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	kind := "movie"
	if in.Kind == "series" || in.Kind == "shows" {
		kind = "series"
	}
	clean, err := validateMediaPath(in.Path, s.cfg.MoviesDir, s.cfg.ShowsDir)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = filepath.Base(clean)
	}
	src, err := s.store.CreateNativeSource(ctx, name, kind, clean)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeErr(w, http.StatusConflict, "that folder is already added as a source")
			return
		}
		s.fail(w, err, "create source")
		return
	}
	s.scanNativeSoon()
	writeJSON(w, http.StatusCreated, src)
}

func (s *Server) handleUpdateSource(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	if u == nil || u.Role != "admin" {
		writeErr(w, http.StatusForbidden, "only admins can manage media folders")
		return
	}
	if s.native == nil {
		writeErr(w, http.StatusConflict, "the built-in Pocket library is not enabled")
		return
	}
	id := chi.URLParam(r, "id")
	var in struct {
		Name    *string `json:"name"`
		Enabled *bool   `json:"enabled"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	src, err := s.store.UpdateNativeSource(ctx, id, in.Name, in.Enabled)
	if err != nil {
		s.fail(w, err, "update source")
		return
	}
	if in.Enabled != nil {
		if !*in.Enabled {
			_ = s.store.DeleteNativeItemsBySource(ctx, id)
		} else {
			s.scanNativeSoon()
		}
	}
	writeJSON(w, http.StatusOK, src)
}

func (s *Server) handleDeleteSource(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	if u == nil || u.Role != "admin" {
		writeErr(w, http.StatusForbidden, "only admins can manage media folders")
		return
	}
	if err := s.store.DeleteNativeSource(ctx, chi.URLParam(r, "id")); err != nil {
		s.fail(w, err, "delete source")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleScanSource(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	if u == nil || u.Role != "admin" {
		writeErr(w, http.StatusForbidden, "only admins can scan media folders")
		return
	}
	if s.native == nil {
		writeErr(w, http.StatusConflict, "the built-in Pocket library is not enabled")
		return
	}
	if _, err := s.store.GetNativeSource(ctx, chi.URLParam(r, "id")); err != nil {
		s.fail(w, err, "source")
		return
	}
	s.scanNativeSoon()
	writeJSON(w, http.StatusAccepted, map[string]any{"scanning": true})
}

func validateMediaPath(raw string, primaries ...string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", errors.New("enter a folder path inside the container (e.g. /media/anime)")
	}
	if !filepath.IsAbs(p) {
		return "", errors.New("folder path must be an absolute path starting with /")
	}
	clean := filepath.Clean(p)
	for _, prim := range primaries {
		if prim == "" {
			continue
		}
		pc := filepath.Clean(prim)
		if clean == pc {
			return "", errors.New("that folder is already one of your main library folders")
		}
		if strings.HasPrefix(clean, pc+string(filepath.Separator)) {
			return "", errors.New("that folder is already inside one of your main library folders and scanned automatically")
		}
	}
	fi, err := os.Stat(clean)
	if err != nil {
		return "", errors.New("folder not found inside the container (" + clean + ") — mount it in docker-compose.yml first")
	}
	if !fi.IsDir() {
		return "", errors.New("path is a file, not a folder")
	}
	f, err := os.Open(clean)
	if err != nil {
		return "", errors.New("folder cannot be read by Pocket Watch: " + err.Error())
	}
	_ = f.Close()
	return clean, nil
}

// seedExtraSources seeds native_sources from EXTRA_MOVIES_DIRS and EXTRA_SHOWS_DIRS once on startup.
func (s *Server) seedExtraSources(ctx context.Context) {
	if s.native == nil {
		return
	}
	existing, _ := s.store.ListNativeSources(ctx)
	have := map[string]bool{}
	for _, src := range existing {
		have[filepath.Clean(src.Path)] = true
	}
	add := func(dirs []string, kind string) {
		for _, dir := range dirs {
			clean := filepath.Clean(dir)
			if have[clean] {
				continue
			}
			if _, err := os.Stat(clean); err != nil {
				continue
			}
			if _, err := s.store.CreateNativeSource(ctx, filepath.Base(clean), kind, clean); err == nil {
				have[clean] = true
			}
		}
	}
	add(s.cfg.ExtraMoviesDirs, "movie")
	add(s.cfg.ExtraShowsDirs, "series")
}
