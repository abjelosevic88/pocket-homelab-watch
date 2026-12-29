package server

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/abjelosevic88/pocket-homelab-watch/internal/jellyfin"
	"github.com/abjelosevic88/pocket-homelab-watch/internal/store"
)

// ---- One-click migration from Jellyfin to the built-in Pocket library ----
//
// Pulls watched marks, resume points, play counts and favourites from either:
//   1. the person's already-connected Jellyfin account (Settings → Library), or
//   2. Jellyfin credentials entered once in the migration modal.
//
// Matches every Movie, Series and Episode against Pocket Watch's native_items
// by TMDB/IMDB/TVDB ID or normalized title + year / SxxExx, switches the user
// to Pocket Watch's built-in library, and relinks their Pocket Watch history,
// watchlist and subtitle offsets to the new native IDs. Jellyfin itself is
// never modified, and the user can switch back at any time.

func (s *Server) handleMigrateJellyfinPreview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	if !s.nativeAvailable() {
		writeJSON(w, http.StatusOK, map[string]any{"ready": false, "detail": "MOVIES_DIR or SHOWS_DIR is not configured on this server"})
		return
	}
	jc, err := s.jfFor(ctx, u)
	if err != nil || jc.native {
		writeJSON(w, http.StatusOK, map[string]any{
			"ready":              true,
			"connected_jellyfin": false,
			"movies_dir":         s.cfg.MoviesDir,
			"shows_dir":          s.cfg.ShowsDir,
		})
		return
	}

	var playedMovies, playedEpisodes, resumable, favorites int
	if res, err := jc.c.Items(ctx, url.Values{"IncludeItemTypes": {"Movie"}, "Recursive": {"true"}, "Filters": {"IsPlayed"}, "Limit": {"1"}, "EnableTotalRecordCount": {"true"}}); err == nil {
		playedMovies = res.TotalRecordCount
	}
	if res, err := jc.c.Items(ctx, url.Values{"IncludeItemTypes": {"Episode"}, "Recursive": {"true"}, "Filters": {"IsPlayed"}, "Limit": {"1"}, "EnableTotalRecordCount": {"true"}}); err == nil {
		playedEpisodes = res.TotalRecordCount
	}
	if res, err := jc.c.Resume(ctx, 200); err == nil {
		resumable = len(res.Items)
	}
	if res, err := jc.c.Items(ctx, url.Values{"IncludeItemTypes": {"Movie,Series,Episode"}, "Recursive": {"true"}, "Filters": {"IsFavorite"}, "Limit": {"1"}, "EnableTotalRecordCount": {"true"}}); err == nil {
		favorites = res.TotalRecordCount
	}
	var watches, watchlist int
	_ = s.store.DB.QueryRowContext(ctx, `SELECT COUNT(1) FROM watches WHERE user_id = ?`, u.ID).Scan(&watches)
	_ = s.store.DB.QueryRowContext(ctx, `SELECT COUNT(1) FROM watchlist WHERE user_id = ?`, u.ID).Scan(&watchlist)

	writeJSON(w, http.StatusOK, map[string]any{
		"ready":              true,
		"connected_jellyfin": true,
		"movies_dir":         s.cfg.MoviesDir,
		"shows_dir":          s.cfg.ShowsDir,
		"played_movies":      playedMovies,
		"played_episodes":    playedEpisodes,
		"resumable":          resumable,
		"favorites":          favorites,
		"watches":            watches,
		"watchlist":          watchlist,
	})
}

func (s *Server) handleMigrateJellyfin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	if !s.nativeAvailable() {
		writeErr(w, http.StatusConflict, "the built-in Pocket library requires MOVIES_DIR or SHOWS_DIR to be configured")
		return
	}

	var in struct {
		URL      string `json:"url"`
		Username string `json:"username"`
		Password string `json:"password"`
		Scan     *bool  `json:"scan"`
	}
	_ = decode(r, &in)

	var src watchClient
	in.URL = strings.TrimRight(strings.TrimSpace(in.URL), "/")
	in.Username = strings.TrimSpace(in.Username)
	if in.URL != "" || in.Username != "" || in.Password != "" {
		base := firstNonEmpty(in.URL, s.cfg.JellyfinURL)
		if base == "" {
			writeErr(w, http.StatusBadRequest, "enter your Jellyfin server address")
			return
		}
		if err := validServerURL(base); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if in.Username == "" || in.Password == "" {
			writeErr(w, http.StatusBadRequest, "enter your Jellyfin username and password")
			return
		}
		cl := jellyfin.New(base, "", "", "pocket-watch-migrate")
		cl.Version = Version
		res, err := cl.AuthenticateByName(ctx, in.Username, in.Password)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "could not connect to Jellyfin: "+err.Error())
			return
		}
		cl.Token, cl.UserID = res.AccessToken, res.User.ID
		defer func() { _ = cl.Logout(context.Background()) }()
		src = cl
	} else {
		jc, err := s.jfFor(ctx, u)
		if err != nil || jc.native {
			writeErr(w, http.StatusBadRequest, "enter your Jellyfin address, username and password to import from it")
			return
		}
		src = jc.c
	}

	// 1. Ensure native_items is scanned from MOVIES_DIR / SHOWS_DIR.
	doScan := s.store.NativeItemCount(ctx) == 0
	if in.Scan != nil {
		doScan = *in.Scan
	}
	if doScan {
		if _, err := s.native.Scan(ctx); err != nil {
			writeErr(w, http.StatusInternalServerError, "media scan failed: "+err.Error())
			return
		}
	}

	// 2. Build lookup indexes over native_items.
	allNative, err := s.store.AllNativeMedia(ctx)
	if err != nil {
		s.fail(w, err, "load native media")
		return
	}
	idx := buildNativeMatcher(allNative)

	// 3. Pull all Movies, Series and Episodes from Jellyfin with user data.
	jfItems, err := fetchAllJellyfinState(ctx, src)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "could not read library state from Jellyfin: "+err.Error())
		return
	}

	// Build Jellyfin series ID -> native series ID map first.
	seriesMap := map[string]string{}
	itemMap := map[string]string{}
	for _, it := range jfItems {
		if it.Type != "Series" {
			continue
		}
		if nid := idx.matchSeries(it); nid != "" {
			seriesMap[it.ID] = nid
			itemMap[it.ID] = nid
		}
	}

	var playedMoved, resumeMoved, favMoved, matched, unmatched int
	for _, it := range jfItems {
		var nid string
		switch it.Type {
		case "Movie":
			nid = idx.matchMovie(it)
		case "Series":
			nid = seriesMap[it.ID]
		case "Episode":
			nid = idx.matchEpisode(it, seriesMap[it.SeriesID])
		default:
			continue
		}
		if nid == "" {
			if it.UserData != nil && (it.UserData.Played || it.UserData.PlaybackPositionTicks > 0 || it.UserData.IsFavorite) {
				unmatched++
			}
			continue
		}
		itemMap[it.ID] = nid
		ud := it.UserData
		if ud == nil || (!ud.Played && ud.PlaybackPositionTicks == 0 && !ud.IsFavorite && ud.PlayCount == 0) {
			continue
		}
		matched++
		cur := s.store.GetNativeUserData(ctx, u.ID, nid)
		if ud.Played {
			cur.Played = true
			if ud.PlayCount > cur.PlayCount {
				cur.PlayCount = ud.PlayCount
			}
			if cur.PlayCount == 0 {
				cur.PlayCount = 1
			}
			playedMoved++
		}
		if ud.PlaybackPositionTicks > 0 && !ud.Played {
			cur.PositionTicks = ud.PlaybackPositionTicks
			resumeMoved++
		}
		if ud.IsFavorite {
			cur.IsFavorite = true
			favMoved++
		}
		if ud.LastPlayedDate != "" && ud.LastPlayedDate > cur.LastPlayedDate {
			cur.LastPlayedDate = normTime(ud.LastPlayedDate)
		}
		_ = s.store.SaveNativeUserData(ctx, cur)
	}

	// 4. Relink existing Pocket Watch watches, watchlist & subtitle offsets to native IDs.
	relinked, _ := s.store.RelinkUserIDs(ctx, u.ID, itemMap, seriesMap)

	// 5. Switch this user to Pocket library (Jellyfin itself is untouched!).
	if err := s.store.SaveConnection(ctx, &store.Connection{UserID: u.ID, Kind: "native"}); err != nil {
		s.fail(w, err, "switch to pocket library")
		return
	}

	movies, series, episodes := s.store.NativeCounts(ctx)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"movies":           movies,
		"series":           series,
		"episodes":         episodes,
		"matched":          matched,
		"unmatched":        unmatched,
		"played_migrated":  playedMoved,
		"resume_migrated":  resumeMoved,
		"fav_migrated":     favMoved,
		"watches_relinked": relinked,
	})
}

func fetchAllJellyfinState(ctx context.Context, src watchClient) ([]jellyfin.Item, error) {
	var all []jellyfin.Item
	for start := 0; ; start += 500 {
		res, err := src.Items(ctx, url.Values{
			"IncludeItemTypes": {"Movie,Series,Episode"},
			"Recursive":        {"true"},
			"Fields":           {"ProviderIds,ProductionYear,PremiereDate"},
			"StartIndex":       {strconv.Itoa(start)},
			"Limit":            {"500"},
		})
		if err != nil {
			return nil, err
		}
		all = append(all, res.Items...)
		if len(res.Items) < 500 {
			break
		}
	}
	return all, nil
}

type nativeMatcher struct {
	movieTMDB   map[string]string
	movieIMDB   map[string]string
	movieTitle  map[string]string // normTitle|year -> id
	movieTitle0 map[string]string // normTitle -> id

	seriesTMDB   map[string]string
	seriesTVDB   map[string]string
	seriesIMDB   map[string]string
	seriesTitle  map[string]string
	seriesTitle0 map[string]string

	epBySeriesSE map[string]string // seriesID|S|E -> id
	epByNameSE   map[string]string // normSeries|S|E -> id
}

func buildNativeMatcher(items []store.NativeItem) *nativeMatcher {
	m := &nativeMatcher{
		movieTMDB:    map[string]string{},
		movieIMDB:    map[string]string{},
		movieTitle:   map[string]string{},
		movieTitle0:  map[string]string{},
		seriesTMDB:   map[string]string{},
		seriesTVDB:   map[string]string{},
		seriesIMDB:   map[string]string{},
		seriesTitle:  map[string]string{},
		seriesTitle0: map[string]string{},
		epBySeriesSE: map[string]string{},
		epByNameSE:   map[string]string{},
	}
	for _, it := range items {
		nt := normTitle(it.Name)
		switch it.Type {
		case "Movie":
			if it.TMDBID != "" {
				m.movieTMDB[it.TMDBID] = it.ID
			}
			if it.IMDBID != "" {
				m.movieIMDB[strings.ToLower(it.IMDBID)] = it.ID
			}
			if it.Year > 0 {
				m.movieTitle[nt+"|"+strconv.Itoa(it.Year)] = it.ID
			}
			m.movieTitle0[nt] = it.ID
		case "Series":
			if it.TMDBID != "" {
				m.seriesTMDB[it.TMDBID] = it.ID
			}
			if it.TVDBID != "" {
				m.seriesTVDB[it.TVDBID] = it.ID
			}
			if it.IMDBID != "" {
				m.seriesIMDB[strings.ToLower(it.IMDBID)] = it.ID
			}
			if it.Year > 0 {
				m.seriesTitle[nt+"|"+strconv.Itoa(it.Year)] = it.ID
			}
			m.seriesTitle0[nt] = it.ID
		case "Episode":
			if it.SeasonNum != nil && it.EpisodeNum != nil {
				se := strconv.Itoa(*it.SeasonNum) + "|" + strconv.Itoa(*it.EpisodeNum)
				if it.SeriesID != "" {
					m.epBySeriesSE[it.SeriesID+"|"+se] = it.ID
				}
				if it.SeriesName != "" {
					m.epByNameSE[normTitle(it.SeriesName)+"|"+se] = it.ID
				}
			}
		}
	}
	return m
}

func (m *nativeMatcher) matchMovie(it jellyfin.Item) string {
	if p := it.ProviderIDs; p != nil {
		if id := m.movieTMDB[p["Tmdb"]]; id != "" {
			return id
		}
		if id := m.movieIMDB[strings.ToLower(p["Imdb"])]; id != "" {
			return id
		}
	}
	nt := normTitle(it.Name)
	if it.ProductionYear > 0 {
		if id := m.movieTitle[nt+"|"+strconv.Itoa(it.ProductionYear)]; id != "" {
			return id
		}
	}
	return m.movieTitle0[nt]
}

func (m *nativeMatcher) matchSeries(it jellyfin.Item) string {
	if p := it.ProviderIDs; p != nil {
		if id := m.seriesTMDB[p["Tmdb"]]; id != "" {
			return id
		}
		if id := m.seriesTVDB[p["Tvdb"]]; id != "" {
			return id
		}
		if id := m.seriesIMDB[strings.ToLower(p["Imdb"])]; id != "" {
			return id
		}
	}
	nt := normTitle(it.Name)
	if it.ProductionYear > 0 {
		if id := m.seriesTitle[nt+"|"+strconv.Itoa(it.ProductionYear)]; id != "" {
			return id
		}
	}
	return m.seriesTitle0[nt]
}

func (m *nativeMatcher) matchEpisode(it jellyfin.Item, nativeSeriesID string) string {
	if it.ParentIndexNumber == nil || it.IndexNumber == nil {
		return ""
	}
	se := strconv.Itoa(*it.ParentIndexNumber) + "|" + strconv.Itoa(*it.IndexNumber)
	if nativeSeriesID != "" {
		if id := m.epBySeriesSE[nativeSeriesID+"|"+se]; id != "" {
			return id
		}
	}
	if it.SeriesName != "" {
		if id := m.epByNameSE[normTitle(it.SeriesName)+"|"+se]; id != "" {
			return id
		}
	}
	return ""
}

func normTitle(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}
