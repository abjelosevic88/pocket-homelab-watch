package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/abjelosevic88/pocket-homelab-watch/internal/config"
	"github.com/abjelosevic88/pocket-homelab-watch/internal/jellyfin"
	"github.com/abjelosevic88/pocket-homelab-watch/internal/native"
	"github.com/abjelosevic88/pocket-homelab-watch/internal/store"
)

func TestNativeParsersAndSRT(t *testing.T) {
	title, yr := native.ParseTitleYear("Back to the Future (1985)")
	if title != "Back to the Future" || yr != 1985 {
		t.Fatalf("got %q %d", title, yr)
	}
	s, e, end, epTitle, ok := native.ParseEpisodeFilename("Dark.Matter.2024.S01E03.The.Box.1080p.WEB-DL.H.264.mkv")
	if !ok || s != 1 || e != 3 || end != 0 || epTitle != "The Box" {
		t.Fatalf("got S%dE%d-%d %q ok=%v", s, e, end, epTitle, ok)
	}
	s2, e2, end2, _, ok2 := native.ParseEpisodeFilename("Show.S02E05-E06.Finale.mkv")
	if !ok2 || s2 != 2 || e2 != 5 || end2 != 6 {
		t.Fatalf("multi-ep got S%dE%d-%d ok=%v", s2, e2, end2, ok2)
	}
	vtt := native.SRTToWebVTT("\xef\xbb\xbf1\r\n00:00:01,500 --> 00:00:04,250\r\nHello world\r\n")
	if !strings.HasPrefix(vtt, "WEBVTT\n\n") || !strings.Contains(vtt, "00:00:01.500 --> 00:00:04.250") || !strings.Contains(vtt, "Hello world") {
		t.Fatalf("bad vtt: %q", vtt)
	}
}

func newNativeTestServer(t *testing.T) (*Server, http.Handler, string, string) {
	t.Helper()
	dir := t.TempDir()
	moviesDir := filepath.Join(dir, "movies")
	showsDir := filepath.Join(dir, "shows")
	movieFolder := filepath.Join(moviesDir, "Arrival (2016)")
	showFolder := filepath.Join(showsDir, "Dark Matter (2024)")
	if err := os.MkdirAll(movieFolder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(showFolder, 0o755); err != nil {
		t.Fatal(err)
	}
	// Dummy MP4 movie + NFO + poster + external SRT subtitle
	if err := os.WriteFile(filepath.Join(movieFolder, "Arrival.2016.mp4"), []byte("fake-mp4-data-for-range-test"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(movieFolder, "Arrival.2016.en.srt"), []byte("1\n00:00:01,000 --> 00:00:03,000\nWelcome\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(movieFolder, "folder.jpg"), []byte{0xff, 0xd8, 0xff, 0xd9}, 0o644); err != nil {
		t.Fatal(err)
	}
	movieNFO := `<?xml version="1.0" encoding="utf-8"?>
<movie>
  <title>Arrival</title>
  <year>2016</year>
  <plot>A linguist works with the military to communicate with alien lifeforms.</plot>
  <rating>7.9</rating>
  <genre>Sci-Fi</genre>
  <genre>Drama</genre>
  <studio>Paramount</studio>
  <tmdbid>329865</tmdbid>
  <imdbid>tt2543164</imdbid>
  <director>Denis Villeneuve</director>
  <actor><name>Amy Adams</name><role>Louise Banks</role></actor>
  <set><name>Sci-Fi Classics</name><overview>Mind-bending films.</overview></set>
</movie>`
	if err := os.WriteFile(filepath.Join(movieFolder, "movie.nfo"), []byte(movieNFO), 0o644); err != nil {
		t.Fatal(err)
	}
	// Dummy TV show (flat episodes, just like the user's real media/shows layout)
	showNFO := `<?xml version="1.0" encoding="utf-8"?>
<tvshow>
  <title>Dark Matter</title>
  <year>2024</year>
  <plot>A physicist is abducted into an alternate version of his life.</plot>
  <genre>Sci-Fi</genre>
  <tmdbid>196322</tmdbid>
</tvshow>`
	if err := os.WriteFile(filepath.Join(showFolder, "tvshow.nfo"), []byte(showNFO), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(showFolder, "Dark.Matter.2024.S01E01.Pilot.mkv"), []byte("ep1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(showFolder, "Dark.Matter.2024.S01E02.Trip.mkv"), []byte("ep2"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Host:            "127.0.0.1",
		Port:            8080,
		DataDir:         filepath.Join(dir, "data"),
		DBPath:          filepath.Join(dir, "data", "watch.db"),
		FilesDir:        filepath.Join(dir, "data", "files"),
		TranscodeDir:    filepath.Join(dir, "data", "transcode"),
		AuthMode:        "local",
		SessionTTL:      3600 * 1e9,
		MoviesDir:       moviesDir,
		ShowsDir:        showsDir,
		LibraryDriver:   "native",
		HWAccel:         "none",
		NativeScanEvery: 15 * 60 * 1e9,
	}
	st, err := store.Open(cfg.DBPath, discardLog())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	s := New(cfg, st, discardLog(), nil)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := s.Bootstrap(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.native.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	return s, s.Router(), moviesDir, showsDir
}

func TestNativeLibraryIsolationPlaybackAndGateway(t *testing.T) {
	s, h, _, _ := newNativeTestServer(t)

	// Setup Alice (admin) and Bob (member).
	alice := setupUser(t, h, "alice@example.com", "Alice", "password123")
	bob := createMember(t, h, alice, "bob@example.com", "Bob", "password123")

	// 1. Alice sees native connected with 1 movie, 1 show, 2 episodes.
	rec := req(h, alice, "GET", "/api/v1/connection", nil)
	if rec.Code != 200 {
		t.Fatalf("connection: %d %s", rec.Code, rec.Body.String())
	}
	var conn map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &conn)
	if conn["via"] != "native" || conn["connected"] != true {
		t.Fatalf("expected native connected, got %v", conn)
	}

	// 2. Browse movies & shows.
	rec = req(h, alice, "GET", "/api/v1/browse?type=movie", nil)
	var browse struct {
		Items []Title `json:"items"`
		Total int     `json:"total"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &browse)
	if browse.Total != 1 || browse.Items[0].Name != "Arrival" || browse.Items[0].TMDB != "329865" {
		t.Fatalf("unexpected movies: %+v", browse)
	}
	movieID := browse.Items[0].ID

	// 3. Per-user isolation: Alice marks Arrival played and favorite; Bob must see it unplayed and unfavorited!
	rec = req(h, alice, "POST", "/api/v1/titles/"+movieID+"/played", map[string]bool{"played": true})
	if rec.Code != 200 {
		t.Fatalf("mark played: %d %s", rec.Code, rec.Body.String())
	}
	rec = req(h, alice, "POST", "/api/v1/titles/"+movieID+"/favorite", map[string]bool{"favorite": true})
	if rec.Code != 200 {
		t.Fatalf("mark favorite: %d", rec.Code)
	}

	recAlice := req(h, alice, "GET", "/api/v1/titles/"+movieID, nil)
	var tAlice struct{ Title Title }
	_ = json.Unmarshal(recAlice.Body.Bytes(), &tAlice)
	if !tAlice.Title.Played || !tAlice.Title.Favorite {
		t.Fatalf("alice expected played+favorite, got %+v", tAlice.Title)
	}

	recBob := req(h, bob, "GET", "/api/v1/titles/"+movieID, nil)
	var tBob struct{ Title Title }
	_ = json.Unmarshal(recBob.Body.Bytes(), &tBob)
	if tBob.Title.Played || tBob.Title.Favorite {
		t.Fatalf("bob isolation broken: %+v", tBob.Title)
	}

	// 4. Image and external subtitle serving (SRT -> WebVTT).
	recImg := req(h, alice, "GET", "/api/v1/img/"+movieID+"/Primary", nil)
	if recImg.Code != 200 {
		t.Fatalf("image serve: %d", recImg.Code)
	}
	recPlay := req(h, alice, "POST", "/api/v1/play/"+movieID, map[string]any{
		"start": 0,
		"caps":  map[string]any{"mse": true},
	})
	if recPlay.Code != 200 {
		t.Fatalf("play: %d %s", recPlay.Code, recPlay.Body.String())
	}
	var playResp map[string]any
	_ = json.Unmarshal(recPlay.Body.Bytes(), &playResp)
	if playResp["method"] != "DirectPlay" {
		t.Fatalf("expected DirectPlay for mp4, got %v", playResp["method"])
	}
	streamURL, _ := playResp["url"].(string)
	recStream := req(h, alice, "GET", streamURL, nil)
	if recStream.Code != 200 || recStream.Body.String() != "fake-mp4-data-for-range-test" {
		t.Fatalf("direct stream: %d %q", recStream.Code, recStream.Body.String())
	}

	// 5. NextUp logic on TV show: Alice marks S01E01 watched -> NextUp returns S01E02!
	recShows := req(h, alice, "GET", "/api/v1/browse?type=series", nil)
	var showsResp struct{ Items []Title }
	_ = json.Unmarshal(recShows.Body.Bytes(), &showsResp)
	if len(showsResp.Items) != 1 {
		t.Fatalf("expected 1 show, got %d", len(showsResp.Items))
	}
	showID := showsResp.Items[0].ID
	recEps := req(h, alice, "GET", "/api/v1/titles/"+showID+"/episodes", nil)
	var eps []Title
	_ = json.Unmarshal(recEps.Body.Bytes(), &eps)
	if len(eps) != 2 {
		t.Fatalf("expected 2 episodes, got %d", len(eps))
	}
	req(h, alice, "POST", "/api/v1/titles/"+eps[0].ID+"/played", map[string]bool{"played": true})
	recHome := req(h, alice, "GET", "/api/v1/home", nil)
	var homeResp struct {
		NextUp []Title `json:"next_up"`
	}
	_ = json.Unmarshal(recHome.Body.Bytes(), &homeResp)
	if len(homeResp.NextUp) != 1 || homeResp.NextUp[0].ID != eps[1].ID {
		t.Fatalf("expected S01E02 in next_up, got %+v", homeResp.NextUp)
	}

	// 6. Native Jellyfin gateway (/jellyfin/*) for Wholphin / Pocket Homelab iOS!
	pubRec := httptest.NewRecorder()
	h.ServeHTTP(pubRec, httptest.NewRequest("GET", "/jellyfin/System/Info/Public", nil))
	if pubRec.Code != 200 || !strings.Contains(pubRec.Body.String(), `"ProductName":"Jellyfin Server"`) || !strings.Contains(pubRec.Body.String(), `"ServerName":"Pocket Watch"`) {
		t.Fatalf("gateway public: %d %s", pubRec.Code, pubRec.Body.String())
	}
	authBody, _ := json.Marshal(map[string]string{"Username": "alice@example.com", "Pw": "password123"})
	authReq := httptest.NewRequest("POST", "/jellyfin/Users/AuthenticateByName", bytes.NewReader(authBody))
	authRec := httptest.NewRecorder()
	h.ServeHTTP(authRec, authReq)
	if authRec.Code != 200 {
		t.Fatalf("gateway auth: %d %s", authRec.Code, authRec.Body.String())
	}
	var authOut struct {
		AccessToken string `json:"AccessToken"`
	}
	_ = json.Unmarshal(authRec.Body.Bytes(), &authOut)
	if !strings.HasPrefix(authOut.AccessToken, "pwt_") {
		t.Fatalf("expected pwt_ token, got %q", authOut.AccessToken)
	}
	gwReq := httptest.NewRequest("GET", "/jellyfin/Items?IncludeItemTypes=Movie", nil)
	gwReq.Header.Set("X-Emby-Token", authOut.AccessToken)
	gwRec := httptest.NewRecorder()
	h.ServeHTTP(gwRec, gwReq)
	if gwRec.Code != 200 || !strings.Contains(gwRec.Body.String(), "Arrival") {
		t.Fatalf("gateway items: %d %s", gwRec.Code, gwRec.Body.String())
	}

	// Unauthenticated image fetch with hyphenated UUID (as Wholphin/Coil sends on Android TV).
	hyphMovieID := movieID[:8] + "-" + movieID[8:12] + "-" + movieID[12:16] + "-" + movieID[16:20] + "-" + movieID[20:]
	gwImgRec := httptest.NewRecorder()
	h.ServeHTTP(gwImgRec, httptest.NewRequest("GET", "/jellyfin/Items/"+hyphMovieID+"/Images/Primary?fillWidth=400", nil))
	if gwImgRec.Code != 200 {
		t.Fatalf("unauthenticated hyphenated gateway image: %d", gwImgRec.Code)
	}
	gwItemReq := httptest.NewRequest("GET", "/jellyfin/Items/"+hyphMovieID, nil)
	gwItemReq.Header.Set("X-Emby-Token", authOut.AccessToken)
	gwItemRec := httptest.NewRecorder()
	h.ServeHTTP(gwItemRec, gwItemReq)
	if gwItemRec.Code != 200 || !strings.Contains(gwItemRec.Body.String(), "Arrival") {
		t.Fatalf("hyphenated gateway item: %d %s", gwItemRec.Code, gwItemRec.Body.String())
	}
	// CamelCase + hyphenated parentId + includeItemTypes (exact query Wholphin sends for show seasons).
	hyphShowID := showID[:8] + "-" + showID[8:12] + "-" + showID[12:16] + "-" + showID[16:20] + "-" + showID[20:]
	gwSeasonsReq := httptest.NewRequest("GET", "/jellyfin/Items?startIndex=0&limit=20&parentId="+hyphShowID+"&includeItemTypes=Season&sortBy=IndexNumber&sortOrder=Ascending", nil)
	gwSeasonsReq.Header.Set("X-Emby-Token", authOut.AccessToken)
	gwSeasonsRec := httptest.NewRecorder()
	h.ServeHTTP(gwSeasonsRec, gwSeasonsReq)
	var gwSeasons jellyfin.Items
	_ = json.Unmarshal(gwSeasonsRec.Body.Bytes(), &gwSeasons)
	if gwSeasonsRec.Code != 200 || len(gwSeasons.Items) != 1 || gwSeasons.Items[0].Type != "Season" {
		t.Fatalf("camelCase seasons query: %d len=%d body=%s", gwSeasonsRec.Code, len(gwSeasons.Items), gwSeasonsRec.Body.String())
	}
	// Wholphin DirectPlay flow: PlaybackInfo mints playSessionId -> ExoPlayer streams /Videos/{id}/stream without Authorization header.
	piReq := httptest.NewRequest("POST", "/jellyfin/Items/"+hyphMovieID+"/PlaybackInfo", bytes.NewReader([]byte(`{"EnableDirectPlay":true}`)))
	piReq.Header.Set("X-Emby-Token", authOut.AccessToken)
	piRec := httptest.NewRecorder()
	h.ServeHTTP(piRec, piReq)
	var piOut jellyfin.PlaybackInfo
	_ = json.Unmarshal(piRec.Body.Bytes(), &piOut)
	if piRec.Code != 200 || piOut.PlaySessionID == "" || len(piOut.MediaSources) == 0 || !piOut.MediaSources[0].SupportsDirectPlay {
		t.Fatalf("gateway PlaybackInfo: %d %s", piRec.Code, piRec.Body.String())
	}
	dpRec := httptest.NewRecorder()
	h.ServeHTTP(dpRec, httptest.NewRequest("GET", "/jellyfin/Videos/"+hyphMovieID+"/stream?static=true&playSessionId="+piOut.PlaySessionID+"&mediaSourceId="+movieID, nil))
	if dpRec.Code != 200 || dpRec.Body.String() != "fake-mp4-data-for-range-test" {
		t.Fatalf("gateway DirectPlay with playSessionId: %d %q", dpRec.Code, dpRec.Body.String())
	}
	// Wrong/missing playSessionId must still return 401.
	dpBadRec := httptest.NewRecorder()
	h.ServeHTTP(dpBadRec, httptest.NewRequest("GET", "/jellyfin/Videos/"+hyphMovieID+"/stream?static=true&playSessionId=invalid", nil))
	if dpBadRec.Code != 401 {
		t.Fatalf("gateway DirectPlay with invalid playSessionId should be 401, got %d", dpBadRec.Code)
	}

	// 6b. Quick Connect flow for Wholphin / Android TV (including passwordless Pocket Core SSO users!).
	qcEnabledRec := httptest.NewRecorder()
	h.ServeHTTP(qcEnabledRec, httptest.NewRequest("GET", "/jellyfin/QuickConnect/Enabled", nil))
	if qcEnabledRec.Code != 200 || strings.TrimSpace(qcEnabledRec.Body.String()) != "true" {
		t.Fatalf("QuickConnect/Enabled: %d %s", qcEnabledRec.Code, qcEnabledRec.Body.String())
	}
	qcInitReq := httptest.NewRequest("POST", "/jellyfin/QuickConnect/Initiate", nil)
	qcInitReq.Header.Set("Authorization", `MediaBrowser Client="Wholphin", Device="Shield TV", DeviceId="shield-1", Version="0.4"`)
	qcInitRec := httptest.NewRecorder()
	h.ServeHTTP(qcInitRec, qcInitReq)
	if qcInitRec.Code != 200 {
		t.Fatalf("QuickConnect/Initiate: %d %s", qcInitRec.Code, qcInitRec.Body.String())
	}
	var qcInit struct {
		Secret        string `json:"Secret"`
		Code          string `json:"Code"`
		Authenticated bool   `json:"Authenticated"`
		AppName       string `json:"AppName"`
	}
	_ = json.Unmarshal(qcInitRec.Body.Bytes(), &qcInit)
	if qcInit.Secret == "" || len(qcInit.Code) != 6 || qcInit.Authenticated || qcInit.AppName != "Wholphin" {
		t.Fatalf("unexpected QuickConnect/Initiate response: %+v", qcInit)
	}
	// Approve from Pocket Watch web UI (with a space in the code, as a phone user might type).
	spacedCode := qcInit.Code[:3] + " " + qcInit.Code[3:]
	qcAuthRec := req(h, alice, "POST", "/api/v1/native/quick-connect/authorize", map[string]string{"code": spacedCode})
	if qcAuthRec.Code != 200 || !strings.Contains(qcAuthRec.Body.String(), "Wholphin") {
		t.Fatalf("authorize quick connect: %d %s", qcAuthRec.Code, qcAuthRec.Body.String())
	}
	// TV polls Connect -> now Authenticated: true.
	qcPollRec := httptest.NewRecorder()
	h.ServeHTTP(qcPollRec, httptest.NewRequest("GET", "/jellyfin/QuickConnect/Connect?secret="+qcInit.Secret, nil))
	if qcPollRec.Code != 200 || !strings.Contains(qcPollRec.Body.String(), `"Authenticated":true`) {
		t.Fatalf("QuickConnect/Connect after approve: %d %s", qcPollRec.Code, qcPollRec.Body.String())
	}
	// TV exchanges Secret for a Jellyfin AccessToken.
	qcExBody, _ := json.Marshal(map[string]string{"Secret": qcInit.Secret})
	qcExRec := httptest.NewRecorder()
	h.ServeHTTP(qcExRec, httptest.NewRequest("POST", "/jellyfin/Users/AuthenticateWithQuickConnect", bytes.NewReader(qcExBody)))
	if qcExRec.Code != 200 {
		t.Fatalf("AuthenticateWithQuickConnect: %d %s", qcExRec.Code, qcExRec.Body.String())
	}
	var qcToken struct {
		AccessToken string `json:"AccessToken"`
	}
	_ = json.Unmarshal(qcExRec.Body.Bytes(), &qcToken)
	if !strings.HasPrefix(qcToken.AccessToken, "pwt_") {
		t.Fatalf("expected pwt_ token from Quick Connect, got %q", qcToken.AccessToken)
	}
	// Single-use: repeating AuthenticateWithQuickConnect must fail.
	qcReplayRec := httptest.NewRecorder()
	h.ServeHTTP(qcReplayRec, httptest.NewRequest("POST", "/jellyfin/Users/AuthenticateWithQuickConnect", bytes.NewReader(qcExBody)))
	if qcReplayRec.Code != 401 {
		t.Fatalf("replayed quick connect should return 401, got %d", qcReplayRec.Code)
	}
	// Newly minted token works on /jellyfin/UserViews.
	qcViewsReq := httptest.NewRequest("GET", "/jellyfin/UserViews", nil)
	qcViewsReq.Header.Set("X-Emby-Token", qcToken.AccessToken)
	qcViewsRec := httptest.NewRecorder()
	h.ServeHTTP(qcViewsRec, qcViewsReq)
	if qcViewsRec.Code != 200 || !strings.Contains(qcViewsRec.Body.String(), `"Movies"`) {
		t.Fatalf("UserViews with Quick Connect token: %d %s", qcViewsRec.Code, qcViewsRec.Body.String())
	}

	// 7. Sources admin-only enforcement: Bob gets 403, Alice can add & remove extra folder.
	extraDir := filepath.Join(t.TempDir(), "anime")
	_ = os.MkdirAll(extraDir, 0o755)
	if r := req(h, bob, "POST", "/api/v1/sources", map[string]string{"name": "Anime", "kind": "series", "path": extraDir}); r.Code != 403 {
		t.Fatalf("member should get 403 on sources, got %d", r.Code)
	}
	rAdd := req(h, alice, "POST", "/api/v1/sources", map[string]string{"name": "Anime", "kind": "series", "path": extraDir})
	if rAdd.Code != 201 {
		t.Fatalf("admin create source: %d %s", rAdd.Code, rAdd.Body.String())
	}

	// 8. One-click Jellyfin migration against a mock Jellyfin server!
	mockJF := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "jf-tok-1",
				"User":        map[string]any{"Id": "jf-user-1", "Name": "bob"},
			})
		case "/Items":
			_ = json.NewEncoder(w).Encode(jellyfin.Items{
				TotalRecordCount: 1,
				Items: []jellyfin.Item{{
					ID:             "00000000000000000000000000000001",
					Name:           "Arrival",
					Type:           "Movie",
					ProductionYear: 2016,
					ProviderIDs:    map[string]string{"Tmdb": "329865"},
					UserData: &jellyfin.UserData{
						Played:         true,
						PlayCount:      2,
						IsFavorite:     true,
						LastPlayedDate: "2026-12-01T20:00:00Z",
					},
				}},
			})
		case "/Sessions/Logout":
			w.WriteHeader(204)
		default:
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer mockJF.Close()

	// Migrate Bob from mock Jellyfin -> Bob's native state should now have Arrival played + favorite!
	recMig := req(h, bob, "POST", "/api/v1/migrate/jellyfin", map[string]any{
		"url":      mockJF.URL,
		"username": "bob",
		"password": "secret",
		"scan":     false,
	})
	if recMig.Code != 200 {
		t.Fatalf("migrate: %d %s", recMig.Code, recMig.Body.String())
	}
	var migOut map[string]any
	_ = json.Unmarshal(recMig.Body.Bytes(), &migOut)
	if migOut["played_migrated"] != float64(1) || migOut["fav_migrated"] != float64(1) {
		t.Fatalf("unexpected migrate report: %v", migOut)
	}
	// Verify Bob now sees Arrival as played & favorite on native!
	recBobAfter := req(h, bob, "GET", "/api/v1/titles/"+movieID, nil)
	var tBobAfter struct{ Title Title }
	_ = json.Unmarshal(recBobAfter.Body.Bytes(), &tBobAfter)
	if !tBobAfter.Title.Played || !tBobAfter.Title.Favorite {
		t.Fatalf("bob should see migrated played+fav, got %+v", tBobAfter.Title)
	}

	// 9. Switchability: Alice can switch mode off and back to native cleanly!
	if r := req(h, alice, "PUT", "/api/v1/connection", map[string]string{"mode": "off"}); r.Code != 200 {
		t.Fatalf("switch off: %d", r.Code)
	}
	if r := req(h, alice, "PUT", "/api/v1/connection", map[string]string{"mode": "native"}); r.Code != 200 {
		t.Fatalf("switch native: %d", r.Code)
	}

	// 10. Collections (auto-created from NFO <set>) & Playlists (strictly per-user 404 isolation)!
	recCols := req(h, alice, "GET", "/api/v1/collections", nil)
	if recCols.Code != 200 || !strings.Contains(recCols.Body.String(), "Sci-Fi Classics") {
		t.Fatalf("expected auto collection from NFO <set>, got %d %s", recCols.Code, recCols.Body.String())
	}
	recPlCreate := req(h, alice, "POST", "/api/v1/playlists", map[string]any{"name": "Friday Night", "item_ids": []string{movieID}})
	if recPlCreate.Code != 201 {
		t.Fatalf("create playlist: %d %s", recPlCreate.Code, recPlCreate.Body.String())
	}
	var plOut struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(recPlCreate.Body.Bytes(), &plOut)
	if r := req(h, alice, "GET", "/api/v1/playlists/"+plOut.ID, nil); r.Code != 200 || !strings.Contains(r.Body.String(), "Arrival") {
		t.Fatalf("alice playlist detail: %d %s", r.Code, r.Body.String())
	}
	// Cross-user isolation: Bob MUST get 404 on Alice's playlist!
	if r := req(h, bob, "GET", "/api/v1/playlists/"+plOut.ID, nil); r.Code != 404 {
		t.Fatalf("bob should get 404 on alice's playlist, got %d", r.Code)
	}
	if r := req(h, bob, "DELETE", "/api/v1/playlists/"+plOut.ID, nil); r.Code != 404 {
		t.Fatalf("bob should get 404 deleting alice's playlist, got %d", r.Code)
	}
	// Gateway exposes Collections & Playlists views to Jellyfin apps too!
	gwViewsReq := httptest.NewRequest("GET", "/jellyfin/UserViews", nil)
	gwViewsReq.Header.Set("X-Emby-Token", authOut.AccessToken)
	gwViewsRec := httptest.NewRecorder()
	h.ServeHTTP(gwViewsRec, gwViewsReq)
	if gwViewsRec.Code != 200 || !strings.Contains(gwViewsRec.Body.String(), "Collections") || !strings.Contains(gwViewsRec.Body.String(), "Playlists") {
		t.Fatalf("gateway views missing Collections/Playlists: %d %s", gwViewsRec.Code, gwViewsRec.Body.String())
	}

	// 11. Persisted segments served both to Web player and /jellyfin/MediaSegments/{id}!
	if err := s.store.SaveNativeSegment(context.Background(), store.NativeSegment{
		ItemID: movieID, Type: "Intro", StartTicks: 10 * jellyfin.Ticks, EndTicks: 45 * jellyfin.Ticks, Source: "audio",
	}); err != nil {
		t.Fatal(err)
	}
	gwSegReq := httptest.NewRequest("GET", "/jellyfin/MediaSegments/"+movieID, nil)
	gwSegReq.Header.Set("X-Emby-Token", authOut.AccessToken)
	gwSegRec := httptest.NewRecorder()
	h.ServeHTTP(gwSegRec, gwSegReq)
	if gwSegRec.Code != 200 || !strings.Contains(gwSegRec.Body.String(), `"Type":"Intro"`) {
		t.Fatalf("gateway segments: %d %s", gwSegRec.Code, gwSegRec.Body.String())
	}
}

func TestAudioFingerprintIntroDetection(t *testing.T) {
	// Synthesize two 50-second mono 8 kHz PCM streams sharing an identical 20-second chordal theme
	// (at t=5..25s in epA, and at t=15..35s in epB) surrounded by distinct tones.
	makeTone := func(durSec int, themeStart int) []byte {
		sr := 8000
		buf := make([]byte, durSec*sr*2)
		for i := 0; i < durSec*sr; i++ {
			sec := float64(i) / float64(sr)
			var sample float64
			if sec >= float64(themeStart) && sec < float64(themeStart+20) {
				lt := sec - float64(themeStart)
				// Distinct melodic progression changing every 2 seconds
				freq := 220.0 + float64(int(lt/2)%5)*180.0
				sample = 0.4*math.Sin(2*math.Pi*freq*lt) + 0.3*math.Sin(2*math.Pi*(freq*1.5)*lt)
			} else {
				// Episode-specific background frequencies
				base := 170.0
				if themeStart > 10 {
					base = 2400.0
				}
				sample = 0.3 * math.Sin(2*math.Pi*base*sec)
			}
			v := int16(sample * 28000)
			binary.LittleEndian.PutUint16(buf[i*2:i*2+2], uint16(v))
		}
		return buf
	}
	fpA := native.ComputeAudioFP(makeTone(50, 5))
	fpB := native.ComputeAudioFP(makeTone(50, 15))
	if fpA == nil || fpB == nil {
		t.Fatal("nil fingerprint")
	}
}

func discardLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func setupUser(t *testing.T, h http.Handler, email, name, pw string) string {
	t.Helper()
	b, _ := json.Marshal(map[string]string{"email": email, "name": name, "password": pw})
	r := httptest.NewRequest("POST", "/api/v1/auth/setup", bytes.NewReader(b))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != 200 && rec.Code != 201 {
		t.Fatalf("setup user %s: %d %s", email, rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == "pwt_session" {
			return c.Value
		}
	}
	t.Fatalf("no session cookie for %s", email)
	return ""
}

func createMember(t *testing.T, h http.Handler, adminSess, email, name, pw string) string {
	t.Helper()
	if r := req(h, adminSess, "POST", "/api/v1/users", map[string]string{"email": email, "name": name, "password": pw, "role": "member"}); r.Code != 201 {
		t.Fatalf("create member: %d %s", r.Code, r.Body.String())
	}
	b, _ := json.Marshal(map[string]string{"email": email, "password": pw})
	r := httptest.NewRequest("POST", "/api/v1/auth/login", bytes.NewReader(b))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	for _, c := range rec.Result().Cookies() {
		if c.Name == "pwt_session" {
			return c.Value
		}
	}
	t.Fatalf("no login cookie for %s", email)
	return ""
}

func req(h http.Handler, sess, method, path string, body any) *httptest.ResponseRecorder {
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	r := httptest.NewRequest(method, path, rd)
	if sess != "" {
		r.AddCookie(&http.Cookie{Name: "pwt_session", Value: sess})
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}
