package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

// NativeSource is an additional media folder scanned into the built-in Pocket library.
type NativeSource struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Kind      string `json:"kind"` // movie | series
	Path      string `json:"path"`
	Enabled   bool   `json:"enabled"`
	ItemCount int    `json:"item_count"`
	LastScan  string `json:"last_scan"`
	LastError string `json:"last_error"`
	CreatedAt string `json:"created_at"`
}

// NativeItem is one film, show, season or episode in the built-in Pocket library.
type NativeItem struct {
	ID              string
	SourceID        string
	Type            string // Movie | Series | Season | Episode
	Path            string
	RelPath         string
	FileSize        int64
	ModTime         int64
	Name            string
	OriginalTitle   string
	SortName        string
	Year            int
	PremiereDate    string
	EndDate         string
	Status          string
	OfficialRating  string
	CommunityRating float64
	CriticRating    float64
	RunTimeTicks    int64
	Overview        string
	Tagline         string
	Genres          []string
	Studio          string
	SeriesID        string
	SeriesName      string
	SeasonID        string
	SeasonNum       *int
	EpisodeNum      *int
	EpisodeEnd      *int
	TMDBID          string
	IMDBID          string
	TVDBID          string
	PosterPath      string
	BackdropPath    string
	ThumbPath       string
	LogoPath        string
	ImageTag        string
	Container       string
	Bitrate         int64
	StreamsJSON     string
	ChaptersJSON    string
	DateCreated     string
	UpdatedAt       string
}

// NativePerson is cast or crew.
type NativePerson struct {
	ID        string
	Name      string
	PhotoPath string
	TMDBID    string
	Role      string
	Kind      string
	Ord       int
}

// NativeUserData is one person's watch state for one item.
type NativeUserData struct {
	UserID         int64
	ItemID         string
	Played         bool
	PlayCount      int
	PositionTicks  int64
	IsFavorite     bool
	LastPlayedDate string
	UpdatedAt      string
}

// NativeID returns a deterministic 32-char lowercase hex ID for a native item.
func NativeID(parts ...string) string {
	h := sha256.New()
	for i, p := range parts {
		if i > 0 {
			_, _ = h.Write([]byte{0})
		}
		_, _ = h.Write([]byte(p))
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// ---- sources ----

func (s *Store) ListNativeSources(ctx context.Context) ([]NativeSource, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, name, kind, path, enabled, item_count, last_scan, last_error, created_at FROM native_sources ORDER BY kind, name COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []NativeSource{}
	for rows.Next() {
		var x NativeSource
		var en int
		if err := rows.Scan(&x.ID, &x.Name, &x.Kind, &x.Path, &en, &x.ItemCount, &x.LastScan, &x.LastError, &x.CreatedAt); err != nil {
			return nil, err
		}
		x.Enabled = en == 1
		out = append(out, x)
	}
	return out, rows.Err()
}

func (s *Store) GetNativeSource(ctx context.Context, id string) (*NativeSource, error) {
	var x NativeSource
	var en int
	err := s.DB.QueryRowContext(ctx, `SELECT id, name, kind, path, enabled, item_count, last_scan, last_error, created_at FROM native_sources WHERE id = ?`, id).
		Scan(&x.ID, &x.Name, &x.Kind, &x.Path, &en, &x.ItemCount, &x.LastScan, &x.LastError, &x.CreatedAt)
	if err != nil {
		return nil, notFound(err)
	}
	x.Enabled = en == 1
	return &x, nil
}

func (s *Store) CreateNativeSource(ctx context.Context, name, kind, path string) (*NativeSource, error) {
	if kind != "series" {
		kind = "movie"
	}
	id := "src_" + RandomToken(8)
	now := Now()
	_, err := s.DB.ExecContext(ctx, `INSERT INTO native_sources (id, name, kind, path, enabled, created_at) VALUES (?, ?, ?, ?, 1, ?)`, id, name, kind, path, now)
	if err != nil {
		return nil, conflict(err)
	}
	return &NativeSource{ID: id, Name: name, Kind: kind, Path: path, Enabled: true, CreatedAt: now}, nil
}

func (s *Store) UpdateNativeSource(ctx context.Context, id string, name *string, enabled *bool) (*NativeSource, error) {
	cur, err := s.GetNativeSource(ctx, id)
	if err != nil {
		return nil, err
	}
	if name != nil && strings.TrimSpace(*name) != "" {
		cur.Name = strings.TrimSpace(*name)
	}
	if enabled != nil {
		cur.Enabled = *enabled
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE native_sources SET name = ?, enabled = ? WHERE id = ?`, cur.Name, boolInt(cur.Enabled), id)
	return cur, err
}

func (s *Store) UpdateNativeSourceStats(ctx context.Context, id string, count int, lastErr string) {
	_, _ = s.DB.ExecContext(ctx, `UPDATE native_sources SET item_count = ?, last_scan = ?, last_error = ? WHERE id = ?`, count, Now(), lastErr, id)
}

func (s *Store) DeleteNativeSource(ctx context.Context, id string) error {
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM native_items WHERE source_id = ?`, id); err != nil {
		return err
	}
	res, err := s.DB.ExecContext(ctx, `DELETE FROM native_sources WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteNativeItemsBySource(ctx context.Context, sourceID string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM native_items WHERE source_id = ?`, sourceID)
	return err
}

// ---- items ----

const nativeItemCols = `id, source_id, type, path, rel_path, file_size, mod_time, name, original_title, sort_name,
	year, premiere_date, end_date, status, official_rating, community_rating, critic_rating, runtime_ticks,
	overview, tagline, genres, studio, series_id, series_name, season_id, season_num, episode_num, episode_end,
	tmdb_id, imdb_id, tvdb_id, poster_path, backdrop_path, thumb_path, logo_path, image_tag,
	container, bitrate, streams_json, chapters_json, date_created, updated_at`

func scanNativeItem(row interface{ Scan(...any) error }) (NativeItem, error) {
	var it NativeItem
	var g string
	var sn, en, ee sql.NullInt64
	err := row.Scan(
		&it.ID, &it.SourceID, &it.Type, &it.Path, &it.RelPath, &it.FileSize, &it.ModTime,
		&it.Name, &it.OriginalTitle, &it.SortName,
		&it.Year, &it.PremiereDate, &it.EndDate, &it.Status, &it.OfficialRating, &it.CommunityRating, &it.CriticRating, &it.RunTimeTicks,
		&it.Overview, &it.Tagline, &g, &it.Studio,
		&it.SeriesID, &it.SeriesName, &it.SeasonID, &sn, &en, &ee,
		&it.TMDBID, &it.IMDBID, &it.TVDBID,
		&it.PosterPath, &it.BackdropPath, &it.ThumbPath, &it.LogoPath, &it.ImageTag,
		&it.Container, &it.Bitrate, &it.StreamsJSON, &it.ChaptersJSON, &it.DateCreated, &it.UpdatedAt,
	)
	it.Genres = splitGenres(g)
	if sn.Valid {
		v := int(sn.Int64)
		it.SeasonNum = &v
	}
	if en.Valid {
		v := int(en.Int64)
		it.EpisodeNum = &v
	}
	if ee.Valid {
		v := int(ee.Int64)
		it.EpisodeEnd = &v
	}
	return it, err
}

func nullIntPtr(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func (s *Store) UpsertNativeItem(ctx context.Context, it *NativeItem) error {
	now := Now()
	if it.DateCreated == "" {
		it.DateCreated = now
	}
	if it.SortName == "" {
		it.SortName = SortTitle(it.Name)
	}
	if it.StreamsJSON == "" {
		it.StreamsJSON = "[]"
	}
	if it.ChaptersJSON == "" {
		it.ChaptersJSON = "[]"
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO native_items (
		id, source_id, type, path, rel_path, file_size, mod_time, name, original_title, sort_name,
		year, premiere_date, end_date, status, official_rating, community_rating, critic_rating, runtime_ticks,
		overview, tagline, genres, studio, series_id, series_name, season_id, season_num, episode_num, episode_end,
		tmdb_id, imdb_id, tvdb_id, poster_path, backdrop_path, thumb_path, logo_path, image_tag,
		container, bitrate, streams_json, chapters_json, date_created, updated_at
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
	ON CONFLICT(id) DO UPDATE SET
		source_id = excluded.source_id, type = excluded.type, path = excluded.path, rel_path = excluded.rel_path,
		file_size = excluded.file_size, mod_time = excluded.mod_time, name = excluded.name,
		original_title = excluded.original_title, sort_name = excluded.sort_name, year = excluded.year,
		premiere_date = excluded.premiere_date, end_date = excluded.end_date, status = excluded.status,
		official_rating = excluded.official_rating, community_rating = excluded.community_rating, critic_rating = excluded.critic_rating,
		runtime_ticks = excluded.runtime_ticks, overview = excluded.overview, tagline = excluded.tagline,
		genres = excluded.genres, studio = excluded.studio,
		series_id = excluded.series_id, series_name = excluded.series_name, season_id = excluded.season_id,
		season_num = excluded.season_num, episode_num = excluded.episode_num, episode_end = excluded.episode_end,
		tmdb_id = excluded.tmdb_id, imdb_id = excluded.imdb_id, tvdb_id = excluded.tvdb_id,
		poster_path = excluded.poster_path, backdrop_path = excluded.backdrop_path, thumb_path = excluded.thumb_path,
		logo_path = excluded.logo_path, image_tag = excluded.image_tag,
		container = excluded.container, bitrate = excluded.bitrate,
		streams_json = excluded.streams_json, chapters_json = excluded.chapters_json,
		updated_at = excluded.updated_at`,
		it.ID, it.SourceID, it.Type, it.Path, it.RelPath, it.FileSize, it.ModTime,
		it.Name, it.OriginalTitle, it.SortName,
		it.Year, it.PremiereDate, it.EndDate, it.Status, it.OfficialRating, it.CommunityRating, it.CriticRating, it.RunTimeTicks,
		it.Overview, it.Tagline, joinGenres(it.Genres), it.Studio,
		it.SeriesID, it.SeriesName, it.SeasonID, nullIntPtr(it.SeasonNum), nullIntPtr(it.EpisodeNum), nullIntPtr(it.EpisodeEnd),
		it.TMDBID, it.IMDBID, it.TVDBID,
		it.PosterPath, it.BackdropPath, it.ThumbPath, it.LogoPath, it.ImageTag,
		it.Container, it.Bitrate, it.StreamsJSON, it.ChaptersJSON, it.DateCreated, now,
	)
	return err
}

// SortTitle strips leading English articles for sorting.
func SortTitle(name string) string {
	s := strings.TrimSpace(name)
	low := strings.ToLower(s)
	for _, p := range []string{"the ", "an ", "a "} {
		if strings.HasPrefix(low, p) && len(s) > len(p) {
			return strings.TrimSpace(s[len(p):])
		}
	}
	return s
}

func (s *Store) GetNativeItem(ctx context.Context, id string) (*NativeItem, error) {
	row := s.DB.QueryRowContext(ctx, `SELECT `+nativeItemCols+` FROM native_items WHERE id = ?`, id)
	it, err := scanNativeItem(row)
	if err != nil {
		return nil, notFound(err)
	}
	return &it, nil
}

func (s *Store) NativeItemsByIDs(ctx context.Context, ids []string) ([]NativeItem, error) {
	if len(ids) == 0 {
		return []NativeItem{}, nil
	}
	qs := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		qs[i] = "?"
		args[i] = id
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT `+nativeItemCols+` FROM native_items WHERE id IN (`+strings.Join(qs, ",")+`)`, args...)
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

func (s *Store) NativeItemsByType(ctx context.Context, typ string) ([]NativeItem, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+nativeItemCols+` FROM native_items WHERE type = ? ORDER BY sort_name COLLATE NOCASE`, typ)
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

// NativeFileIndex returns existing item_id -> (file_size, mod_time) for incremental scan.
type NativeFileStat struct {
	ID       string
	FileSize int64
	ModTime  int64
}

func (s *Store) NativeFileStats(ctx context.Context, sourceID string) (map[string]NativeFileStat, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT path, id, file_size, mod_time FROM native_items WHERE source_id = ? AND path <> ''`, sourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]NativeFileStat{}
	for rows.Next() {
		var p string
		var st NativeFileStat
		if err := rows.Scan(&p, &st.ID, &st.FileSize, &st.ModTime); err != nil {
			return nil, err
		}
		out[p] = st
	}
	return out, rows.Err()
}

// PruneNativeItems deletes items belonging to sourceID that are not in keepIDs.
func (s *Store) PruneNativeItems(ctx context.Context, sourceID string, keepIDs map[string]bool) (int, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM native_items WHERE source_id = ?`, sourceID)
	if err != nil {
		return 0, err
	}
	var drop []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil && !keepIDs[id] {
			drop = append(drop, id)
		}
	}
	rows.Close()
	for _, id := range drop {
		_, _ = s.DB.ExecContext(ctx, `DELETE FROM native_items WHERE id = ?`, id)
	}
	return len(drop), nil
}

func (s *Store) DeleteNativeItem(ctx context.Context, id string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM native_items WHERE id = ? OR series_id = ? OR season_id = ?`, id, id, id)
	return err
}

func (s *Store) NativeCounts(ctx context.Context) (movies, series, episodes int) {
	_ = s.DB.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(CASE WHEN type = 'Movie' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN type = 'Series' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN type = 'Episode' THEN 1 ELSE 0 END), 0)
		FROM native_items`).Scan(&movies, &series, &episodes)
	return
}

func (s *Store) NativePrimaryCount(ctx context.Context, typ string) int {
	var n int
	_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(1) FROM native_items WHERE source_id = '' AND type = ?`, typ).Scan(&n)
	return n
}

func (s *Store) NativeSeasons(ctx context.Context, seriesID string) ([]NativeItem, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+nativeItemCols+` FROM native_items WHERE type = 'Season' AND series_id = ? ORDER BY COALESCE(season_num, 0) ASC`, seriesID)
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

func (s *Store) NativeEpisodes(ctx context.Context, seriesID, seasonID string) ([]NativeItem, error) {
	var rows *sql.Rows
	var err error
	if seasonID != "" {
		rows, err = s.DB.QueryContext(ctx, `SELECT `+nativeItemCols+` FROM native_items WHERE type = 'Episode' AND series_id = ? AND season_id = ? ORDER BY COALESCE(season_num, 0) ASC, COALESCE(episode_num, 0) ASC, sort_name COLLATE NOCASE`, seriesID, seasonID)
	} else {
		rows, err = s.DB.QueryContext(ctx, `SELECT `+nativeItemCols+` FROM native_items WHERE type = 'Episode' AND series_id = ? ORDER BY COALESCE(season_num, 0) ASC, COALESCE(episode_num, 0) ASC, sort_name COLLATE NOCASE`, seriesID)
	}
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

// NativeGenres returns distinct genre names for items of the given type ("" = all).
func (s *Store) NativeGenres(ctx context.Context, typ string) ([]string, error) {
	q := `SELECT genres FROM native_items WHERE genres <> ''`
	var args []any
	if typ != "" {
		q += ` AND type = ?`
		args = append(args, typ)
	}
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var g string
		if rows.Scan(&g) == nil {
			for _, x := range splitGenres(g) {
				if x != "" {
					seen[x] = true
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, rows.Err()
}

// ---- people ----

func (s *Store) ReplaceNativeItemPeople(ctx context.Context, itemID string, people []NativePerson) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM native_item_people WHERE item_id = ?`, itemID); err != nil {
		_ = tx.Rollback()
		return err
	}
	for i, p := range people {
		name := strings.TrimSpace(p.Name)
		if name == "" {
			continue
		}
		pid := p.ID
		if pid == "" {
			pid = NativeID("person", strings.ToLower(name))
		}
		kind := p.Kind
		if kind == "" {
			kind = "Actor"
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO native_people (id, name, photo_path, tmdb_id) VALUES (?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET photo_path = CASE WHEN excluded.photo_path <> '' THEN excluded.photo_path ELSE native_people.photo_path END,
			tmdb_id = CASE WHEN excluded.tmdb_id <> '' THEN excluded.tmdb_id ELSE native_people.tmdb_id END`,
			pid, name, p.PhotoPath, p.TMDBID); err != nil {
			_ = tx.Rollback()
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO native_item_people (item_id, person_id, role, kind, ord) VALUES (?, ?, ?, ?, ?)`,
			itemID, pid, p.Role, kind, i); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) NativeItemPeople(ctx context.Context, itemID string) ([]NativePerson, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT p.id, p.name, p.photo_path, p.tmdb_id, ip.role, ip.kind, ip.ord
		FROM native_item_people ip JOIN native_people p ON p.id = ip.person_id
		WHERE ip.item_id = ? ORDER BY ip.ord ASC`, itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []NativePerson{}
	for rows.Next() {
		var p NativePerson
		if err := rows.Scan(&p.ID, &p.Name, &p.PhotoPath, &p.TMDBID, &p.Role, &p.Kind, &p.Ord); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) GetNativePerson(ctx context.Context, id string) (*NativePerson, error) {
	var p NativePerson
	err := s.DB.QueryRowContext(ctx, `SELECT id, name, photo_path, tmdb_id FROM native_people WHERE id = ?`, id).
		Scan(&p.ID, &p.Name, &p.PhotoPath, &p.TMDBID)
	if err != nil {
		return nil, notFound(err)
	}
	return &p, nil
}

func (s *Store) SearchNativePeople(ctx context.Context, q string, limit int) ([]NativePerson, error) {
	if limit <= 0 {
		limit = 12
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT id, name, photo_path, tmdb_id FROM native_people WHERE name LIKE ? ORDER BY name COLLATE NOCASE LIMIT ?`, "%"+q+"%", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []NativePerson{}
	for rows.Next() {
		var p NativePerson
		if err := rows.Scan(&p.ID, &p.Name, &p.PhotoPath, &p.TMDBID); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) NativeItemIDsByPerson(ctx context.Context, personID string) ([]string, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT DISTINCT item_id FROM native_item_people WHERE person_id = ?`, personID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

// ---- per-user watch state ----

func (s *Store) GetNativeUserData(ctx context.Context, uid int64, itemID string) NativeUserData {
	var ud NativeUserData
	var pl, fav int
	err := s.DB.QueryRowContext(ctx, `SELECT played, play_count, position_ticks, is_favorite, last_played_date, updated_at FROM native_user_data WHERE user_id = ? AND item_id = ?`, uid, itemID).
		Scan(&pl, &ud.PlayCount, &ud.PositionTicks, &fav, &ud.LastPlayedDate, &ud.UpdatedAt)
	if err != nil {
		return NativeUserData{UserID: uid, ItemID: itemID}
	}
	ud.UserID, ud.ItemID, ud.Played, ud.IsFavorite = uid, itemID, pl == 1, fav == 1
	return ud
}

func (s *Store) NativeUserDataMap(ctx context.Context, uid int64, itemIDs []string) map[string]NativeUserData {
	out := map[string]NativeUserData{}
	if len(itemIDs) == 0 {
		return out
	}
	// Chunk queries to stay well below SQLite's bind limit.
	for start := 0; start < len(itemIDs); start += 400 {
		end := min(len(itemIDs), start+400)
		chunk := itemIDs[start:end]
		qs := make([]string, len(chunk))
		args := make([]any, 0, len(chunk)+1)
		args = append(args, uid)
		for i, id := range chunk {
			qs[i] = "?"
			args = append(args, id)
		}
		rows, err := s.DB.QueryContext(ctx, `SELECT item_id, played, play_count, position_ticks, is_favorite, last_played_date, updated_at FROM native_user_data WHERE user_id = ? AND item_id IN (`+strings.Join(qs, ",")+`)`, args...)
		if err != nil {
			continue
		}
		for rows.Next() {
			var ud NativeUserData
			var pl, fav int
			if rows.Scan(&ud.ItemID, &pl, &ud.PlayCount, &ud.PositionTicks, &fav, &ud.LastPlayedDate, &ud.UpdatedAt) == nil {
				ud.UserID, ud.Played, ud.IsFavorite = uid, pl == 1, fav == 1
				out[ud.ItemID] = ud
			}
		}
		rows.Close()
	}
	return out
}

func (s *Store) AllNativeUserData(ctx context.Context, uid int64) map[string]NativeUserData {
	out := map[string]NativeUserData{}
	rows, err := s.DB.QueryContext(ctx, `SELECT item_id, played, play_count, position_ticks, is_favorite, last_played_date, updated_at FROM native_user_data WHERE user_id = ?`, uid)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var ud NativeUserData
		var pl, fav int
		if rows.Scan(&ud.ItemID, &pl, &ud.PlayCount, &ud.PositionTicks, &fav, &ud.LastPlayedDate, &ud.UpdatedAt) == nil {
			ud.UserID, ud.Played, ud.IsFavorite = uid, pl == 1, fav == 1
			out[ud.ItemID] = ud
		}
	}
	return out
}

func (s *Store) SaveNativeUserData(ctx context.Context, ud NativeUserData) error {
	now := Now()
	_, err := s.DB.ExecContext(ctx, `INSERT INTO native_user_data (user_id, item_id, played, play_count, position_ticks, is_favorite, last_played_date, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id, item_id) DO UPDATE SET
			played = excluded.played,
			play_count = excluded.play_count,
			position_ticks = excluded.position_ticks,
			is_favorite = excluded.is_favorite,
			last_played_date = CASE WHEN excluded.last_played_date <> '' THEN excluded.last_played_date ELSE native_user_data.last_played_date END,
			updated_at = excluded.updated_at`,
		ud.UserID, ud.ItemID, boolInt(ud.Played), ud.PlayCount, ud.PositionTicks, boolInt(ud.IsFavorite), ud.LastPlayedDate, now)
	return err
}

// SetNativePlayed sets played on an item (and if it is a Series or Season, every episode in it).
func (s *Store) SetNativePlayed(ctx context.Context, uid int64, itemID string, played bool) error {
	it, err := s.GetNativeItem(ctx, itemID)
	if err != nil {
		return err
	}
	now := Now()
	var targets []string
	switch it.Type {
	case "Series":
		eps, _ := s.NativeEpisodes(ctx, it.ID, "")
		for _, e := range eps {
			targets = append(targets, e.ID)
		}
		targets = append(targets, it.ID)
	case "Season":
		eps, _ := s.NativeEpisodes(ctx, it.SeriesID, it.ID)
		for _, e := range eps {
			targets = append(targets, e.ID)
		}
		targets = append(targets, it.ID)
	default:
		targets = []string{it.ID}
	}
	for _, tid := range targets {
		cur := s.GetNativeUserData(ctx, uid, tid)
		cur.Played = played
		if played {
			if cur.PlayCount == 0 {
				cur.PlayCount = 1
			}
			cur.PositionTicks = 0
			if cur.LastPlayedDate == "" {
				cur.LastPlayedDate = now
			}
		} else {
			cur.PositionTicks = 0
		}
		if err := s.SaveNativeUserData(ctx, cur); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) SetNativeFavorite(ctx context.Context, uid int64, itemID string, fav bool) error {
	if _, err := s.GetNativeItem(ctx, itemID); err != nil {
		return err
	}
	cur := s.GetNativeUserData(ctx, uid, itemID)
	cur.IsFavorite = fav
	return s.SaveNativeUserData(ctx, cur)
}

// NativeResumable returns items with an active playback position (> 0 and not played), newest first.
func (s *Store) NativeResumable(ctx context.Context, uid int64, limit int) ([]NativeItem, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT `+prefixedCols("i.")+`
		FROM native_items i
		JOIN native_user_data u ON u.item_id = i.id AND u.user_id = ?
		WHERE i.type IN ('Movie', 'Episode') AND u.position_ticks > 0 AND u.played = 0
		ORDER BY u.last_played_date DESC, u.updated_at DESC
		LIMIT ?`, uid, limit)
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

// NativeLatest returns the most recently added items of the given type.
func (s *Store) NativeLatest(ctx context.Context, typ string, limit int) ([]NativeItem, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT `+nativeItemCols+` FROM native_items WHERE type = ? ORDER BY date_created DESC, sort_name COLLATE NOCASE LIMIT ?`, typ, limit)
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

// NativeEpisodeCounts returns total episodes per series or season.
func (s *Store) NativeEpisodeCounts(ctx context.Context) (bySeries map[string]int, bySeason map[string]int) {
	bySeries, bySeason = map[string]int{}, map[string]int{}
	rows, err := s.DB.QueryContext(ctx, `SELECT series_id, season_id, COUNT(1) FROM native_items WHERE type = 'Episode' GROUP BY series_id, season_id`)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var sid, seid string
		var n int
		if rows.Scan(&sid, &seid, &n) == nil {
			bySeries[sid] += n
			bySeason[seid] += n
		}
	}
	return
}

// NativeUnplayedCounts returns unplayed episode counts per series and season for one user.
func (s *Store) NativeUnplayedCounts(ctx context.Context, uid int64) (bySeries map[string]int, bySeason map[string]int) {
	bySeries, bySeason = map[string]int{}, map[string]int{}
	rows, err := s.DB.QueryContext(ctx, `SELECT i.series_id, i.season_id, COUNT(1)
		FROM native_items i
		LEFT JOIN native_user_data u ON u.item_id = i.id AND u.user_id = ?
		WHERE i.type = 'Episode' AND COALESCE(u.played, 0) = 0
		GROUP BY i.series_id, i.season_id`, uid)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var sid, seid string
		var n int
		if rows.Scan(&sid, &seid, &n) == nil {
			bySeries[sid] += n
			bySeason[seid] += n
		}
	}
	return
}

// NativeSeriesChildCount returns season counts per series.
func (s *Store) NativeSeriesSeasonCounts(ctx context.Context) map[string]int {
	out := map[string]int{}
	rows, err := s.DB.QueryContext(ctx, `SELECT series_id, COUNT(1) FROM native_items WHERE type = 'Season' GROUP BY series_id`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var sid string
		var n int
		if rows.Scan(&sid, &n) == nil {
			out[sid] = n
		}
	}
	return out
}

func prefixedCols(prefix string) string {
	parts := strings.Split(nativeItemCols, ",")
	for i, p := range parts {
		parts[i] = prefix + strings.TrimSpace(p)
	}
	return strings.Join(parts, ", ")
}

// RelinkUserIDs updates watch history, watchlist and subtitle offsets from oldID to newID.
func (s *Store) RelinkUserIDs(ctx context.Context, uid int64, itemMap map[string]string, seriesMap map[string]string) (int, error) {
	changed := 0
	for oldID, newID := range itemMap {
		if oldID == "" || newID == "" || oldID == newID {
			continue
		}
		// Avoid unique constraint collision on watches(user_id, item_id, day):
		// update rows where the target (user_id, newID, day) doesn't already exist.
		res, err := s.DB.ExecContext(ctx, `UPDATE watches SET item_id = ?
			WHERE user_id = ? AND item_id = ?
			AND NOT EXISTS (SELECT 1 FROM watches w2 WHERE w2.user_id = watches.user_id AND w2.item_id = ? AND w2.day = watches.day)`,
			newID, uid, oldID, newID)
		if err == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				changed += int(n)
			}
		}
		_, _ = s.DB.ExecContext(ctx, `UPDATE watchlist SET item_id = ? WHERE user_id = ? AND item_id = ?`, newID, uid, oldID)
		_, _ = s.DB.ExecContext(ctx, `UPDATE OR IGNORE subtitle_offsets SET item_id = ? WHERE user_id = ? AND item_id = ?`, newID, uid, oldID)
	}
	for oldSID, newSID := range seriesMap {
		if oldSID == "" || newSID == "" || oldSID == newSID {
			continue
		}
		_, _ = s.DB.ExecContext(ctx, `UPDATE watches SET series_id = ? WHERE user_id = ? AND series_id = ?`, newSID, uid, oldSID)
	}
	return changed, nil
}

// NativeItemCount returns the total number of Movie + Episode files in native_items.
func (s *Store) NativeItemCount(ctx context.Context) int {
	var n int
	_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(1) FROM native_items WHERE type IN ('Movie', 'Episode')`).Scan(&n)
	return n
}

// ListNativeItemsByFilter provides a quick lookup by TMDB/IMDB/TVDB or title for matching.
func (s *Store) AllNativeMedia(ctx context.Context) ([]NativeItem, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+nativeItemCols+` FROM native_items ORDER BY type, sort_name COLLATE NOCASE`)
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

// FormatBitrate is a helper for display.
func FormatBitrate(b int64) string {
	if b >= 1_000_000 {
		return fmt.Sprintf("%.1f Mbps", float64(b)/1_000_000)
	}
	if b >= 1_000 {
		return fmt.Sprintf("%d kbps", b/1_000)
	}
	return ""
}
