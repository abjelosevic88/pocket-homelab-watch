package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/abjelosevic88/pocket-homelab-watch/internal/jellyfin"
	"github.com/abjelosevic88/pocket-homelab-watch/internal/store"
)

// Virtual library view IDs returned to Jellyfin TV/mobile clients (Wholphin, Pocket Homelab, Infuse, Swiftfin).
const (
	nativeMoviesViewID = "11111111111111111111111111111111"
	nativeShowsViewID  = "22222222222222222222222222222222"
)

var (
	reGWUserItems   = regexp.MustCompile(`(?i)^/Users/([^/]+)/(Items|Views|PlayedItems|FavoriteItems)(?:/([^/]+))?(/Resume|/Latest)?$`)
	reGWItemsID     = regexp.MustCompile(`(?i)^/Items/([^/]+)(?:/(Images|Similar|PlaybackInfo)(?:/([^/]+)(?:/([^/]+))?)?)?$`)
	reGWShows       = regexp.MustCompile(`(?i)^/Shows/([^/]+)/(Seasons|Episodes)$`)
	reGWUserPlayed  = regexp.MustCompile(`(?i)^/(UserPlayedItems|UserFavoriteItems)/([^/]+)$`)
	reGWUserData    = regexp.MustCompile(`(?i)^/UserItems/([^/]+)/UserData$`)
	reGWVideoStream = regexp.MustCompile(`(?i)^/Videos/([^/]+)/stream(?:\.[a-z0-9]+)?$`)
	reGWVideoHLS    = regexp.MustCompile(`(?i)^/Videos/([^/]+)/hls/([^/]+)/([^/]+)$`)
	reGWVideoSubs   = regexp.MustCompile(`(?i)^/Videos/([^/]+)/([^/]+)/Subtitles/(\d+)/[^/]+/Stream\.([a-z0-9]+)$`)
	reGWMediaSegs   = regexp.MustCompile(`(?i)^/MediaSegments/([^/]+)$`)
)

// handleGatewayPublic handles unauthenticated Jellyfin discovery & password login endpoints
// (/jellyfin/System/Info/Public, /jellyfin/Users/AuthenticateByName, /jellyfin/Branding/Configuration)
// so TV & phone Jellyfin clients (Wholphin, Swiftfin, Infuse) can connect directly to Pocket Watch.
func (s *Server) handleGatewayPublic(w http.ResponseWriter, r *http.Request, path string) bool {
	ctx := r.Context()
	if r.Method == http.MethodGet && strings.EqualFold(path, "/System/Info/Public") {
		if !s.nativeAvailable() {
			return false
		}
		st, _ := s.store.GetSettings(ctx, 0)
		name := st.Title
		if name == "" {
			name = "Pocket Watch"
		}
		localAddr := s.cfg.BaseURL
		if localAddr != "" {
			localAddr = strings.TrimRight(localAddr, "/") + "/jellyfin"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"LocalAddress":           localAddr,
			"ServerName":             name,
			"Version":                "10.10.7",
			"ProductName":            "Pocket Watch",
			"OperatingSystem":        "Linux",
			"Id":                     store.NativeID("pocket-watch-server", s.cfg.DataDir),
			"StartupWizardCompleted": true,
		})
		return true
	}
	if (r.Method == http.MethodGet || r.Method == http.MethodPost) && strings.EqualFold(path, "/System/Ping") {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`"Jellyfin Server"`))
		return true
	}
	if r.Method == http.MethodGet && strings.EqualFold(path, "/Users/Public") {
		writeJSON(w, http.StatusOK, []any{})
		return true
	}
	if r.Method == http.MethodGet && strings.EqualFold(path, "/QuickConnect/Enabled") {
		writeJSON(w, http.StatusOK, false)
		return true
	}
	if r.Method == http.MethodGet && strings.EqualFold(path, "/Branding/Configuration") {
		writeJSON(w, http.StatusOK, map[string]any{"LoginDisclaimer": "", "CustomCss": "", "SplashscreenEnabled": false})
		return true
	}
	if r.Method == http.MethodPost && strings.EqualFold(path, "/Users/AuthenticateByName") {
		if !s.nativeAvailable() {
			return false
		}
		var in struct {
			Username string `json:"Username"`
			Pw       string `json:"Pw"`
		}
		if err := decode(r, &in); err != nil {
			gatewayError(w, http.StatusBadRequest, "invalid json")
			return true
		}
		u, err := s.authenticateJellyfinLogin(ctx, strings.TrimSpace(in.Username), in.Pw)
		if err != nil || u == nil {
			gatewayError(w, http.StatusUnauthorized, "invalid username or password")
			return true
		}
		// Mint a personal Pocket Watch API token for this Jellyfin client.
		plain, _, err := s.store.CreateAPIToken(ctx, u.ID, "Jellyfin client")
		if err != nil {
			gatewayError(w, http.StatusInternalServerError, "could not create client token")
			return true
		}
		jfUID := nativeUserUUID(u.ID)
		serverID := store.NativeID("pocket-watch-server", s.cfg.DataDir)
		writeJSON(w, http.StatusOK, map[string]any{
			"User": map[string]any{
				"Id":       jfUID,
				"Name":     firstNonEmpty(u.Name, u.Email),
				"ServerId": serverID,
				"Policy": map[string]any{
					"IsAdministrator": u.Role == "admin",
					"IsDisabled":      false,
				},
			},
			"SessionInfo": map[string]any{
				"Id":       store.RandomToken(12),
				"UserId":   jfUID,
				"UserName": firstNonEmpty(u.Name, u.Email),
				"Client":   "Jellyfin Client",
			},
			"AccessToken": plain,
			"ServerId":    serverID,
		})
		return true
	}
	return false
}

func (s *Server) authenticateJellyfinLogin(ctx context.Context, ident, pw string) (*store.User, error) {
	if ident == "" || pw == "" {
		return nil, store.ErrNotFound
	}
	u, err := s.store.GetUserByEmail(ctx, strings.ToLower(ident))
	if err != nil {
		// Also allow signing in by display name (case-insensitive).
		users, lerr := s.store.ListUsers(ctx)
		if lerr != nil {
			return nil, store.ErrNotFound
		}
		for i := range users {
			if strings.EqualFold(users[i].Name, ident) {
				u = &users[i]
				break
			}
		}
	}
	if u == nil || u.PasswordHash == "" {
		return nil, store.ErrNotFound
	}
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(pw)) != nil {
		return nil, store.ErrNotFound
	}
	return u, nil
}

// handleNativeGateway answers /jellyfin/* directly from Pocket Watch's built-in library
// for Pocket Homelab iOS/Mac, Wholphin (Android TV), Infuse, Swiftfin, and *arr refreshes.
func (s *Server) handleNativeGateway(w http.ResponseWriter, r *http.Request, u *store.User, jc *jfConn, tok, path string) {
	ctx := r.Context()
	q := r.URL.Query()
	nb := jc.c

	// ---- System info ----
	if r.Method == http.MethodGet && (strings.EqualFold(path, "/System/Info") || strings.EqualFold(path, "/System/Info/Public")) {
		pub, _ := nb.Public(ctx)
		localAddr := s.cfg.BaseURL
		if localAddr != "" {
			localAddr = strings.TrimRight(localAddr, "/") + "/jellyfin"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"Id":                     pub.ID,
			"LocalAddress":           localAddr,
			"ServerName":             pub.ServerName,
			"Version":                "10.10.7",
			"ProductName":            "Pocket Watch",
			"OperatingSystem":        "Linux",
			"StartupWizardCompleted": true,
		})
		return
	}
	if (r.Method == http.MethodGet || r.Method == http.MethodPost) && strings.EqualFold(path, "/System/Ping") {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`"Jellyfin Server"`))
		return
	}
	if r.Method == http.MethodGet && strings.EqualFold(path, "/System/Endpoint") {
		writeJSON(w, http.StatusOK, map[string]any{"IsLocal": true, "IsInNetwork": true})
		return
	}
	if r.Method == http.MethodGet && strings.EqualFold(path, "/QuickConnect/Enabled") {
		writeJSON(w, http.StatusOK, false)
		return
	}
	if strings.HasPrefix(strings.ToLower(path), "/displaypreferences/") {
		if r.Method == http.MethodGet {
			id := strings.TrimPrefix(path, "/DisplayPreferences/")
			writeJSON(w, http.StatusOK, map[string]any{"Id": id, "Client": q.Get("client"), "CustomPrefs": map[string]string{}})
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method == http.MethodPost && (strings.EqualFold(path, "/Sessions/Capabilities") || strings.EqualFold(path, "/Sessions/Capabilities/Full") || strings.EqualFold(path, "/Sessions/Logout")) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method == http.MethodGet && strings.EqualFold(path, "/Playback/BitrateTest") {
		sz, _ := strconv.Atoi(q.Get("Size"))
		if sz <= 0 || sz > 10<<20 {
			sz = 100000
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(make([]byte, sz))
		return
	}
	if r.Method == http.MethodGet && (strings.EqualFold(path, "/Movies/Recommendations") || strings.EqualFold(path, "/Localization/Options") || strings.EqualFold(path, "/Plugins")) {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	if r.Method == http.MethodGet && strings.HasSuffix(strings.ToLower(path), "/specialfeatures") || strings.HasSuffix(strings.ToLower(path), "/localtrailers") {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	if r.Method == http.MethodGet && (strings.HasSuffix(strings.ToLower(path), "/thememedia") || strings.HasSuffix(strings.ToLower(path), "/themesongs") || strings.HasSuffix(strings.ToLower(path), "/themevideos") || strings.HasSuffix(strings.ToLower(path), "/intros")) {
		writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0})
		return
	}

	// ---- Users ----
	if r.Method == http.MethodGet && (strings.EqualFold(path, "/Users") || strings.EqualFold(path, "/Users/Me")) {
		me, _ := nb.Me(ctx)
		if strings.EqualFold(path, "/Users") {
			writeJSON(w, http.StatusOK, []any{me})
		} else {
			writeJSON(w, http.StatusOK, me)
		}
		return
	}
	if r.Method == http.MethodGet && strings.HasPrefix(strings.ToLower(path), "/users/") && strings.Count(strings.Trim(path, "/"), "/") == 1 {
		me, _ := nb.Me(ctx)
		writeJSON(w, http.StatusOK, me)
		return
	}

	// ---- User views (Films / Shows folders) ----
	if r.Method == http.MethodGet && strings.EqualFold(path, "/UserViews") {
		s.writeNativeViews(w)
		return
	}
	if m := reGWUserItems.FindStringSubmatch(path); m != nil {
		sub := strings.ToLower(m[2])
		itemID := m[3]
		tail := strings.ToLower(m[4])
		switch sub {
		case "views":
			s.writeNativeViews(w)
			return
		case "items":
			switch {
			case tail == "/resume":
				lim, _ := strconv.Atoi(q.Get("Limit"))
				if lim <= 0 {
					lim = 20
				}
				res, err := nb.Resume(ctx, lim)
				if err != nil {
					gatewayError(w, http.StatusInternalServerError, err.Error())
					return
				}
				writeJSON(w, http.StatusOK, res)
				return
			case tail == "/latest":
				lim, _ := strconv.Atoi(q.Get("Limit"))
				if lim <= 0 {
					lim = 20
				}
				typ := q.Get("IncludeItemTypes")
				if typ == "" && q.Get("ParentId") == nativeShowsViewID {
					typ = "Episode"
				}
				res, err := nb.Latest(ctx, typ, lim)
				if err != nil {
					gatewayError(w, http.StatusInternalServerError, err.Error())
					return
				}
				writeJSON(w, http.StatusOK, res)
				return
			case itemID != "":
				it, err := nb.Item(ctx, itemID)
				if err != nil {
					gatewayError(w, http.StatusNotFound, "not found")
					return
				}
				writeJSON(w, http.StatusOK, it)
				return
			default:
				res, err := nb.Items(ctx, q)
				if err != nil {
					gatewayError(w, http.StatusInternalServerError, err.Error())
					return
				}
				writeJSON(w, http.StatusOK, res)
				return
			}
		case "playeditems":
			if itemID != "" {
				_ = nb.SetPlayed(ctx, itemID, r.Method == http.MethodPost)
				it, _ := nb.Item(ctx, itemID)
				if it != nil && it.UserData != nil {
					writeJSON(w, http.StatusOK, it.UserData)
					return
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
		case "favoriteitems":
			if itemID != "" {
				_ = nb.SetFavorite(ctx, itemID, r.Method == http.MethodPost)
				it, _ := nb.Item(ctx, itemID)
				if it != nil && it.UserData != nil {
					writeJSON(w, http.StatusOK, it.UserData)
					return
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
	}

	// ---- Items collection endpoints ----
	if r.Method == http.MethodGet {
		switch strings.ToLower(path) {
		case "/items":
			res, err := nb.Items(ctx, q)
			if err != nil {
				gatewayError(w, http.StatusInternalServerError, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		case "/items/counts":
			res, _ := nb.Counts(ctx)
			writeJSON(w, http.StatusOK, res)
			return
		case "/items/latest":
			lim, _ := strconv.Atoi(q.Get("Limit"))
			if lim <= 0 {
				lim = 20
			}
			typ := q.Get("IncludeItemTypes")
			if typ == "" && q.Get("ParentId") == nativeShowsViewID {
				typ = "Episode"
			}
			res, err := nb.Latest(ctx, typ, lim)
			if err != nil {
				gatewayError(w, http.StatusInternalServerError, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		case "/useritems/resume":
			lim, _ := strconv.Atoi(q.Get("Limit"))
			if lim <= 0 {
				lim = 20
			}
			res, _ := nb.Resume(ctx, lim)
			writeJSON(w, http.StatusOK, res)
			return
		case "/shows/nextup":
			lim, _ := strconv.Atoi(q.Get("Limit"))
			if lim <= 0 {
				lim = 20
			}
			res, _ := nb.NextUp(ctx, q.Get("SeriesId"), lim, strings.EqualFold(q.Get("EnableRewatching"), "true"))
			writeJSON(w, http.StatusOK, res)
			return
		case "/genres":
			res, _ := nb.Genres(ctx, q.Get("IncludeItemTypes"))
			writeJSON(w, http.StatusOK, res)
			return
		case "/persons":
			pq := url.Values{"IncludeItemTypes": {"Person"}, "SearchTerm": {q.Get("SearchTerm")}, "Limit": {q.Get("Limit")}}
			res, _ := nb.Items(ctx, pq)
			writeJSON(w, http.StatusOK, res)
			return
		case "/search/hints":
			term := q.Get("SearchTerm")
			res, _ := nb.Items(ctx, url.Values{"SearchTerm": {term}, "IncludeItemTypes": {"Movie,Series,Episode"}, "Limit": {"24"}})
			var hints []map[string]any
			if res != nil {
				for _, it := range res.Items {
					hints = append(hints, map[string]any{
						"ItemId":         it.ID,
						"Id":             it.ID,
						"Name":           it.Name,
						"Type":           it.Type,
						"ProductionYear": it.ProductionYear,
						"Series":         it.SeriesName,
						"PrimaryImageTag": func() string {
							if it.ImageTags != nil {
								return it.ImageTags["Primary"]
							}
							return ""
						}(),
					})
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{"SearchHints": nz(hints), "TotalRecordCount": len(hints)})
			return
		case "/sessions":
			active := s.nativeSess.active(u.ID, 5*time.Minute)
			out := make([]map[string]any, 0, len(active))
			for _, sess := range active {
				row := map[string]any{
					"Id":               sess.SessionID,
					"UserId":           nativeUserUUID(sess.UserID),
					"UserName":         sess.UserName,
					"Client":           sess.ClientName,
					"DeviceName":       firstNonEmpty(sess.DeviceName, sess.ClientName),
					"LastActivityDate": sess.UpdatedAt.UTC().Format(time.RFC3339),
					"PlayState": map[string]any{
						"PositionTicks": sess.Position,
						"IsPaused":      sess.IsPaused,
						"CanSeek":       true,
					},
				}
				if it, err := nb.Item(ctx, sess.ItemID); err == nil {
					row["NowPlayingItem"] = it
				}
				out = append(out, row)
			}
			writeJSON(w, http.StatusOK, out)
			return
		}
	}

	// ---- Shows/{id}/Seasons | Episodes ----
	if m := reGWShows.FindStringSubmatch(path); m != nil && r.Method == http.MethodGet {
		if strings.EqualFold(m[2], "Seasons") {
			res, _ := nb.Seasons(ctx, m[1])
			writeJSON(w, http.StatusOK, res)
			return
		}
		res, _ := nb.Episodes(ctx, m[1], q.Get("SeasonId"))
		writeJSON(w, http.StatusOK, res)
		return
	}

	// ---- Items/{id}, Images, Similar, PlaybackInfo ----
	if m := reGWItemsID.FindStringSubmatch(path); m != nil {
		id, action, subType := m[1], strings.ToLower(m[2]), m[3]
		switch action {
		case "":
			if r.Method == http.MethodGet {
				it, err := nb.Item(ctx, id)
				if err != nil {
					gatewayError(w, http.StatusNotFound, "not found")
					return
				}
				writeJSON(w, http.StatusOK, it)
				return
			}
		case "images":
			if !s.native.ServeImage(w, r, id, subType) {
				http.NotFound(w, r)
			}
			return
		case "similar":
			lim, _ := strconv.Atoi(q.Get("Limit"))
			res, _ := nb.Similar(ctx, id, lim)
			writeJSON(w, http.StatusOK, res)
			return
		case "playbackinfo":
			var body map[string]any
			if r.Method == http.MethodPost {
				_ = json.NewDecoder(r.Body).Decode(&body)
			}
			if body == nil {
				body = map[string]any{}
			}
			pi, err := nb.PlaybackInfo(ctx, id, body)
			if err != nil {
				gatewayError(w, http.StatusNotFound, err.Error())
				return
			}
			// Append the client's token onto TranscodingUrl / Subtitle DeliveryUrl so media players
			// that follow URLs directly authenticate cleanly!
			for i := range pi.MediaSources {
				if pi.MediaSources[i].TranscodingURL != "" {
					sep := "?"
					if strings.Contains(pi.MediaSources[i].TranscodingURL, "?") {
						sep = "&"
					}
					pi.MediaSources[i].TranscodingURL += sep + "api_key=" + url.QueryEscape(tok)
				}
				for j := range pi.MediaSources[i].MediaStreams {
					if pi.MediaSources[i].MediaStreams[j].DeliveryURL != "" {
						pi.MediaSources[i].MediaStreams[j].DeliveryURL += "?api_key=" + url.QueryEscape(tok)
					}
				}
			}
			writeJSON(w, http.StatusOK, pi)
			return
		}
	}

	// ---- Video stream / HLS / Subtitles ----
	if m := reGWVideoStream.FindStringSubmatch(path); m != nil && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		if err := s.native.ServeDirectStream(w, r, m[1]); err != nil {
			http.NotFound(w, r)
		}
		return
	}
	if m := reGWVideoHLS.FindStringSubmatch(path); m != nil && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		s.native.ServeHLS(w, r, m[2], m[3])
		return
	}
	if m := reGWVideoSubs.FindStringSubmatch(path); m != nil && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		idx, _ := strconv.Atoi(m[3])
		if err := s.native.ServeSubtitle(w, r, m[1], idx, m[4]); err != nil {
			http.NotFound(w, r)
		}
		return
	}
	if m := reGWMediaSegs.FindStringSubmatch(path); m != nil && r.Method == http.MethodGet {
		segs, _ := nb.Segments(ctx, m[1])
		writeJSON(w, http.StatusOK, map[string]any{"Items": nz(segs), "TotalRecordCount": len(segs)})
		return
	}

	// ---- Played / Favorite / UserData ----
	if m := reGWUserPlayed.FindStringSubmatch(path); m != nil {
		if strings.EqualFold(m[1], "UserPlayedItems") {
			_ = nb.SetPlayed(ctx, m[2], r.Method == http.MethodPost)
		} else {
			_ = nb.SetFavorite(ctx, m[2], r.Method == http.MethodPost)
		}
		if it, err := nb.Item(ctx, m[2]); err == nil && it.UserData != nil {
			writeJSON(w, http.StatusOK, it.UserData)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if m := reGWUserData.FindStringSubmatch(path); m != nil && r.Method == http.MethodPost {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		_ = nb.SaveUserData(ctx, m[1], body)
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// ---- Playback reporting & encoding cleanup ----
	low := strings.ToLower(path)
	if strings.HasPrefix(low, "/sessions/playing") && r.Method == http.MethodPost {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		kind := ""
		switch low {
		case "/sessions/playing/progress":
			kind = "Progress"
		case "/sessions/playing/stopped":
			kind = "Stopped"
		}
		_ = nb.Report(ctx, kind, body)
		// Also update Pocket Watch's own watch history on stop or completion from external TV apps (Wholphin)!
		if itemID, _ := body["ItemId"].(string); itemID != "" {
			if it, err := nb.Item(ctx, itemID); err == nil && (it.Type == "Movie" || it.Type == "Episode") {
				pos := int(anyInt64(body["PositionTicks"]) / jellyfin.Ticks)
				rt := int(it.RunTimeTicks / jellyfin.Ticks)
				done := rt > 0 && pos*100 >= rt*90
				if kind == "Stopped" && (pos >= 60 || done) {
					x := watchFromItem(it, store.Now(), "pocket")
					x.Position, x.Seconds, x.Completed = pos, pos, done
					x.Device = "TV / Jellyfin app"
					_, _ = s.store.UpsertWatch(ctx, u.ID, &x)
				}
			}
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if strings.EqualFold(path, "/Videos/ActiveEncodings") && r.Method == http.MethodDelete {
		_ = nb.StopEncoding(ctx, q.Get("playSessionId"))
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if strings.EqualFold(path, "/Library/Refresh") && r.Method == http.MethodPost {
		_ = nb.ScanLibrary(ctx)
		w.WriteHeader(http.StatusNoContent)
		return
	}

	gatewayError(w, http.StatusNotFound, "unsupported endpoint on built-in Pocket library")
}

func (s *Server) writeNativeViews(w http.ResponseWriter) {
	items := []jellyfin.Item{
		{ID: nativeMoviesViewID, Name: "Movies", SortName: "Movies", Type: "CollectionFolder", CollectionType: "movies", IsFolder: true},
		{ID: nativeShowsViewID, Name: "Shows", SortName: "Shows", Type: "CollectionFolder", CollectionType: "tvshows", IsFolder: true},
	}
	writeJSON(w, http.StatusOK, jellyfin.Items{Items: items, TotalRecordCount: len(items)})
}
