package server

import (
	"context"
	"encoding/json"
	"io"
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
	nativeMoviesViewID      = "11111111111111111111111111111111"
	nativeShowsViewID       = "22222222222222222222222222222222"
	nativeCollectionsViewID = "33333333333333333333333333333333"
	nativePlaylistsViewID   = "44444444444444444444444444444444"
)

var (
	reGWUserItems      = regexp.MustCompile(`(?i)^/Users/([^/]+)/(Items|Views|PlayedItems|FavoriteItems)(?:/([^/]+))?(/Resume|/Latest)?$`)
	reGWItemsID        = regexp.MustCompile(`(?i)^/Items/([^/]+)(?:/(Images|Similar|PlaybackInfo)(?:/([^/]+)(?:/([^/]+))?)?)?$`)
	reGWShows          = regexp.MustCompile(`(?i)^/Shows/([^/]+)/(Seasons|Episodes)$`)
	reGWUserPlayed     = regexp.MustCompile(`(?i)^/(UserPlayedItems|UserFavoriteItems)/([^/]+)$`)
	reGWUserData       = regexp.MustCompile(`(?i)^/UserItems/([^/]+)/UserData$`)
	reGWVideoStream    = regexp.MustCompile(`(?i)^/Videos/([^/]+)/stream(?:\.[a-z0-9]+)?$`)
	reGWVideoHLS       = regexp.MustCompile(`(?i)^/Videos/([^/]+)/hls/([^/]+)/([^/]+)$`)
	reGWVideoSubs      = regexp.MustCompile(`(?i)^/Videos/([^/]+)/([^/]+)/Subtitles/(\d+)/(?:[^/]+/)?Stream\.([a-z0-9]+)$`)
	reGWVideoTrickplay = regexp.MustCompile(`(?i)^/Videos/([^/]+)/Trickplay/(\d+)/(\d+)\.jpg$`)
	reGWMediaSegs      = regexp.MustCompile(`(?i)^/MediaSegments/([^/]+)$`)
	reGWPlaylistItems  = regexp.MustCompile(`(?i)^/Playlists/([^/]+)/Items$`)
	reGWCollectionItem = regexp.MustCompile(`(?i)^/Collections/([^/]+)/Items$`)
)

// normUUID strips dashes from 36-char Jellyfin UUIDs (jellyfin-sdk-kotlin / Wholphin)
// so both hyphenated and 32-hex IDs resolve identically against our SQLite store.
func normUUID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) == 36 && id[8] == '-' && id[13] == '-' && id[18] == '-' && id[23] == '-' {
		return strings.ToLower(strings.ReplaceAll(id, "-", ""))
	}
	return id
}

var canonicalGatewayQueryKeys = map[string]string{
	"parentid":            "ParentId",
	"seriesid":            "SeriesId",
	"seasonid":            "SeasonId",
	"userid":              "UserId",
	"ids":                 "Ids",
	"personids":           "PersonIds",
	"excludeitemids":      "ExcludeItemIds",
	"includeitemtypes":    "IncludeItemTypes",
	"excludeitemtypes":    "ExcludeItemTypes",
	"mediatypes":          "MediaTypes",
	"genres":              "Genres",
	"genreids":            "GenreIds",
	"studios":             "Studios",
	"studioids":           "StudioIds",
	"years":               "Years",
	"filters":             "Filters",
	"imagetypes":          "ImageTypes",
	"searchterm":          "SearchTerm",
	"namestartswith":      "NameStartsWith",
	"namelessthan":        "NameLessThan",
	"sortby":              "SortBy",
	"sortorder":           "SortOrder",
	"startindex":          "StartIndex",
	"limit":               "Limit",
	"recursive":           "Recursive",
	"enablerewatching":    "EnableRewatching",
	"playsessionid":       "PlaySessionId",
	"mediasourceid":       "MediaSourceId",
	"audiostreamindex":    "AudioStreamIndex",
	"subtitlestreamindex": "SubtitleStreamIndex",
	"maxstreamingbitrate": "MaxStreamingBitrate",
	"name":                "Name",
	"entryids":            "entryIds",
	"code":                "code",
	"secret":              "secret",
	"size":                "Size",
	"client":              "client",
}

func normQueryUUIDs(q url.Values) url.Values {
	out := make(url.Values, len(q))
	for k, vs := range q {
		lk := strings.ToLower(k)
		ck := k
		if mapped, ok := canonicalGatewayQueryKeys[lk]; ok {
			ck = mapped
		}
		isUUID := lk == "parentid" || lk == "seriesid" || lk == "seasonid" || lk == "userid" || lk == "ids" || lk == "personids" || lk == "excludeitemids" || lk == "mediasourceid" || lk == "genreids" || lk == "studioids"
		// Join repeated parameters (e.g. includeItemTypes=Movie&includeItemTypes=Episode)
		// into comma-separated form so csvSet/splitCSV handles both styles seamlessly.
		var parts []string
		for _, v := range vs {
			for _, p := range strings.Split(v, ",") {
				p = strings.TrimSpace(p)
				if p == "" {
					continue
				}
				if isUUID {
					p = normUUID(p)
				}
				parts = append(parts, p)
			}
		}
		if len(parts) > 0 {
			out.Set(ck, strings.Join(parts, ","))
		} else {
			out[ck] = vs
		}
	}
	return out
}

// handleGatewayPublic handles unauthenticated Jellyfin discovery, artwork images
// (which Jellyfin Server serves [AllowAnonymous] for Android TV/Coil/Glide clients),
// Quick Connect, and password login endpoints.
func (s *Server) handleGatewayPublic(w http.ResponseWriter, r *http.Request, path string) bool {
	ctx := r.Context()
	// Jellyfin serves item artwork unauthenticated ([AllowAnonymous]); Android TV image
	// loaders (Coil/Glide in Wholphin) fetch /Items/{id}/Images/{type} without an auth header.
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && s.nativeAvailable() {
		if m := reGWItemsID.FindStringSubmatch(path); m != nil && strings.EqualFold(m[2], "Images") {
			id := normUUID(m[1])
			if strings.EqualFold(m[3], "Chapter") {
				idxStr := firstNonEmpty(m[4], queryParamCI(r.URL.Query(), "imageIndex"))
				idx, err := strconv.Atoi(idxStr)
				if err != nil || !s.native.ServeChapterImage(w, r, id, idx) {
					http.NotFound(w, r)
				}
				return true
			}
			if !s.serveNativeImagePublic(w, r, id, m[3]) {
				http.NotFound(w, r)
			}
			return true
		}
		// Wholphin/ExoPlayer fetches DirectPlay streams (/Videos/{id}/stream?static=true&playSessionId=...)
		// without an Authorization header, passing the 128-bit playSessionId minted by PlaybackInfo.
		if m := reGWVideoStream.FindStringSubmatch(path); m != nil {
			q := normQueryUUIDs(r.URL.Query())
			itemID := normUUID(m[1])
			if s.native.ValidDirectSession(q.Get("PlaySessionId"), itemID) {
				if err := s.native.ServeDirectStream(w, r, itemID); err != nil {
					http.NotFound(w, r)
				}
				return true
			}
		}
	}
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
			"ProductName":            "Jellyfin Server",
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
		writeJSON(w, http.StatusOK, s.nativeAvailable())
		return true
	}
	if (r.Method == http.MethodPost || r.Method == http.MethodGet) && strings.EqualFold(path, "/QuickConnect/Initiate") {
		if !s.nativeAvailable() {
			return false
		}
		entry := s.nativeQC.initiate(r)
		writeJSON(w, http.StatusOK, entry.toJSON())
		return true
	}
	if r.Method == http.MethodGet && strings.EqualFold(path, "/QuickConnect/Connect") {
		if !s.nativeAvailable() {
			return false
		}
		entry, ok := s.nativeQC.state(r.URL.Query().Get("secret"))
		if !ok {
			gatewayError(w, http.StatusNotFound, "quick connect request not found or expired")
			return true
		}
		writeJSON(w, http.StatusOK, entry.toJSON())
		return true
	}
	if r.Method == http.MethodPost && strings.EqualFold(path, "/Users/AuthenticateWithQuickConnect") {
		if !s.nativeAvailable() {
			return false
		}
		var in struct {
			Secret string `json:"Secret"`
		}
		if err := decode(r, &in); err != nil {
			gatewayError(w, http.StatusBadRequest, "invalid json")
			return true
		}
		entry, ok := s.nativeQC.consume(in.Secret)
		if !ok {
			gatewayError(w, http.StatusUnauthorized, "quick connect code not approved or expired")
			return true
		}
		u, err := s.store.GetUser(ctx, entry.UserID)
		if err != nil || u == nil {
			gatewayError(w, http.StatusUnauthorized, "user not found")
			return true
		}
		s.writeGatewayAuthResult(w, ctx, u, entry.AppName, entry.DeviceName)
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
		app, dev, _, _ := parseMediaBrowserHeader(r)
		s.writeGatewayAuthResult(w, ctx, u, app, dev)
		return true
	}
	return false
}

func gatewayISO6392(raw string) string {
	// Take the first language if comma-separated (e.g. "sr,en" -> "srp").
	s := strings.TrimSpace(strings.ToLower(strings.Split(raw, ",")[0]))
	if s == "" {
		return ""
	}
	m := map[string]string{
		"sr": "srp", "srp": "srp", "scc": "srp", "serbian": "srp",
		"hr": "hrv", "hrv": "hrv", "scr": "hrv", "croatian": "hrv",
		"bs": "bos", "bos": "bos", "bosnian": "bos",
		"sl": "slv", "slv": "slv", "slovenian": "slv",
		"mk": "mkd", "mkd": "mkd", "macedonian": "mkd",
		"en": "eng", "eng": "eng", "english": "eng",
		"de": "deu", "deu": "deu", "ger": "deu", "german": "deu",
		"fr": "fra", "fra": "fra", "fre": "fra", "french": "fra",
		"es": "spa", "spa": "spa", "spanish": "spa",
		"it": "ita", "ita": "ita", "italian": "ita",
		"pt": "por", "por": "por", "portuguese": "por",
		"nl": "nld", "nld": "nld", "dut": "nld", "dutch": "nld",
		"pl": "pol", "pol": "pol", "polish": "pol",
		"ru": "rus", "rus": "rus", "russian": "rus",
		"ja": "jpn", "jpn": "jpn", "japanese": "jpn",
		"ko": "kor", "kor": "kor", "korean": "kor",
		"zh": "zho", "zho": "zho", "chi": "zho", "chinese": "zho",
		"sv": "swe", "swe": "swe", "swedish": "swe",
		"no": "nor", "nor": "nor", "norwegian": "nor",
		"da": "dan", "dan": "dan", "danish": "dan",
		"fi": "fin", "fin": "fin", "finnish": "fin",
		"tr": "tur", "tur": "tur", "turkish": "tur",
		"ar": "ara", "ara": "ara", "arabic": "ara",
		"el": "ell", "ell": "ell", "gre": "ell", "greek": "ell",
		"hu": "hun", "hun": "hun", "hungarian": "hun",
		"cs": "ces", "ces": "ces", "cze": "ces", "czech": "ces",
		"ro": "ron", "ron": "ron", "rum": "ron", "romanian": "ron",
		"bg": "bul", "bul": "bul", "bulgarian": "bul",
		"uk": "ukr", "ukr": "ukr", "ukrainian": "ukr",
	}
	if iso, ok := m[s]; ok {
		return iso
	}
	return s
}

func (s *Server) gatewayUserDTO(ctx context.Context, u *store.User, serverID string) map[string]any {
	isAdmin := u.Role == "admin"
	st, _ := s.store.GetSettings(ctx, u.ID)
	subLang := gatewayISO6392(st.SubtitleLang)
	audioLang := gatewayISO6392(st.AudioLang)
	subMode := "Default"
	switch strings.ToLower(strings.TrimSpace(st.SubtitleMode)) {
	case "always":
		subMode = "Always"
	case "forced":
		subMode = "OnlyForced"
	case "off":
		subMode = "None"
	case "auto":
		if subLang != "" {
			subMode = "Smart"
		}
	}
	cfg := map[string]any{
		"PlayDefaultAudioTrack":      audioLang == "",
		"DisplayMissingEpisodes":     false,
		"GroupedFolders":             []string{},
		"SubtitleMode":               subMode,
		"DisplayCollectionsView":     true,
		"EnableLocalPassword":        false,
		"OrderedViews":               []string{},
		"LatestItemsExcludes":        []string{},
		"MyMediaExcludes":            []string{},
		"HidePlayedInLatest":         true,
		"RememberAudioSelections":    true,
		"RememberSubtitleSelections": true,
		"EnableNextEpisodeAutoPlay":  st.AutoplayNext,
	}
	if subLang != "" {
		cfg["SubtitleLanguagePreference"] = subLang
	}
	if audioLang != "" {
		cfg["AudioLanguagePreference"] = audioLang
	}
	return map[string]any{
		"Id":                        nativeUserUUID(u.ID),
		"Name":                      firstNonEmpty(u.Name, u.Email),
		"ServerId":                  serverID,
		"HasPassword":               u.PasswordHash != "",
		"HasConfiguredPassword":     u.PasswordHash != "",
		"HasConfiguredEasyPassword": false,
		"EnableAutoLogin":           false,
		"Configuration":             cfg,
		"Policy": map[string]any{
			"IsAdministrator":                 isAdmin,
			"IsHidden":                        false,
			"EnableCollectionManagement":      true,
			"EnableSubtitleManagement":        false,
			"EnableLyricManagement":           false,
			"IsDisabled":                      false,
			"EnableUserPreferenceAccess":      true,
			"EnableRemoteControlOfOtherUsers": false,
			"EnableSharedDeviceControl":       false,
			"EnableRemoteAccess":              true,
			"EnableLiveTvManagement":          false,
			"EnableLiveTvAccess":              false,
			"EnableMediaPlayback":             true,
			"EnableAudioPlaybackTranscoding":  true,
			"EnableVideoPlaybackTranscoding":  true,
			"EnablePlaybackRemuxing":          true,
			"ForceRemoteSourceTranscoding":    false,
			"EnableContentDeletion":           isAdmin,
			"EnableContentDownloading":        false,
			"EnableSyncTranscoding":           true,
			"EnableMediaConversion":           false,
			"EnableAllDevices":                true,
			"EnableAllChannels":               true,
			"EnableAllFolders":                true,
			"InvalidLoginAttemptCount":        0,
			"LoginAttemptsBeforeLockout":      -1,
			"MaxActiveSessions":               0,
			"EnablePublicSharing":             false,
			"RemoteClientBitrateLimit":        0,
			"AuthenticationProviderId":        "PocketWatch",
			"PasswordResetProviderId":         "PocketWatch",
			"SyncPlayAccess":                  "None",
		},
	}
}

func gatewaySessionDTO(sessionID string, u *store.User, appName, deviceName string, ts time.Time) map[string]any {
	now := ts.UTC().Format(time.RFC3339)
	return map[string]any{
		"Id":                    sessionID,
		"UserId":                nativeUserUUID(u.ID),
		"UserName":              firstNonEmpty(u.Name, u.Email),
		"Client":                firstNonEmpty(appName, "Jellyfin Client"),
		"DeviceName":            firstNonEmpty(deviceName, appName, "Jellyfin Client"),
		"PlayableMediaTypes":    []string{"Video"},
		"LastActivityDate":      now,
		"LastPlaybackCheckIn":   now,
		"IsActive":              true,
		"SupportsMediaControl":  false,
		"SupportsRemoteControl": false,
		"HasCustomDeviceName":   false,
		"SupportedCommands":     []string{},
	}
}

func (s *Server) writeGatewayAuthResult(w http.ResponseWriter, ctx context.Context, u *store.User, appName, deviceName string) {
	label := firstNonEmpty(appName, "Jellyfin client")
	if deviceName != "" && !strings.EqualFold(deviceName, label) {
		label += " (" + deviceName + ")"
	}
	plain, _, err := s.store.CreateAPIToken(ctx, u.ID, label)
	if err != nil {
		gatewayError(w, http.StatusInternalServerError, "could not create client token")
		return
	}
	serverID := store.NativeID("pocket-watch-server", s.cfg.DataDir)
	writeJSON(w, http.StatusOK, map[string]any{
		"User":        s.gatewayUserDTO(ctx, u, serverID),
		"SessionInfo": gatewaySessionDTO(store.RandomToken(12), u, appName, deviceName, time.Now()),
		"AccessToken": plain,
		"ServerId":    serverID,
	})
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
	q := normQueryUUIDs(r.URL.Query())
	app, dev, devID, _ := parseMediaBrowserHeader(r)
	clientKey := firstNonEmpty(devID, strings.TrimSpace(app+"|"+dev), r.UserAgent())
	nbTyped := &nativeBackend{
		s:          s,
		u:          u,
		account:    jc.user,
		clientKey:  clientKey,
		clientName: app,
		deviceName: dev,
	}
	var nb watchClient = nbTyped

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
			"ProductName":            "Jellyfin Server",
			"OperatingSystem":        "Linux",
			"StartupWizardCompleted": true,
			"HasPendingRestart":      false,
			"IsShuttingDown":         false,
			"SupportsLibraryMonitor": false,
			"WebSocketPortNumber":    8096,
			"CanSelfRestart":         false,
			"CanLaunchWebBrowser":    false,
			"HasUpdateAvailable":     false,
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
		writeJSON(w, http.StatusOK, true)
		return
	}
	if r.Method == http.MethodPost && strings.EqualFold(path, "/QuickConnect/Authorize") {
		code := strings.TrimSpace(q.Get("code"))
		if code == "" {
			var body struct {
				Code string `json:"Code"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			code = body.Code
		}
		if _, ok := s.nativeQC.authorize(code, u.ID); !ok {
			gatewayError(w, http.StatusNotFound, "quick connect code not found or expired")
			return
		}
		writeJSON(w, http.StatusOK, true)
		return
	}
	if strings.HasPrefix(strings.ToLower(path), "/displaypreferences/") {
		if r.Method == http.MethodGet {
			id := strings.TrimPrefix(path, "/DisplayPreferences/")
			writeJSON(w, http.StatusOK, map[string]any{
				"Id":                 id,
				"Client":             q.Get("client"),
				"RememberIndexing":   false,
				"PrimaryImageHeight": 250,
				"PrimaryImageWidth":  250,
				"CustomPrefs":        map[string]string{},
				"ScrollDirection":    "Horizontal",
				"ShowBackdrop":       true,
				"RememberSorting":    false,
				"SortOrder":          "Ascending",
				"ShowSidebar":        false,
			})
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
	if r.Method == http.MethodGet && (strings.EqualFold(path, "/UserImage") || strings.EqualFold(path, "/socket") || strings.EqualFold(path, "/wholphin/public")) {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodGet && (strings.EqualFold(path, "/Movies/Recommendations") || strings.EqualFold(path, "/Localization/Options") || strings.EqualFold(path, "/Plugins") || strings.EqualFold(path, "/ClientLog/Document")) {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	if r.Method == http.MethodPost && strings.EqualFold(path, "/ClientLog/Document") {
		writeJSON(w, http.StatusOK, map[string]string{"FileName": "client.log"})
		return
	}
	if r.Method == http.MethodGet && (strings.HasSuffix(strings.ToLower(path), "/specialfeatures") || strings.HasSuffix(strings.ToLower(path), "/localtrailers") || strings.HasSuffix(strings.ToLower(path), "/ancestors") || strings.HasSuffix(strings.ToLower(path), "/externalidinfos")) {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	if r.Method == http.MethodGet && strings.HasSuffix(strings.ToLower(path), "/thememedia") {
		empty := map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0}
		writeJSON(w, http.StatusOK, map[string]any{
			"ThemeVideosResult":     empty,
			"ThemeSongsResult":      empty,
			"SoundtrackSongsResult": empty,
		})
		return
	}
	if r.Method == http.MethodGet && (strings.HasSuffix(strings.ToLower(path), "/themesongs") || strings.HasSuffix(strings.ToLower(path), "/themevideos") || strings.HasSuffix(strings.ToLower(path), "/intros")) {
		writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
		return
	}
	if r.Method == http.MethodGet && strings.EqualFold(path, "/Items/Filters") {
		nbTyped := &nativeBackend{s: s, u: u, account: jc.user}
		writeJSON(w, http.StatusOK, nbTyped.filtersLegacy(ctx, q))
		return
	}
	if r.Method == http.MethodGet && strings.EqualFold(path, "/Items/Filters2") {
		nbTyped := &nativeBackend{s: s, u: u, account: jc.user}
		writeJSON(w, http.StatusOK, nbTyped.filters2(ctx, q))
		return
	}
	if r.Method == http.MethodGet && strings.EqualFold(path, "/Studios") {
		nbTyped := &nativeBackend{s: s, u: u, account: jc.user}
		res, _ := nbTyped.studios(ctx, q)
		writeJSON(w, http.StatusOK, res)
		return
	}
	if r.Method == http.MethodGet && strings.HasPrefix(strings.ToLower(path), "/studios/") {
		name, _ := url.PathUnescape(strings.TrimPrefix(path[len("/studios/"):], "/"))
		if name != "" {
			sid := store.NativeID("studio", name)
			writeJSON(w, http.StatusOK, jellyfin.Item{ID: sid, Name: name, SortName: name, Type: "Studio", MediaType: "Unknown", ImageTags: map[string]string{"Primary": "s1"}, UserData: &jellyfin.UserData{Key: sid, ItemID: sid}})
			return
		}
	}
	if r.Method == http.MethodGet && strings.HasPrefix(strings.ToLower(path), "/genres/") {
		name, _ := url.PathUnescape(strings.TrimPrefix(path[len("/genres/"):], "/"))
		if name != "" {
			gid := store.NativeID("genre", name)
			writeJSON(w, http.StatusOK, jellyfin.Item{ID: gid, Name: name, SortName: name, Type: "Genre", MediaType: "Unknown", ImageTags: map[string]string{"Primary": "g1"}, UserData: &jellyfin.UserData{Key: gid, ItemID: gid}})
			return
		}
	}
	if r.Method == http.MethodGet && (strings.EqualFold(path, "/Years") || strings.EqualFold(path, "/MusicGenres") || strings.EqualFold(path, "/Artists") || strings.EqualFold(path, "/Channels") || strings.EqualFold(path, "/LiveTv/Channels")) {
		writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
		return
	}
	if r.Method == http.MethodGet && strings.EqualFold(path, "/LiveTv/Info") {
		writeJSON(w, http.StatusOK, map[string]any{"Services": []any{}, "IsEnabled": false, "EnabledUsers": []string{}})
		return
	}

	// ---- Users ----
	serverID := store.NativeID("pocket-watch-server", s.cfg.DataDir)
	if r.Method == http.MethodGet && (strings.EqualFold(path, "/Users") || strings.EqualFold(path, "/Users/Me")) {
		dto := s.gatewayUserDTO(ctx, u, serverID)
		if strings.EqualFold(path, "/Users") {
			writeJSON(w, http.StatusOK, []any{dto})
		} else {
			writeJSON(w, http.StatusOK, dto)
		}
		return
	}
	if r.Method == http.MethodPost && (strings.EqualFold(path, "/Users/Configuration") || (strings.HasPrefix(strings.ToLower(path), "/users/") && strings.HasSuffix(strings.ToLower(path), "/configuration"))) {
		var body struct {
			AudioLanguagePreference    *string `json:"AudioLanguagePreference"`
			SubtitleLanguagePreference *string `json:"SubtitleLanguagePreference"`
			SubtitleMode               *string `json:"SubtitleMode"`
			EnableNextEpisodeAutoPlay  *bool   `json:"EnableNextEpisodeAutoPlay"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body) == nil {
			if cur, err := s.store.GetSettings(ctx, u.ID); err == nil {
				if body.AudioLanguagePreference != nil {
					cur.AudioLang = strings.TrimSpace(strings.ToLower(*body.AudioLanguagePreference))
				}
				if body.SubtitleLanguagePreference != nil {
					cur.SubtitleLang = strings.TrimSpace(strings.ToLower(*body.SubtitleLanguagePreference))
				}
				if body.SubtitleMode != nil {
					switch strings.ToLower(strings.TrimSpace(*body.SubtitleMode)) {
					case "always":
						cur.SubtitleMode = "always"
					case "onlyforced":
						cur.SubtitleMode = "forced"
					case "none":
						cur.SubtitleMode = "off"
					default:
						cur.SubtitleMode = "auto"
					}
				}
				if body.EnableNextEpisodeAutoPlay != nil {
					cur.AutoplayNext = *body.EnableNextEpisodeAutoPlay
				}
				_ = s.store.SaveUserSettings(ctx, u.ID, cur)
			}
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method == http.MethodGet && strings.HasPrefix(strings.ToLower(path), "/users/") && strings.Count(strings.Trim(path, "/"), "/") == 1 {
		writeJSON(w, http.StatusOK, s.gatewayUserDTO(ctx, u, serverID))
		return
	}

	// ---- User views (Films / Shows / Collections / Playlists) ----
	if r.Method == http.MethodGet && strings.EqualFold(path, "/UserViews") {
		s.writeNativeViews(w, r, u.ID)
		return
	}
	if m := reGWUserItems.FindStringSubmatch(path); m != nil {
		sub := strings.ToLower(m[2])
		itemID := normUUID(m[3])
		tail := strings.ToLower(m[4])
		switch sub {
		case "views":
			s.writeNativeViews(w, r, u.ID)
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
			nbTyped := &nativeBackend{s: s, u: u, account: jc.user}
			res, _ := nbTyped.genresPaged(ctx, q)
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
						"MediaType":      firstNonEmpty(it.MediaType, "Unknown"),
						"Artists":        []string{},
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
				row := gatewaySessionDTO(sess.SessionID, u, sess.ClientName, sess.DeviceName, sess.UpdatedAt)
				row["PlayState"] = map[string]any{
					"PositionTicks": sess.Position,
					"IsPaused":      sess.IsPaused,
					"CanSeek":       true,
					"IsMuted":       false,
					"RepeatMode":    "RepeatNone",
					"PlaybackOrder": "Default",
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
		showID := normUUID(m[1])
		if strings.EqualFold(m[2], "Seasons") {
			res, _ := nb.Seasons(ctx, showID)
			writeJSON(w, http.StatusOK, res)
			return
		}
		res, _ := nb.Episodes(ctx, showID, q.Get("SeasonId"))
		writeJSON(w, http.StatusOK, res)
		return
	}

	// ---- Items/{id}, Images, Similar, PlaybackInfo ----
	if m := reGWItemsID.FindStringSubmatch(path); m != nil {
		id, action, subType := normUUID(m[1]), strings.ToLower(m[2]), m[3]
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
			if strings.EqualFold(subType, "Chapter") {
				idxStr := firstNonEmpty(m[4], queryParamCI(r.URL.Query(), "imageIndex"))
				idx, err := strconv.Atoi(idxStr)
				if err != nil || !s.native.ServeChapterImage(w, r, id, idx) {
					http.NotFound(w, r)
				}
				return
			}
			if !s.serveNativeImageOrGroup(w, r, u.ID, id, subType) {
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
			// Merge query parameters (jellyfin-sdk-kotlin often passes audio/sub/bitrate in query).
			if _, ok := body["MaxStreamingBitrate"]; !ok {
				if n, err := strconv.ParseInt(q.Get("MaxStreamingBitrate"), 10, 64); err == nil && n > 0 {
					body["MaxStreamingBitrate"] = n
				}
			}
			if _, ok := body["AudioStreamIndex"]; !ok {
				if n, err := strconv.Atoi(q.Get("AudioStreamIndex")); err == nil {
					body["AudioStreamIndex"] = n
				}
			}
			if _, ok := body["SubtitleStreamIndex"]; !ok {
				if n, err := strconv.Atoi(q.Get("SubtitleStreamIndex")); err == nil {
					body["SubtitleStreamIndex"] = n
				}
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
		if err := s.native.ServeDirectStream(w, r, normUUID(m[1])); err != nil {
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
		if err := s.native.ServeSubtitle(w, r, normUUID(m[1]), idx, m[4]); err != nil {
			http.NotFound(w, r)
		}
		return
	}
	if m := reGWVideoTrickplay.FindStringSubmatch(path); m != nil && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		wd, _ := strconv.Atoi(m[2])
		tile, _ := strconv.Atoi(m[3])
		if !s.native.ServeTrickplay(w, r, normUUID(m[1]), wd, tile) {
			http.NotFound(w, r)
		}
		return
	}
	if m := reGWMediaSegs.FindStringSubmatch(path); m != nil && r.Method == http.MethodGet {
		segs, _ := nb.Segments(ctx, normUUID(m[1]))
		writeJSON(w, http.StatusOK, map[string]any{"Items": nz(segs), "TotalRecordCount": len(segs), "StartIndex": 0})
		return
	}

	// ---- Playlists & Collections ----
	if strings.EqualFold(path, "/Playlists") && r.Method == http.MethodPost {
		var body struct {
			Name string   `json:"Name"`
			Ids  []string `json:"Ids"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		name := firstNonEmpty(strings.TrimSpace(body.Name), strings.TrimSpace(q.Get("Name")))
		if name == "" {
			gatewayError(w, http.StatusBadRequest, "Name required")
			return
		}
		p, err := s.store.CreateNativePlaylist(ctx, u.ID, name, "")
		if err != nil {
			gatewayError(w, http.StatusInternalServerError, err.Error())
			return
		}
		ids := body.Ids
		if raw := q.Get("Ids"); raw != "" {
			ids = append(ids, splitCSV(raw)...)
		}
		for _, id := range ids {
			_ = s.store.AddNativePlaylistItem(ctx, u.ID, p.ID, id)
		}
		writeJSON(w, http.StatusOK, map[string]string{"Id": p.ID})
		return
	}
	if m := reGWPlaylistItems.FindStringSubmatch(path); m != nil {
		pid := normUUID(m[1])
		switch r.Method {
		case http.MethodGet:
			raw, err := s.store.NativePlaylistItems(ctx, u.ID, pid)
			if err != nil {
				gatewayError(w, http.StatusNotFound, "not found")
				return
			}
			nbTyped := &nativeBackend{s: s, u: u, account: jc.user}
			writeJSON(w, http.StatusOK, nbTyped.wrapItems(ctx, raw))
			return
		case http.MethodPost:
			for _, id := range splitCSV(q.Get("ids")) {
				_ = s.store.AddNativePlaylistItem(ctx, u.ID, pid, normUUID(id))
			}
			w.WriteHeader(http.StatusNoContent)
			return
		case http.MethodDelete:
			for _, id := range splitCSV(q.Get("entryIds")) {
				_ = s.store.RemoveNativePlaylistItem(ctx, u.ID, pid, normUUID(id))
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	if strings.EqualFold(path, "/Collections") && r.Method == http.MethodPost {
		name := strings.TrimSpace(q.Get("name"))
		if name == "" {
			gatewayError(w, http.StatusBadRequest, "name required")
			return
		}
		c, err := s.store.CreateNativeCollection(ctx, name, "", u.ID)
		if err != nil {
			gatewayError(w, http.StatusInternalServerError, err.Error())
			return
		}
		for _, id := range splitCSV(q.Get("ids")) {
			_ = s.store.AddNativeCollectionItem(ctx, c.ID, normUUID(id))
		}
		writeJSON(w, http.StatusOK, map[string]string{"Id": c.ID})
		return
	}
	if m := reGWCollectionItem.FindStringSubmatch(path); m != nil {
		cid := normUUID(m[1])
		switch r.Method {
		case http.MethodPost:
			for _, id := range splitCSV(q.Get("ids")) {
				_ = s.store.AddNativeCollectionItem(ctx, cid, normUUID(id))
			}
			w.WriteHeader(http.StatusNoContent)
			return
		case http.MethodDelete:
			for _, id := range splitCSV(q.Get("ids")) {
				_ = s.store.RemoveNativeCollectionItem(ctx, cid, normUUID(id))
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}

	// ---- Played / Favorite / UserData ----
	if m := reGWUserPlayed.FindStringSubmatch(path); m != nil {
		itemID := normUUID(m[2])
		if strings.EqualFold(m[1], "UserPlayedItems") {
			_ = nb.SetPlayed(ctx, itemID, r.Method == http.MethodPost)
		} else {
			_ = nb.SetFavorite(ctx, itemID, r.Method == http.MethodPost)
		}
		if it, err := nb.Item(ctx, itemID); err == nil && it.UserData != nil {
			writeJSON(w, http.StatusOK, it.UserData)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if m := reGWUserData.FindStringSubmatch(path); m != nil && r.Method == http.MethodPost {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		_ = nb.SaveUserData(ctx, normUUID(m[1]), body)
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// ---- Playback reporting & encoding cleanup ----
	low := strings.ToLower(path)
	if strings.HasPrefix(low, "/sessions/playing") && r.Method == http.MethodPost {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if rawID, _ := body["ItemId"].(string); rawID != "" {
			body["ItemId"] = normUUID(rawID)
		}
		kind := ""
		switch low {
		case "/sessions/playing/progress":
			kind = "Progress"
		case "/sessions/playing/stopped":
			kind = "Stopped"
		}
		accepted, _ := nbTyped.reportChecked(ctx, kind, body)
		// Also update Pocket Watch's own watch history on stop or completion from external TV apps (Wholphin)!
		if accepted {
			if itemID, _ := body["ItemId"].(string); itemID != "" {
				if it, err := nb.Item(ctx, itemID); err == nil && (it.Type == "Movie" || it.Type == "Episode") {
					pos := int(anyInt64(body["PositionTicks"]) / jellyfin.Ticks)
					rt := int(it.RunTimeTicks / jellyfin.Ticks)
					done := rt > 0 && pos*100 >= rt*90
					if kind == "Stopped" && (pos >= 60 || done) {
						x := watchFromItem(it, store.Now(), "pocket")
						x.Position, x.Seconds, x.Completed = pos, pos, done
						x.Device = firstNonEmpty(app, "TV / Jellyfin app")
						_, _ = s.store.UpsertWatch(ctx, u.ID, &x)
					}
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

	s.log.Warn("native gateway unsupported endpoint", "method", r.Method, "path", path, "query", r.URL.RawQuery)
	gatewayError(w, http.StatusNotFound, "unsupported endpoint on built-in Pocket library")
}

func (s *Server) writeNativeViews(w http.ResponseWriter, r *http.Request, uid int64) {
	items := []jellyfin.Item{
		{ID: nativeMoviesViewID, Name: "Movies", SortName: "Movies", Type: "CollectionFolder", MediaType: "Unknown", CollectionType: "movies", IsFolder: true},
		{ID: nativeShowsViewID, Name: "Shows", SortName: "Shows", Type: "CollectionFolder", MediaType: "Unknown", CollectionType: "tvshows", IsFolder: true},
	}
	if cols, err := s.store.ListNativeCollections(r.Context()); err == nil && len(cols) > 0 {
		items = append(items, jellyfin.Item{ID: nativeCollectionsViewID, Name: "Collections", SortName: "Collections", Type: "CollectionFolder", MediaType: "Unknown", CollectionType: "boxsets", IsFolder: true})
	}
	if pls, err := s.store.ListNativePlaylists(r.Context(), uid); err == nil && len(pls) > 0 {
		items = append(items, jellyfin.Item{ID: nativePlaylistsViewID, Name: "Playlists", SortName: "Playlists", Type: "CollectionFolder", MediaType: "Unknown", CollectionType: "playlists", IsFolder: true})
	}
	writeJSON(w, http.StatusOK, jellyfin.Items{Items: items, TotalRecordCount: len(items), StartIndex: 0})
}

func queryParamCI(q url.Values, key string) string {
	for k, vs := range q {
		if strings.EqualFold(k, key) && len(vs) > 0 {
			return vs[0]
		}
	}
	return ""
}

func (s *Server) serveNativeImagePublic(w http.ResponseWriter, r *http.Request, id, imgType string) bool {
	if s.native.ServeImage(w, r, id, imgType) {
		return true
	}
	if c, err := s.store.GetNativeCollection(r.Context(), id); err == nil && c.FirstItemID != "" {
		return s.native.ServeImage(w, r, c.FirstItemID, imgType)
	}
	// Support artwork for Genre & Studio cards by falling back to a matching title's artwork.
	if all, err := s.store.AllNativeMedia(r.Context()); err == nil {
		for _, it := range all {
			if it.Type != "Movie" && it.Type != "Series" {
				continue
			}
			if it.Studio != "" && store.NativeID("studio", it.Studio) == id {
				return s.native.ServeImage(w, r, it.ID, imgType)
			}
			for _, g := range it.Genres {
				if store.NativeID("genre", g) == id {
					return s.native.ServeImage(w, r, it.ID, imgType)
				}
			}
		}
	}
	return false
}

func (s *Server) serveNativeImageOrGroup(w http.ResponseWriter, r *http.Request, uid int64, id, imgType string) bool {
	if s.serveNativeImagePublic(w, r, id, imgType) {
		return true
	}
	if p, err := s.store.GetNativePlaylist(r.Context(), uid, id); err == nil && p.FirstItemID != "" {
		return s.native.ServeImage(w, r, p.FirstItemID, imgType)
	}
	return false
}
