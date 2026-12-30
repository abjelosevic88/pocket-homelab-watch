package store

import (
	"context"
	"database/sql"
	"strings"
)

// NativeSegment is a detected or chapter-derived media segment (Intro, Outro, Recap).
type NativeSegment struct {
	ItemID     string `json:"item_id"`
	Type       string `json:"type"` // Intro | Outro | Recap
	StartTicks int64  `json:"start_ticks"`
	EndTicks   int64  `json:"end_ticks"`
	Source     string `json:"source"` // chapter | audio | black | manual
}

// NativeCollection is a household BoxSet (manual or auto-created from NFO <set>).
type NativeCollection struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	SortName     string `json:"sort_name"`
	Overview     string `json:"overview"`
	PosterPath   string `json:"-"`
	BackdropPath string `json:"-"`
	AutoKey      string `json:"auto_key,omitempty"`
	ItemCount    int    `json:"item_count"`
	FirstItemID  string `json:"first_item_id,omitempty"`
	CreatedBy    int64  `json:"created_by"`
	CreatedAt    string `json:"created_at"`
	UpdatedAt    string `json:"updated_at"`
}

// NativePlaylist is a strictly per-person ordered list of movies/episodes.
type NativePlaylist struct {
	ID          string `json:"id"`
	UserID      int64  `json:"-"`
	Name        string `json:"name"`
	Overview    string `json:"overview"`
	ItemCount   int    `json:"item_count"`
	FirstItemID string `json:"first_item_id,omitempty"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

// ---- segments ----

func (s *Store) NativeSegments(ctx context.Context, itemID string) ([]NativeSegment, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT item_id, type, start_ticks, end_ticks, source FROM native_segments WHERE item_id = ? ORDER BY start_ticks ASC`, itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []NativeSegment{}
	for rows.Next() {
		var seg NativeSegment
		if err := rows.Scan(&seg.ItemID, &seg.Type, &seg.StartTicks, &seg.EndTicks, &seg.Source); err != nil {
			return nil, err
		}
		out = append(out, seg)
	}
	return out, rows.Err()
}

func (s *Store) SaveNativeSegment(ctx context.Context, seg NativeSegment) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO native_segments (item_id, type, start_ticks, end_ticks, source, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(item_id, type) DO UPDATE SET start_ticks = excluded.start_ticks, end_ticks = excluded.end_ticks, source = excluded.source, updated_at = excluded.updated_at`,
		seg.ItemID, seg.Type, seg.StartTicks, seg.EndTicks, seg.Source, Now())
	return err
}

func (s *Store) HasNativeSegment(ctx context.Context, itemID, segType string) bool {
	var n int
	_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(1) FROM native_segments WHERE item_id = ? AND type = ?`, itemID, segType).Scan(&n)
	return n > 0
}

func (s *Store) GetNativeSegment(ctx context.Context, itemID, segType string) (*NativeSegment, bool) {
	var seg NativeSegment
	err := s.DB.QueryRowContext(ctx, `SELECT item_id, type, start_ticks, end_ticks, source FROM native_segments WHERE item_id = ? AND type = ?`, itemID, segType).
		Scan(&seg.ItemID, &seg.Type, &seg.StartTicks, &seg.EndTicks, &seg.Source)
	if err != nil {
		return nil, false
	}
	return &seg, true
}

func (s *Store) DeleteNativeSegment(ctx context.Context, itemID, segType string) {
	_, _ = s.DB.ExecContext(ctx, `DELETE FROM native_segments WHERE item_id = ? AND type = ?`, itemID, segType)
}

func (s *Store) NativeSegmentStats(ctx context.Context) (intros, outros int) {
	_ = s.DB.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(CASE WHEN type = 'Intro' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN type = 'Outro' THEN 1 ELSE 0 END), 0)
		FROM native_segments`).Scan(&intros, &outros)
	return
}

// ---- collections (BoxSets) ----

func (s *Store) ListNativeCollections(ctx context.Context) ([]NativeCollection, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT c.id, c.name, c.sort_name, c.overview, c.poster_path, c.backdrop_path, c.auto_key, c.created_by, c.created_at, c.updated_at,
		(SELECT COUNT(1) FROM native_collection_items ci WHERE ci.collection_id = c.id) AS cnt,
		COALESCE((SELECT ci.item_id FROM native_collection_items ci WHERE ci.collection_id = c.id ORDER BY ci.ord ASC, ci.added_at ASC LIMIT 1), '') AS first_id
		FROM native_collections c ORDER BY c.sort_name COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []NativeCollection{}
	for rows.Next() {
		var c NativeCollection
		if err := rows.Scan(&c.ID, &c.Name, &c.SortName, &c.Overview, &c.PosterPath, &c.BackdropPath, &c.AutoKey, &c.CreatedBy, &c.CreatedAt, &c.UpdatedAt, &c.ItemCount, &c.FirstItemID); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) GetNativeCollection(ctx context.Context, id string) (*NativeCollection, error) {
	var c NativeCollection
	err := s.DB.QueryRowContext(ctx, `SELECT c.id, c.name, c.sort_name, c.overview, c.poster_path, c.backdrop_path, c.auto_key, c.created_by, c.created_at, c.updated_at,
		(SELECT COUNT(1) FROM native_collection_items ci WHERE ci.collection_id = c.id) AS cnt,
		COALESCE((SELECT ci.item_id FROM native_collection_items ci WHERE ci.collection_id = c.id ORDER BY ci.ord ASC, ci.added_at ASC LIMIT 1), '') AS first_id
		FROM native_collections c WHERE c.id = ?`, id).
		Scan(&c.ID, &c.Name, &c.SortName, &c.Overview, &c.PosterPath, &c.BackdropPath, &c.AutoKey, &c.CreatedBy, &c.CreatedAt, &c.UpdatedAt, &c.ItemCount, &c.FirstItemID)
	if err != nil {
		return nil, notFound(err)
	}
	return &c, nil
}

func (s *Store) CreateNativeCollection(ctx context.Context, name, overview string, createdBy int64) (*NativeCollection, error) {
	name = strings.TrimSpace(name)
	id := NativeID("collection", name, RandomToken(6))
	now := Now()
	sn := SortTitle(name)
	_, err := s.DB.ExecContext(ctx, `INSERT INTO native_collections (id, name, sort_name, overview, created_by, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, name, sn, strings.TrimSpace(overview), createdBy, now, now)
	if err != nil {
		return nil, err
	}
	return &NativeCollection{ID: id, Name: name, SortName: sn, Overview: strings.TrimSpace(overview), CreatedBy: createdBy, CreatedAt: now, UpdatedAt: now}, nil
}

// EnsureAutoCollection upserts a collection from an NFO <set> tag and adds itemID to it.
func (s *Store) EnsureAutoCollection(ctx context.Context, setName, overview, itemID string) error {
	setName = strings.TrimSpace(setName)
	if setName == "" || itemID == "" {
		return nil
	}
	key := strings.ToLower(setName)
	id := NativeID("collection-auto", key)
	now := Now()
	_, err := s.DB.ExecContext(ctx, `INSERT INTO native_collections (id, name, sort_name, overview, auto_key, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET overview = CASE WHEN native_collections.overview = '' THEN excluded.overview ELSE native_collections.overview END`,
		id, setName, SortTitle(setName), strings.TrimSpace(overview), key, now, now)
	if err != nil {
		return err
	}
	return s.AddNativeCollectionItem(ctx, id, itemID)
}

func (s *Store) UpdateNativeCollection(ctx context.Context, id, name, overview string) (*NativeCollection, error) {
	cur, err := s.GetNativeCollection(ctx, id)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(name) != "" {
		cur.Name = strings.TrimSpace(name)
		cur.SortName = SortTitle(cur.Name)
	}
	cur.Overview = strings.TrimSpace(overview)
	cur.UpdatedAt = Now()
	_, err = s.DB.ExecContext(ctx, `UPDATE native_collections SET name = ?, sort_name = ?, overview = ?, updated_at = ? WHERE id = ?`,
		cur.Name, cur.SortName, cur.Overview, cur.UpdatedAt, id)
	return cur, err
}

func (s *Store) DeleteNativeCollection(ctx context.Context, id string) error {
	res, err := s.DB.ExecContext(ctx, `DELETE FROM native_collections WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) AddNativeCollectionItem(ctx context.Context, collectionID, itemID string) error {
	var maxOrd sql.NullInt64
	_ = s.DB.QueryRowContext(ctx, `SELECT MAX(ord) FROM native_collection_items WHERE collection_id = ?`, collectionID).Scan(&maxOrd)
	nextOrd := int(maxOrd.Int64) + 1
	_, err := s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO native_collection_items (collection_id, item_id, ord, added_at) VALUES (?, ?, ?, ?)`,
		collectionID, itemID, nextOrd, Now())
	if err == nil {
		_, _ = s.DB.ExecContext(ctx, `UPDATE native_collections SET updated_at = ? WHERE id = ?`, Now(), collectionID)
	}
	return err
}

func (s *Store) RemoveNativeCollectionItem(ctx context.Context, collectionID, itemID string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM native_collection_items WHERE collection_id = ? AND item_id = ?`, collectionID, itemID)
	if err == nil {
		_, _ = s.DB.ExecContext(ctx, `UPDATE native_collections SET updated_at = ? WHERE id = ?`, Now(), collectionID)
	}
	return err
}

func (s *Store) NativeCollectionItems(ctx context.Context, collectionID string) ([]NativeItem, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+prefixedCols("i.")+`
		FROM native_collection_items ci
		JOIN native_items i ON i.id = ci.item_id
		WHERE ci.collection_id = ?
		ORDER BY i.year ASC, ci.ord ASC, i.sort_name COLLATE NOCASE`, collectionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []NativeItem{}
	for rows.Next() {
		it, err := scanNativeItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Store) NativeItemCollections(ctx context.Context, itemID string) ([]NativeCollection, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT c.id, c.name, c.sort_name, c.overview, c.poster_path, c.backdrop_path, c.auto_key, c.created_by, c.created_at, c.updated_at,
		(SELECT COUNT(1) FROM native_collection_items ci2 WHERE ci2.collection_id = c.id) AS cnt,
		COALESCE((SELECT ci3.item_id FROM native_collection_items ci3 WHERE ci3.collection_id = c.id ORDER BY ci3.ord ASC LIMIT 1), '') AS first_id
		FROM native_collection_items ci JOIN native_collections c ON c.id = ci.collection_id
		WHERE ci.item_id = ? ORDER BY c.sort_name COLLATE NOCASE`, itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []NativeCollection{}
	for rows.Next() {
		var c NativeCollection
		if err := rows.Scan(&c.ID, &c.Name, &c.SortName, &c.Overview, &c.PosterPath, &c.BackdropPath, &c.AutoKey, &c.CreatedBy, &c.CreatedAt, &c.UpdatedAt, &c.ItemCount, &c.FirstItemID); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ---- playlists (strictly per-person) ----

func (s *Store) ListNativePlaylists(ctx context.Context, uid int64) ([]NativePlaylist, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT p.id, p.user_id, p.name, p.overview, p.created_at, p.updated_at,
		(SELECT COUNT(1) FROM native_playlist_items pi WHERE pi.playlist_id = p.id) AS cnt,
		COALESCE((SELECT pi.item_id FROM native_playlist_items pi WHERE pi.playlist_id = p.id ORDER BY pi.ord ASC, pi.added_at ASC LIMIT 1), '') AS first_id
		FROM native_playlists p WHERE p.user_id = ? ORDER BY p.updated_at DESC, p.name COLLATE NOCASE`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []NativePlaylist{}
	for rows.Next() {
		var p NativePlaylist
		if err := rows.Scan(&p.ID, &p.UserID, &p.Name, &p.Overview, &p.CreatedAt, &p.UpdatedAt, &p.ItemCount, &p.FirstItemID); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) GetNativePlaylist(ctx context.Context, uid int64, id string) (*NativePlaylist, error) {
	var p NativePlaylist
	err := s.DB.QueryRowContext(ctx, `SELECT p.id, p.user_id, p.name, p.overview, p.created_at, p.updated_at,
		(SELECT COUNT(1) FROM native_playlist_items pi WHERE pi.playlist_id = p.id) AS cnt,
		COALESCE((SELECT pi.item_id FROM native_playlist_items pi WHERE pi.playlist_id = p.id ORDER BY pi.ord ASC, pi.added_at ASC LIMIT 1), '') AS first_id
		FROM native_playlists p WHERE p.user_id = ? AND p.id = ?`, uid, id).
		Scan(&p.ID, &p.UserID, &p.Name, &p.Overview, &p.CreatedAt, &p.UpdatedAt, &p.ItemCount, &p.FirstItemID)
	if err != nil {
		return nil, notFound(err)
	}
	return &p, nil
}

func (s *Store) CreateNativePlaylist(ctx context.Context, uid int64, name, overview string) (*NativePlaylist, error) {
	name = strings.TrimSpace(name)
	id := NativeID("playlist", RandomToken(12))
	now := Now()
	_, err := s.DB.ExecContext(ctx, `INSERT INTO native_playlists (id, user_id, name, overview, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		id, uid, name, strings.TrimSpace(overview), now, now)
	if err != nil {
		return nil, err
	}
	return &NativePlaylist{ID: id, UserID: uid, Name: name, Overview: strings.TrimSpace(overview), CreatedAt: now, UpdatedAt: now}, nil
}

func (s *Store) UpdateNativePlaylist(ctx context.Context, uid int64, id, name, overview string) (*NativePlaylist, error) {
	cur, err := s.GetNativePlaylist(ctx, uid, id)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(name) != "" {
		cur.Name = strings.TrimSpace(name)
	}
	cur.Overview = strings.TrimSpace(overview)
	cur.UpdatedAt = Now()
	_, err = s.DB.ExecContext(ctx, `UPDATE native_playlists SET name = ?, overview = ?, updated_at = ? WHERE user_id = ? AND id = ?`,
		cur.Name, cur.Overview, cur.UpdatedAt, uid, id)
	return cur, err
}

func (s *Store) DeleteNativePlaylist(ctx context.Context, uid int64, id string) error {
	res, err := s.DB.ExecContext(ctx, `DELETE FROM native_playlists WHERE user_id = ? AND id = ?`, uid, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) AddNativePlaylistItem(ctx context.Context, uid int64, playlistID, itemID string) error {
	if _, err := s.GetNativePlaylist(ctx, uid, playlistID); err != nil {
		return err
	}
	var maxOrd sql.NullInt64
	_ = s.DB.QueryRowContext(ctx, `SELECT MAX(ord) FROM native_playlist_items WHERE playlist_id = ?`, playlistID).Scan(&maxOrd)
	nextOrd := int(maxOrd.Int64) + 1
	_, err := s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO native_playlist_items (playlist_id, item_id, ord, added_at) VALUES (?, ?, ?, ?)`,
		playlistID, itemID, nextOrd, Now())
	if err == nil {
		_, _ = s.DB.ExecContext(ctx, `UPDATE native_playlists SET updated_at = ? WHERE id = ?`, Now(), playlistID)
	}
	return err
}

func (s *Store) RemoveNativePlaylistItem(ctx context.Context, uid int64, playlistID, itemID string) error {
	if _, err := s.GetNativePlaylist(ctx, uid, playlistID); err != nil {
		return err
	}
	_, err := s.DB.ExecContext(ctx, `DELETE FROM native_playlist_items WHERE playlist_id = ? AND item_id = ?`, playlistID, itemID)
	if err == nil {
		_, _ = s.DB.ExecContext(ctx, `UPDATE native_playlists SET updated_at = ? WHERE id = ?`, Now(), playlistID)
	}
	return err
}

func (s *Store) NativePlaylistItems(ctx context.Context, uid int64, playlistID string) ([]NativeItem, error) {
	if _, err := s.GetNativePlaylist(ctx, uid, playlistID); err != nil {
		return nil, err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT `+prefixedCols("i.")+`
		FROM native_playlist_items pi
		JOIN native_items i ON i.id = pi.item_id
		WHERE pi.playlist_id = ?
		ORDER BY pi.ord ASC, pi.added_at ASC`, playlistID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []NativeItem{}
	for rows.Next() {
		it, err := scanNativeItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}
