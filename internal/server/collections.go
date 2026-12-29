package server

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/abjelosevic88/pocket-homelab-watch/internal/store"
)

// ---- Collections (BoxSets) & per-person Playlists ----

type collectionOut struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Overview    string  `json:"overview,omitempty"`
	Auto        bool    `json:"auto,omitempty"`
	ItemCount   int     `json:"item_count"`
	Poster      string  `json:"poster,omitempty"`
	Backdrop    string  `json:"backdrop,omitempty"`
	FirstItemID string  `json:"first_item_id,omitempty"`
	Items       []Title `json:"items,omitempty"`
	UpdatedAt   string  `json:"updated_at"`
}

func toCollectionOut(c store.NativeCollection) collectionOut {
	o := collectionOut{
		ID:          c.ID,
		Name:        c.Name,
		Overview:    c.Overview,
		Auto:        c.AutoKey != "",
		ItemCount:   c.ItemCount,
		FirstItemID: c.FirstItemID,
		UpdatedAt:   c.UpdatedAt,
	}
	if c.FirstItemID != "" {
		o.Poster = "/api/v1/img/" + c.FirstItemID + "/Primary"
		o.Backdrop = "/api/v1/img/" + c.FirstItemID + "/Backdrop"
	}
	return o
}

func (s *Server) handleListCollections(w http.ResponseWriter, r *http.Request) {
	cols, err := s.store.ListNativeCollections(r.Context())
	if err != nil {
		s.fail(w, err, "collections")
		return
	}
	out := make([]collectionOut, 0, len(cols))
	for _, c := range cols {
		out = append(out, toCollectionOut(c))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleCreateCollection(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	var in struct {
		Name     string   `json:"name"`
		Overview string   `json:"overview"`
		ItemIDs  []string `json:"item_ids"`
	}
	if err := decode(r, &in); err != nil || strings.TrimSpace(in.Name) == "" {
		writeErr(w, http.StatusBadRequest, "name is required")
		return
	}
	c, err := s.store.CreateNativeCollection(ctx, in.Name, in.Overview, u.ID)
	if err != nil {
		s.fail(w, err, "create collection")
		return
	}
	for _, id := range in.ItemIDs {
		if id != "" {
			_ = s.store.AddNativeCollectionItem(ctx, c.ID, id)
		}
	}
	if full, err := s.store.GetNativeCollection(ctx, c.ID); err == nil {
		c = full
	}
	writeJSON(w, http.StatusCreated, toCollectionOut(*c))
}

func (s *Server) handleGetCollection(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	id := chi.URLParam(r, "id")
	c, err := s.store.GetNativeCollection(ctx, id)
	if err != nil {
		s.fail(w, err, "collection")
		return
	}
	raw, err := s.store.NativeCollectionItems(ctx, id)
	if err != nil {
		s.fail(w, err, "collection items")
		return
	}
	nb := &nativeBackend{s: s, u: u, account: firstNonEmpty(u.Name, u.Email)}
	out := toCollectionOut(*c)
	out.Items = views(nb.wrapItems(ctx, raw).Items)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleUpdateCollection(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name     string `json:"name"`
		Overview string `json:"overview"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	c, err := s.store.UpdateNativeCollection(r.Context(), chi.URLParam(r, "id"), in.Name, in.Overview)
	if err != nil {
		s.fail(w, err, "update collection")
		return
	}
	writeJSON(w, http.StatusOK, toCollectionOut(*c))
}

func (s *Server) handleDeleteCollection(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DeleteNativeCollection(r.Context(), chi.URLParam(r, "id")); err != nil {
		s.fail(w, err, "delete collection")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAddCollectionItem(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "id")
	if _, err := s.store.GetNativeCollection(ctx, id); err != nil {
		s.fail(w, err, "collection")
		return
	}
	var in struct {
		ItemID string `json:"item_id"`
	}
	if err := decode(r, &in); err != nil || in.ItemID == "" {
		writeErr(w, http.StatusBadRequest, "item_id is required")
		return
	}
	if err := s.store.AddNativeCollectionItem(ctx, id, in.ItemID); err != nil {
		s.fail(w, err, "add to collection")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleRemoveCollectionItem(w http.ResponseWriter, r *http.Request) {
	if err := s.store.RemoveNativeCollectionItem(r.Context(), chi.URLParam(r, "id"), chi.URLParam(r, "itemId")); err != nil {
		s.fail(w, err, "remove from collection")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- Playlists (strictly per person) ----

type playlistOut struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Overview    string  `json:"overview,omitempty"`
	ItemCount   int     `json:"item_count"`
	Poster      string  `json:"poster,omitempty"`
	Backdrop    string  `json:"backdrop,omitempty"`
	FirstItemID string  `json:"first_item_id,omitempty"`
	Items       []Title `json:"items,omitempty"`
	UpdatedAt   string  `json:"updated_at"`
}

func toPlaylistOut(p store.NativePlaylist) playlistOut {
	o := playlistOut{
		ID:          p.ID,
		Name:        p.Name,
		Overview:    p.Overview,
		ItemCount:   p.ItemCount,
		FirstItemID: p.FirstItemID,
		UpdatedAt:   p.UpdatedAt,
	}
	if p.FirstItemID != "" {
		o.Poster = "/api/v1/img/" + p.FirstItemID + "/Primary"
		o.Backdrop = "/api/v1/img/" + p.FirstItemID + "/Backdrop"
	}
	return o
}

func (s *Server) handleListPlaylists(w http.ResponseWriter, r *http.Request) {
	pls, err := s.store.ListNativePlaylists(r.Context(), actorID(r.Context()))
	if err != nil {
		s.fail(w, err, "playlists")
		return
	}
	out := make([]playlistOut, 0, len(pls))
	for _, p := range pls {
		out = append(out, toPlaylistOut(p))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleCreatePlaylist(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	uid := actorID(ctx)
	var in struct {
		Name     string   `json:"name"`
		Overview string   `json:"overview"`
		ItemIDs  []string `json:"item_ids"`
	}
	if err := decode(r, &in); err != nil || strings.TrimSpace(in.Name) == "" {
		writeErr(w, http.StatusBadRequest, "name is required")
		return
	}
	p, err := s.store.CreateNativePlaylist(ctx, uid, in.Name, in.Overview)
	if err != nil {
		s.fail(w, err, "create playlist")
		return
	}
	for _, id := range in.ItemIDs {
		if id != "" {
			_ = s.store.AddNativePlaylistItem(ctx, uid, p.ID, id)
		}
	}
	if full, err := s.store.GetNativePlaylist(ctx, uid, p.ID); err == nil {
		p = full
	}
	writeJSON(w, http.StatusCreated, toPlaylistOut(*p))
}

func (s *Server) handleGetPlaylist(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	id := chi.URLParam(r, "id")
	p, err := s.store.GetNativePlaylist(ctx, u.ID, id)
	if err != nil {
		s.fail(w, err, "playlist")
		return
	}
	raw, err := s.store.NativePlaylistItems(ctx, u.ID, id)
	if err != nil {
		s.fail(w, err, "playlist items")
		return
	}
	nb := &nativeBackend{s: s, u: u, account: firstNonEmpty(u.Name, u.Email)}
	out := toPlaylistOut(*p)
	out.Items = views(nb.wrapItems(ctx, raw).Items)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleUpdatePlaylist(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name     string `json:"name"`
		Overview string `json:"overview"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	p, err := s.store.UpdateNativePlaylist(r.Context(), actorID(r.Context()), chi.URLParam(r, "id"), in.Name, in.Overview)
	if err != nil {
		s.fail(w, err, "update playlist")
		return
	}
	writeJSON(w, http.StatusOK, toPlaylistOut(*p))
}

func (s *Server) handleDeletePlaylist(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DeleteNativePlaylist(r.Context(), actorID(r.Context()), chi.URLParam(r, "id")); err != nil {
		s.fail(w, err, "delete playlist")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAddPlaylistItem(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	uid := actorID(ctx)
	id := chi.URLParam(r, "id")
	var in struct {
		ItemID string `json:"item_id"`
	}
	if err := decode(r, &in); err != nil || in.ItemID == "" {
		writeErr(w, http.StatusBadRequest, "item_id is required")
		return
	}
	if err := s.store.AddNativePlaylistItem(ctx, uid, id, in.ItemID); err != nil {
		s.fail(w, err, "add to playlist")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleRemovePlaylistItem(w http.ResponseWriter, r *http.Request) {
	if err := s.store.RemoveNativePlaylistItem(r.Context(), actorID(r.Context()), chi.URLParam(r, "id"), chi.URLParam(r, "itemId")); err != nil {
		s.fail(w, err, "remove from playlist")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleNativeAnalyze triggers Trickplay + Intro/Credits analysis in the background (admins).
func (s *Server) handleNativeAnalyze(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if s.native == nil {
		writeErr(w, http.StatusConflict, "the built-in Pocket library is not enabled")
		return
	}
	s.analyzeNativeSoon()
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "running": true})
}
