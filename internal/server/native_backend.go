package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/abjelosevic88/pocket-homelab-watch/internal/jellyfin"
	"github.com/abjelosevic88/pocket-homelab-watch/internal/store"
)

// watchClient is the narrow seam between Pocket Watch and its media library:
// both *jellyfin.Client (external/bundled Jellyfin) and *nativeBackend (Pocket
// Watch's built-in Go + SQLite + FFmpeg engine) implement it.
type watchClient interface {
	Public(ctx context.Context) (*jellyfin.PublicInfo, error)
	Me(ctx context.Context) (*jellyfin.User, error)
	Counts(ctx context.Context) (*jellyfin.Counts, error)
	Items(ctx context.Context, q url.Values) (*jellyfin.Items, error)
	Item(ctx context.Context, id string) (*jellyfin.Item, error)
	DeleteItem(ctx context.Context, id string) error
	Resume(ctx context.Context, limit int) (*jellyfin.Items, error)
	NextUp(ctx context.Context, seriesID string, limit int, rewatching bool) (*jellyfin.Items, error)
	Latest(ctx context.Context, types string, limit int) ([]jellyfin.Item, error)
	Seasons(ctx context.Context, seriesID string) (*jellyfin.Items, error)
	Episodes(ctx context.Context, seriesID, seasonID string) (*jellyfin.Items, error)
	Similar(ctx context.Context, id string, limit int) (*jellyfin.Items, error)
	Genres(ctx context.Context, types string) (*jellyfin.Items, error)
	SetPlayed(ctx context.Context, id string, played bool) error
	SetFavorite(ctx context.Context, id string, fav bool) error
	SaveUserData(ctx context.Context, id string, data map[string]any) error
	ScanLibrary(ctx context.Context) error
	PlaybackInfo(ctx context.Context, id string, body map[string]any) (*jellyfin.PlaybackInfo, error)
	Report(ctx context.Context, kind string, body map[string]any) error
	StopEncoding(ctx context.Context, playSessionID string) error
	Segments(ctx context.Context, id string) ([]jellyfin.Segment, error)
}

var _ watchClient = (*jellyfin.Client)(nil)
var _ watchClient = (*nativeBackend)(nil)

// nativeSession tracks live playback sessions reported by web or Jellyfin-compatible apps.
type nativeSession struct {
	SessionID  string
	UserID     int64
	UserName   string
	ClientName string
	DeviceName string
	ItemID     string
	Position   int64
	IsPaused   bool
	UpdatedAt  time.Time
}

type nativeItemOwner struct {
	SessionID string
	ClientKey string
	ClaimedAt time.Time
}

type nativeSessions struct {
	mu         sync.Mutex
	list       map[string]*nativeSession
	owners     map[string]*nativeItemOwner // "<uid>:<itemID>" -> latest playback owner
	superseded map[string]time.Time        // PlaySessionId -> time superseded by a newer session
}

func ownerKey(uid int64, itemID string) string {
	return strconv.FormatInt(uid, 10) + ":" + itemID
}

func (ns *nativeSessions) claim(uid int64, itemID, sessID, clientKey string) {
	if itemID == "" || (sessID == "" && clientKey == "") {
		return
	}
	ns.mu.Lock()
	defer ns.mu.Unlock()
	if ns.owners == nil {
		ns.owners = map[string]*nativeItemOwner{}
	}
	if ns.superseded == nil {
		ns.superseded = map[string]time.Time{}
	}
	now := time.Now()
	k := ownerKey(uid, itemID)
	if prev := ns.owners[k]; prev != nil && prev.SessionID != "" && prev.SessionID != sessID {
		ns.superseded[prev.SessionID] = now
	}
	if sessID != "" {
		delete(ns.superseded, sessID)
	}
	ns.owners[k] = &nativeItemOwner{
		SessionID: sessID,
		ClientKey: clientKey,
		ClaimedAt: now,
	}
	// Prune old superseded entries so memory stays bounded.
	if len(ns.superseded) > 256 {
		for id, ts := range ns.superseded {
			if now.Sub(ts) > 24*time.Hour {
				delete(ns.superseded, id)
			}
		}
	}
}

func (ns *nativeSessions) isStaleReport(uid int64, itemID, sessID, clientKey, kind string, paused bool, posTicks, curPosTicks int64) (bool, string) {
	ns.mu.Lock()
	defer ns.mu.Unlock()
	if sessID != "" {
		if _, dead := ns.superseded[sessID]; dead {
			return true, "superseded session"
		}
	}
	owner := ns.owners[ownerKey(uid, itemID)]
	if owner == nil || time.Since(owner.ClaimedAt) > 12*time.Hour {
		return false, ""
	}
	if owner.ClientKey != "" && clientKey != "" && owner.ClientKey != clientKey {
		if sessID != "" && owner.SessionID != "" && sessID != owner.SessionID {
			return true, "non-owner session"
		}
		if paused || (curPosTicks > 0 && posTicks < curPosTicks) {
			return true, "non-owner device"
		}
	}
	return false, ""
}

func (ns *nativeSessions) isStaleUserDataPosition(uid int64, itemID, clientKey string, newPos, curPos int64, curPlayed bool) bool {
	if newPos <= 0 {
		return false
	}
	ns.mu.Lock()
	defer ns.mu.Unlock()
	owner := ns.owners[ownerKey(uid, itemID)]
	if owner == nil || time.Since(owner.ClaimedAt) > 12*time.Hour {
		return false
	}
	if owner.ClientKey == "" || clientKey == "" || owner.ClientKey == clientKey {
		return false
	}
	return curPlayed || (curPos > 0 && newPos < curPos)
}

func (ns *nativeSessions) set(sess *nativeSession) {
	ns.mu.Lock()
	defer ns.mu.Unlock()
	if ns.list == nil {
		ns.list = map[string]*nativeSession{}
	}
	sess.UpdatedAt = time.Now()
	ns.list[sess.SessionID] = sess
}

func (ns *nativeSessions) remove(id string) {
	ns.mu.Lock()
	defer ns.mu.Unlock()
	delete(ns.list, id)
}

func (ns *nativeSessions) active(uid int64, within time.Duration) []*nativeSession {
	ns.mu.Lock()
	defer ns.mu.Unlock()
	var out []*nativeSession
	for k, v := range ns.list {
		if time.Since(v.UpdatedAt) > 10*time.Minute {
			delete(ns.list, k)
			continue
		}
		if (uid == 0 || v.UserID == uid) && time.Since(v.UpdatedAt) <= within {
			out = append(out, v)
		}
	}
	return out
}

// nativeBackend adapts *native.Engine + *store.Store to watchClient for one person.
type nativeBackend struct {
	s          *Server
	u          *store.User
	account    string
	clientKey  string
	clientName string
	deviceName string
}

func (b *nativeBackend) effClientKey() string {
	if b.clientKey != "" {
		return b.clientKey
	}
	return "pocket-watch-web"
}

func nativeUserUUID(uid int64) string {
	return store.NativeID("user", strconv.FormatInt(uid, 10))
}

func (b *nativeBackend) Public(ctx context.Context) (*jellyfin.PublicInfo, error) {
	if b.s.native == nil {
		return nil, errors.New("built-in Pocket library is not configured")
	}
	st, _ := b.s.store.GetSettings(ctx, 0)
	name := st.Title
	if name == "" {
		name = "Pocket Watch"
	}
	return &jellyfin.PublicInfo{
		ServerName:             name,
		Version:                Version,
		ID:                     store.NativeID("pocket-watch-server", b.s.cfg.DataDir),
		StartupWizardCompleted: true,
	}, nil
}

func (b *nativeBackend) Me(ctx context.Context) (*jellyfin.User, error) {
	u := &jellyfin.User{
		ID:   nativeUserUUID(b.u.ID),
		Name: b.account,
	}
	u.Policy.IsAdministrator = b.u.Role == "admin"
	return u, nil
}

func (b *nativeBackend) Counts(ctx context.Context) (*jellyfin.Counts, error) {
	m, s, ep := b.s.store.NativeCounts(ctx)
	return &jellyfin.Counts{MovieCount: m, SeriesCount: s, EpisodeCount: ep}, nil
}

func (b *nativeBackend) ScanLibrary(ctx context.Context) error {
	if b.s.native == nil {
		return errors.New("built-in Pocket library is not configured")
	}
	b.s.scanNativeSoon()
	return nil
}

func (b *nativeBackend) DeleteItem(ctx context.Context, id string) error {
	it, err := b.s.store.GetNativeItem(ctx, id)
	if err != nil {
		return &jellyfin.Error{Status: 404, Msg: "not found"}
	}
	// Remove media files from disk when cleanup asks to delete an item.
	if it.Path != "" {
		switch it.Type {
		case "Movie", "Episode":
			_ = os.Remove(it.Path)
		case "Series", "Season":
			// Only remove individual episode files we indexed, never rm -rf arbitrary parent folders.
			eps, _ := b.s.store.NativeEpisodes(ctx, firstNonEmpty(it.SeriesID, it.ID), func() string {
				if it.Type == "Season" {
					return it.ID
				}
				return ""
			}())
			for _, ep := range eps {
				if ep.Path != "" {
					_ = os.Remove(ep.Path)
				}
			}
		}
	}
	return b.s.store.DeleteNativeItem(ctx, id)
}

func (b *nativeBackend) Item(ctx context.Context, id string) (*jellyfin.Item, error) {
	it, err := b.s.store.GetNativeItem(ctx, id)
	if err == nil {
		ud := b.s.store.GetNativeUserData(ctx, b.u.ID, it.ID)
		epBySeries, epBySeason := b.s.store.NativeEpisodeCounts(ctx)
		unpBySeries, unpBySeason := b.s.store.NativeUnplayedCounts(ctx, b.u.ID)
		seasonCounts := b.s.store.NativeSeriesSeasonCounts(ctx)
		people, _ := b.s.store.NativeItemPeople(ctx, it.ID)
		var series *store.NativeItem
		if it.SeriesID != "" {
			series, _ = b.s.store.GetNativeItem(ctx, it.SeriesID)
		}
		res := b.toJFItem(*it, ud, series, epBySeries, epBySeason, unpBySeries, unpBySeason, seasonCounts, people, true)
		return &res, nil
	}
	// Check Collection (BoxSet) or Playlist (per-user).
	if c, cerr := b.s.store.GetNativeCollection(ctx, id); cerr == nil {
		return b.collectionToJF(*c), nil
	}
	if p, perr := b.s.store.GetNativePlaylist(ctx, b.u.ID, id); perr == nil {
		return b.playlistToJF(*p), nil
	}
	// Virtual library root folders (Wholphin opens Movies/Shows/Collections/Playlists via GET /Items/{viewID}).
	switch id {
	case nativeMoviesViewID:
		return &jellyfin.Item{ID: nativeMoviesViewID, Name: "Movies", SortName: "Movies", Type: "CollectionFolder", MediaType: "Unknown", CollectionType: "movies", IsFolder: true, UserData: &jellyfin.UserData{Key: id, ItemID: id}}, nil
	case nativeShowsViewID:
		return &jellyfin.Item{ID: nativeShowsViewID, Name: "Shows", SortName: "Shows", Type: "CollectionFolder", MediaType: "Unknown", CollectionType: "tvshows", IsFolder: true, UserData: &jellyfin.UserData{Key: id, ItemID: id}}, nil
	case nativeCollectionsViewID:
		return &jellyfin.Item{ID: nativeCollectionsViewID, Name: "Collections", SortName: "Collections", Type: "CollectionFolder", MediaType: "Unknown", CollectionType: "boxsets", IsFolder: true, UserData: &jellyfin.UserData{Key: id, ItemID: id}}, nil
	case nativePlaylistsViewID:
		return &jellyfin.Item{ID: nativePlaylistsViewID, Name: "Playlists", SortName: "Playlists", Type: "CollectionFolder", MediaType: "Unknown", CollectionType: "playlists", IsFolder: true, UserData: &jellyfin.UserData{Key: id, ItemID: id}}, nil
	}
	// Could be a Person ID!
	if p, perr := b.s.store.GetNativePerson(ctx, id); perr == nil {
		res := jellyfin.Item{
			ID:        p.ID,
			Name:      p.Name,
			SortName:  p.Name,
			Type:      "Person",
			MediaType: "Unknown",
			ImageTags: map[string]string{"Primary": "p1"},
			UserData:  &jellyfin.UserData{Key: p.ID, ItemID: p.ID},
		}
		return &res, nil
	}
	// Could be a Genre or Studio ID!
	if all, aerr := b.s.store.AllNativeMedia(ctx); aerr == nil {
		for _, m := range all {
			if m.Studio != "" && store.NativeID("studio", m.Studio) == id {
				return &jellyfin.Item{ID: id, Name: m.Studio, SortName: m.Studio, Type: "Studio", MediaType: "Unknown", ImageTags: map[string]string{"Primary": "s1"}, UserData: &jellyfin.UserData{Key: id, ItemID: id}}, nil
			}
			for _, g := range m.Genres {
				if store.NativeID("genre", g) == id {
					return &jellyfin.Item{ID: id, Name: g, SortName: g, Type: "Genre", MediaType: "Unknown", ImageTags: map[string]string{"Primary": "g1"}, UserData: &jellyfin.UserData{Key: id, ItemID: id}}, nil
				}
			}
		}
	}
	return nil, &jellyfin.Error{Status: 404, Msg: "not found"}
}

func (b *nativeBackend) Items(ctx context.Context, q url.Values) (*jellyfin.Items, error) {
	// Person / BoxSet / Playlist collection shortcuts
	typesCSV := q.Get("IncludeItemTypes")
	parentID := strings.TrimSpace(q.Get("ParentId"))
	if strings.EqualFold(typesCSV, "BoxSet") || parentID == nativeCollectionsViewID {
		cols, err := b.s.store.ListNativeCollections(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]jellyfin.Item, 0, len(cols))
		for _, c := range cols {
			out = append(out, *b.collectionToJF(c))
		}
		return &jellyfin.Items{Items: out, TotalRecordCount: len(out)}, nil
	}
	if strings.EqualFold(typesCSV, "Playlist") || parentID == nativePlaylistsViewID {
		pls, err := b.s.store.ListNativePlaylists(ctx, b.u.ID)
		if err != nil {
			return nil, err
		}
		out := make([]jellyfin.Item, 0, len(pls))
		for _, p := range pls {
			out = append(out, *b.playlistToJF(p))
		}
		return &jellyfin.Items{Items: out, TotalRecordCount: len(out)}, nil
	}
	if parentID != "" && parentID != nativeMoviesViewID && parentID != nativeShowsViewID {
		if _, cerr := b.s.store.GetNativeCollection(ctx, parentID); cerr == nil {
			raw, _ := b.s.store.NativeCollectionItems(ctx, parentID)
			return b.wrapItems(ctx, raw), nil
		}
		if _, perr := b.s.store.GetNativePlaylist(ctx, b.u.ID, parentID); perr == nil {
			raw, _ := b.s.store.NativePlaylistItems(ctx, b.u.ID, parentID)
			return b.wrapItems(ctx, raw), nil
		}
	}
	if strings.EqualFold(typesCSV, "Person") {
		term := strings.TrimSpace(q.Get("SearchTerm"))
		lim, _ := strconv.Atoi(q.Get("Limit"))
		if lim <= 0 {
			lim = 20
		}
		people, err := b.s.store.SearchNativePeople(ctx, term, lim)
		if err != nil {
			return nil, err
		}
		out := make([]jellyfin.Item, 0, len(people))
		for _, p := range people {
			it := jellyfin.Item{
				ID:        p.ID,
				Name:      p.Name,
				SortName:  p.Name,
				Type:      "Person",
				MediaType: "Unknown",
				ImageTags: map[string]string{"Primary": "p1"},
				UserData:  &jellyfin.UserData{Key: p.ID, ItemID: p.ID},
			}
			out = append(out, it)
		}
		return &jellyfin.Items{Items: out, TotalRecordCount: len(out)}, nil
	}

	var raw []store.NativeItem
	var err error
	if idsRaw := strings.TrimSpace(q.Get("Ids")); idsRaw != "" {
		raw, err = b.s.store.NativeItemsByIDs(ctx, splitCSV(idsRaw))
	} else if pids := strings.TrimSpace(q.Get("PersonIds")); pids != "" {
		var ids []string
		for _, pid := range splitCSV(pids) {
			found, _ := b.s.store.NativeItemIDsByPerson(ctx, pid)
			ids = append(ids, found...)
		}
		raw, err = b.s.store.NativeItemsByIDs(ctx, ids)
	} else {
		raw, err = b.s.store.AllNativeMedia(ctx)
	}
	if err != nil {
		return nil, err
	}

	typeSet := csvSet(typesCSV)
	genreSet := csvSet(q.Get("Genres"))
	genreIDSet := csvSet(q.Get("GenreIds"))
	studioSet := csvSet(q.Get("Studios"))
	studioIDSet := csvSet(q.Get("StudioIds"))
	yearSet := csvSet(q.Get("Years"))
	filterSet := csvSet(q.Get("Filters"))
	imageTypeSet := csvSet(q.Get("ImageTypes"))
	searchTerm := strings.ToLower(strings.TrimSpace(q.Get("SearchTerm")))
	startsWith := strings.ToLower(q.Get("NameStartsWith"))
	lessThan := strings.ToLower(q.Get("NameLessThan"))

	udMap := b.s.store.AllNativeUserData(ctx, b.u.ID)
	epBySeries, epBySeason := b.s.store.NativeEpisodeCounts(ctx)
	unpBySeries, unpBySeason := b.s.store.NativeUnplayedCounts(ctx, b.u.ID)
	seasonCounts := b.s.store.NativeSeriesSeasonCounts(ctx)

	seriesMap := map[string]*store.NativeItem{}
	for i := range raw {
		if raw[i].Type == "Series" {
			cp := raw[i]
			seriesMap[cp.ID] = &cp
		}
	}

	// Support virtual parent folder IDs (movies-root / shows-root) for Jellyfin TV clients.
	var filtered []jellyfin.Item
	for _, it := range raw {
		if len(typeSet) > 0 && !typeSet[strings.ToLower(it.Type)] {
			continue
		}
		if parentID != "" {
			switch parentID {
			case nativeMoviesViewID:
				if it.Type != "Movie" {
					continue
				}
			case nativeShowsViewID:
				if it.Type != "Series" && it.Type != "Season" && it.Type != "Episode" {
					continue
				}
				if len(typeSet) == 0 && !strings.EqualFold(q.Get("Recursive"), "true") && it.Type != "Series" {
					continue
				}
			default:
				if it.SeriesID != parentID && it.SeasonID != parentID {
					continue
				}
			}
		}
		if len(genreSet) > 0 || len(genreIDSet) > 0 {
			matched := false
			for _, g := range it.Genres {
				if genreSet[strings.ToLower(g)] || genreIDSet[store.NativeID("genre", g)] {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		if len(studioSet) > 0 || len(studioIDSet) > 0 {
			if it.Studio == "" || (!studioSet[strings.ToLower(it.Studio)] && !studioIDSet[store.NativeID("studio", it.Studio)]) {
				continue
			}
		}
		if len(yearSet) > 0 && !yearSet[strconv.Itoa(it.Year)] {
			continue
		}
		if searchTerm != "" {
			hay := strings.ToLower(it.Name + " " + it.OriginalTitle + " " + it.SeriesName)
			if !strings.Contains(hay, searchTerm) {
				continue
			}
		}
		if startsWith != "" && !strings.HasPrefix(strings.ToLower(it.SortName), startsWith) {
			continue
		}
		if lessThan != "" && strings.ToLower(it.SortName) >= lessThan {
			continue
		}

		ud := udMap[it.ID]
		jf := b.toJFItem(it, ud, seriesMap[it.SeriesID], epBySeries, epBySeason, unpBySeries, unpBySeason, seasonCounts, nil, false)
		// Apply user filters (IsPlayed, IsUnplayed, IsFavorite, IsResumable).
		if len(filterSet) > 0 {
			played := jf.UserData != nil && jf.UserData.Played
			fav := jf.UserData != nil && jf.UserData.IsFavorite
			resumable := jf.UserData != nil && jf.UserData.PlaybackPositionTicks > 0 && !played
			if filterSet["isplayed"] && !played {
				continue
			}
			if filterSet["isunplayed"] && played {
				continue
			}
			if filterSet["isfavorite"] && !fav {
				continue
			}
			if filterSet["isresumable"] && !resumable {
				continue
			}
		}
		// Filter by required image types (e.g. Wholphin sends imageTypes=Backdrop
		// when picking random genre artwork, and crashes if BackdropImageTags is empty).
		if len(imageTypeSet) > 0 {
			hasAny := false
			if imageTypeSet["backdrop"] && len(jf.BackdropImageTags) > 0 {
				hasAny = true
			}
			if imageTypeSet["primary"] && jf.ImageTags["Primary"] != "" {
				hasAny = true
			}
			if imageTypeSet["thumb"] && jf.ImageTags["Thumb"] != "" {
				hasAny = true
			}
			if imageTypeSet["logo"] && jf.ImageTags["Logo"] != "" {
				hasAny = true
			}
			if !hasAny {
				continue
			}
		}
		filtered = append(filtered, jf)
	}

	sortItems(filtered, q.Get("SortBy"), q.Get("SortOrder"))
	total := len(filtered)
	start, _ := strconv.Atoi(q.Get("StartIndex"))
	if start < 0 {
		start = 0
	}
	if start > total {
		start = total
	}
	filtered = filtered[start:]
	if limRaw := strings.TrimSpace(q.Get("Limit")); limRaw != "" {
		if lim, err := strconv.Atoi(limRaw); err == nil && lim >= 0 && lim < len(filtered) {
			filtered = filtered[:lim]
		}
	}
	if filtered == nil {
		filtered = []jellyfin.Item{}
	}
	return &jellyfin.Items{Items: filtered, TotalRecordCount: total, StartIndex: start}, nil
}

func (b *nativeBackend) Resume(ctx context.Context, limit int) (*jellyfin.Items, error) {
	items, err := b.s.store.NativeResumable(ctx, b.u.ID, limit)
	if err != nil {
		return nil, err
	}
	return b.wrapItems(ctx, items), nil
}

func (b *nativeBackend) NextUp(ctx context.Context, seriesID string, limit int, rewatching bool) (*jellyfin.Items, error) {
	if limit <= 0 {
		limit = 20
	}
	all, err := b.s.store.AllNativeMedia(ctx)
	if err != nil {
		return nil, err
	}
	udMap := b.s.store.AllNativeUserData(ctx, b.u.ID)

	seriesMap := map[string]*store.NativeItem{}
	epsBySeries := map[string][]store.NativeItem{}
	for i := range all {
		switch all[i].Type {
		case "Series":
			cp := all[i]
			seriesMap[cp.ID] = &cp
		case "Episode":
			if seriesID != "" && all[i].SeriesID != seriesID {
				continue
			}
			epsBySeries[all[i].SeriesID] = append(epsBySeries[all[i].SeriesID], all[i])
		}
	}

	type cand struct {
		ep       store.NativeItem
		lastDate string
	}
	var cands []cand
	for sid, eps := range epsBySeries {
		sort.Slice(eps, func(i, j int) bool {
			si, sj := intPtrVal(eps[i].SeasonNum), intPtrVal(eps[j].SeasonNum)
			if si != sj {
				return si < sj
			}
			return intPtrVal(eps[i].EpisodeNum) < intPtrVal(eps[j].EpisodeNum)
		})
		// Filter out Specials (Season 0) for normal Next Up flow.
		regular := make([]store.NativeItem, 0, len(eps))
		for _, ep := range eps {
			if intPtrVal(ep.SeasonNum) > 0 {
				regular = append(regular, ep)
			}
		}
		if len(regular) == 0 {
			regular = eps
		}
		lastWatchedIdx := -1
		lastDate := ""
		for i, ep := range regular {
			ud := udMap[ep.ID]
			if ud.Played {
				lastWatchedIdx = i
				if ud.LastPlayedDate > lastDate {
					lastDate = ud.LastPlayedDate
				}
			}
		}
		if lastWatchedIdx < 0 {
			// If asking for a specific show, offer S01E01.
			if seriesID != "" && len(regular) > 0 {
				cands = append(cands, cand{ep: regular[0]})
			}
			continue
		}
		// Find first unwatched episode after the last watched episode.
		found := false
		for i := lastWatchedIdx + 1; i < len(regular); i++ {
			ud := udMap[regular[i].ID]
			if !ud.Played && ud.PositionTicks == 0 {
				cands = append(cands, cand{ep: regular[i], lastDate: lastDate})
				found = true
				break
			}
		}
		if !found && rewatching && seriesID != "" && len(regular) > 0 {
			cands = append(cands, cand{ep: regular[0], lastDate: lastDate})
		}
		_ = sid
	}

	sort.Slice(cands, func(i, j int) bool {
		return cands[i].lastDate > cands[j].lastDate
	})
	if len(cands) > limit {
		cands = cands[:limit]
	}
	raw := make([]store.NativeItem, 0, len(cands))
	for _, c := range cands {
		raw = append(raw, c.ep)
	}
	return b.wrapItems(ctx, raw), nil
}

func (b *nativeBackend) Latest(ctx context.Context, types string, limit int) ([]jellyfin.Item, error) {
	if limit <= 0 {
		limit = 20
	}
	if strings.EqualFold(types, "Episode") {
		// Group latest episodes by show (just like Jellyfin GroupItems=true).
		eps, err := b.s.store.NativeLatest(ctx, "Episode", limit*6)
		if err != nil {
			return nil, err
		}
		var seriesIDs []string
		seen := map[string]bool{}
		for _, ep := range eps {
			if ep.SeriesID != "" && !seen[ep.SeriesID] {
				seen[ep.SeriesID] = true
				seriesIDs = append(seriesIDs, ep.SeriesID)
				if len(seriesIDs) >= limit {
					break
				}
			}
		}
		shows, err := b.s.store.NativeItemsByIDs(ctx, seriesIDs)
		if err != nil {
			return nil, err
		}
		byID := map[string]store.NativeItem{}
		for _, sh := range shows {
			byID[sh.ID] = sh
		}
		ordered := make([]store.NativeItem, 0, len(seriesIDs))
		for _, id := range seriesIDs {
			if sh, ok := byID[id]; ok {
				ordered = append(ordered, sh)
			}
		}
		return b.wrapItems(ctx, ordered).Items, nil
	}
	typ := "Movie"
	if strings.EqualFold(types, "Series") {
		typ = "Series"
	}
	items, err := b.s.store.NativeLatest(ctx, typ, limit)
	if err != nil {
		return nil, err
	}
	return b.wrapItems(ctx, items).Items, nil
}

func (b *nativeBackend) Seasons(ctx context.Context, seriesID string) (*jellyfin.Items, error) {
	seasons, err := b.s.store.NativeSeasons(ctx, seriesID)
	if err != nil {
		return nil, err
	}
	return b.wrapItems(ctx, seasons), nil
}

func (b *nativeBackend) Episodes(ctx context.Context, seriesID, seasonID string) (*jellyfin.Items, error) {
	eps, err := b.s.store.NativeEpisodes(ctx, seriesID, seasonID)
	if err != nil {
		return nil, err
	}
	return b.wrapItems(ctx, eps), nil
}

func (b *nativeBackend) Similar(ctx context.Context, id string, limit int) (*jellyfin.Items, error) {
	if limit <= 0 {
		limit = 16
	}
	target, err := b.s.store.GetNativeItem(ctx, id)
	if err != nil {
		return &jellyfin.Items{Items: []jellyfin.Item{}}, nil
	}
	pool, err := b.s.store.NativeItemsByType(ctx, target.Type)
	if err != nil {
		return nil, err
	}
	tGenres := map[string]bool{}
	for _, g := range target.Genres {
		tGenres[strings.ToLower(g)] = true
	}
	type scored struct {
		it    store.NativeItem
		score int
	}
	var cands []scored
	for _, x := range pool {
		if x.ID == target.ID {
			continue
		}
		sc := 0
		for _, g := range x.Genres {
			if tGenres[strings.ToLower(g)] {
				sc += 3
			}
		}
		if target.Studio != "" && strings.EqualFold(target.Studio, x.Studio) {
			sc += 2
		}
		if target.Year > 0 && x.Year > 0 {
			diff := target.Year - x.Year
			if diff < 0 {
				diff = -diff
			}
			if diff <= 5 {
				sc++
			}
		}
		if sc > 0 {
			cands = append(cands, scored{it: x, score: sc})
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		return cands[i].it.CommunityRating > cands[j].it.CommunityRating
	})
	if len(cands) > limit {
		cands = cands[:limit]
	}
	raw := make([]store.NativeItem, 0, len(cands))
	for _, c := range cands {
		raw = append(raw, c.it)
	}
	return b.wrapItems(ctx, raw), nil
}

func (b *nativeBackend) Genres(ctx context.Context, types string) (*jellyfin.Items, error) {
	typ := ""
	if strings.EqualFold(types, "Movie") {
		typ = "Movie"
	} else if strings.EqualFold(types, "Series") {
		typ = "Series"
	}
	names, err := b.s.store.NativeGenres(ctx, typ)
	if err != nil {
		return nil, err
	}
	out := make([]jellyfin.Item, 0, len(names))
	for _, g := range names {
		gid := store.NativeID("genre", g)
		out = append(out, jellyfin.Item{
			ID:        gid,
			Name:      g,
			SortName:  g,
			Type:      "Genre",
			MediaType: "Unknown",
			ImageTags: map[string]string{"Primary": "g1"},
			UserData:  &jellyfin.UserData{Key: gid, ItemID: gid},
		})
	}
	return &jellyfin.Items{Items: out, TotalRecordCount: len(out)}, nil
}

func (b *nativeBackend) genresPaged(ctx context.Context, q url.Values) (*jellyfin.Items, error) {
	typ := q.Get("IncludeItemTypes")
	if typ == "" {
		switch q.Get("ParentId") {
		case nativeMoviesViewID:
			typ = "Movie"
		case nativeShowsViewID:
			typ = "Series"
		}
	}
	res, err := b.Genres(ctx, typ)
	if err != nil || res == nil {
		return res, err
	}
	return paginateItems(res.Items, q), nil
}

func paginateItems(items []jellyfin.Item, q url.Values) *jellyfin.Items {
	if lessThan := strings.ToLower(q.Get("NameLessThan")); lessThan != "" {
		var kept []jellyfin.Item
		for _, it := range items {
			if strings.ToLower(it.SortName) < lessThan {
				kept = append(kept, it)
			}
		}
		items = kept
	}
	if startsWith := strings.ToLower(q.Get("NameStartsWith")); startsWith != "" {
		var kept []jellyfin.Item
		for _, it := range items {
			if strings.HasPrefix(strings.ToLower(it.SortName), startsWith) {
				kept = append(kept, it)
			}
		}
		items = kept
	}
	total := len(items)
	start, _ := strconv.Atoi(q.Get("StartIndex"))
	if start < 0 {
		start = 0
	}
	if start > total {
		start = total
	}
	end := total
	if limRaw := strings.TrimSpace(q.Get("Limit")); limRaw != "" {
		if lim, err := strconv.Atoi(limRaw); err == nil && lim >= 0 && start+lim < end {
			end = start + lim
		}
	}
	page := items[start:end]
	if page == nil {
		page = []jellyfin.Item{}
	}
	return &jellyfin.Items{Items: page, TotalRecordCount: total, StartIndex: start}
}

func (b *nativeBackend) studios(ctx context.Context, q url.Values) (*jellyfin.Items, error) {
	all, err := b.s.store.AllNativeMedia(ctx)
	if err != nil {
		return nil, err
	}
	wantType := strings.ToLower(q.Get("IncludeItemTypes"))
	if wantType == "" {
		switch q.Get("ParentId") {
		case nativeMoviesViewID:
			wantType = "movie"
		case nativeShowsViewID:
			wantType = "series"
		}
	}
	seen := map[string]string{}
	for _, it := range all {
		if it.Studio == "" || (it.Type != "Movie" && it.Type != "Series") {
			continue
		}
		if wantType != "" && !strings.Contains(wantType, strings.ToLower(it.Type)) {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(it.Studio))
		if _, ok := seen[key]; !ok {
			seen[key] = strings.TrimSpace(it.Studio)
		}
	}
	names := make([]string, 0, len(seen))
	for _, n := range seen {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool { return strings.ToLower(names[i]) < strings.ToLower(names[j]) })
	out := make([]jellyfin.Item, 0, len(names))
	for _, name := range names {
		sid := store.NativeID("studio", name)
		out = append(out, jellyfin.Item{
			ID:        sid,
			Name:      name,
			SortName:  name,
			Type:      "Studio",
			MediaType: "Unknown",
			ImageTags: map[string]string{"Primary": "s1"},
			UserData:  &jellyfin.UserData{Key: sid, ItemID: sid},
		})
	}
	return paginateItems(out, q), nil
}

func (b *nativeBackend) filtersLegacy(ctx context.Context, q url.Values) map[string]any {
	all, _ := b.s.store.AllNativeMedia(ctx)
	wantType := strings.ToLower(q.Get("IncludeItemTypes"))
	if wantType == "" {
		switch q.Get("ParentId") {
		case nativeMoviesViewID:
			wantType = "movie"
		case nativeShowsViewID:
			wantType = "series"
		}
	}
	gMap, rMap, yMap := map[string]bool{}, map[string]bool{}, map[int]bool{}
	for _, it := range all {
		if it.Type != "Movie" && it.Type != "Series" {
			continue
		}
		if wantType != "" && !strings.Contains(wantType, strings.ToLower(it.Type)) {
			continue
		}
		for _, g := range it.Genres {
			if g != "" {
				gMap[g] = true
			}
		}
		if it.OfficialRating != "" {
			rMap[it.OfficialRating] = true
		}
		if it.Year > 1800 {
			yMap[it.Year] = true
		}
	}
	genres := make([]string, 0, len(gMap))
	for g := range gMap {
		genres = append(genres, g)
	}
	sort.Strings(genres)
	ratings := make([]string, 0, len(rMap))
	for r := range rMap {
		ratings = append(ratings, r)
	}
	sort.Strings(ratings)
	years := make([]int, 0, len(yMap))
	for y := range yMap {
		years = append(years, y)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(years)))
	return map[string]any{"Genres": genres, "Tags": []string{}, "OfficialRatings": ratings, "Years": years}
}

func (b *nativeBackend) filters2(ctx context.Context, q url.Values) map[string]any {
	all, _ := b.s.store.AllNativeMedia(ctx)
	wantType := strings.ToLower(q.Get("IncludeItemTypes"))
	if wantType == "" {
		switch q.Get("ParentId") {
		case nativeMoviesViewID:
			wantType = "movie"
		case nativeShowsViewID:
			wantType = "series"
		}
	}
	gMap := map[string]bool{}
	for _, it := range all {
		if it.Type != "Movie" && it.Type != "Series" {
			continue
		}
		if wantType != "" && !strings.Contains(wantType, strings.ToLower(it.Type)) {
			continue
		}
		for _, g := range it.Genres {
			if g != "" {
				gMap[g] = true
			}
		}
	}
	names := make([]string, 0, len(gMap))
	for g := range gMap {
		names = append(names, g)
	}
	sort.Strings(names)
	genres := make([]jellyfin.NameID, 0, len(names))
	for _, g := range names {
		genres = append(genres, jellyfin.NameID{Name: g, ID: store.NativeID("genre", g)})
	}
	return map[string]any{"Genres": genres, "Tags": []string{}}
}

func (b *nativeBackend) SetPlayed(ctx context.Context, id string, played bool) error {
	if err := b.s.store.SetNativePlayed(ctx, b.u.ID, id, played); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return &jellyfin.Error{Status: 404, Msg: "not found"}
		}
		return err
	}
	return nil
}

func (b *nativeBackend) SetFavorite(ctx context.Context, id string, fav bool) error {
	if err := b.s.store.SetNativeFavorite(ctx, b.u.ID, id, fav); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return &jellyfin.Error{Status: 404, Msg: "not found"}
		}
		return err
	}
	return nil
}

func (b *nativeBackend) SaveUserData(ctx context.Context, id string, data map[string]any) error {
	if _, err := b.s.store.GetNativeItem(ctx, id); err != nil {
		return &jellyfin.Error{Status: 404, Msg: "not found"}
	}
	cur := b.s.store.GetNativeUserData(ctx, b.u.ID, id)
	stalePos := false
	if v, ok := data["PlaybackPositionTicks"]; ok {
		newPos := anyInt64(v)
		if b.s.nativeSess.isStaleUserDataPosition(b.u.ID, id, b.effClientKey(), newPos, cur.PositionTicks, cur.Played) {
			stalePos = true
			if b.s.log != nil {
				b.s.log.Info("ignoring stale UserData position from non-owner device", "item_id", id, "client", b.effClientKey(), "stale_pos_s", newPos/jellyfin.Ticks, "kept_pos_s", cur.PositionTicks/jellyfin.Ticks)
			}
		} else {
			cur.PositionTicks = newPos
		}
	}
	if v, ok := data["Played"].(bool); ok {
		if !(stalePos && !v) {
			cur.Played = v
			if v && cur.PlayCount == 0 {
				cur.PlayCount = 1
			}
		}
	}
	if v, ok := data["PlayCount"]; ok && !stalePos {
		cur.PlayCount = int(anyInt64(v))
	}
	if v, ok := data["IsFavorite"].(bool); ok {
		cur.IsFavorite = v
	}
	if stalePos {
		// Only persist non-position changes (e.g. IsFavorite) if any were included.
		if _, hasFav := data["IsFavorite"]; !hasFav {
			return nil
		}
	}
	if v, ok := data["LastPlayedDate"].(string); ok && v != "" {
		cur.LastPlayedDate = v
	} else {
		cur.LastPlayedDate = store.Now()
	}
	return b.s.store.SaveNativeUserData(ctx, cur)
}

func (b *nativeBackend) PlaybackInfo(ctx context.Context, id string, body map[string]any) (*jellyfin.PlaybackInfo, error) {
	if b.s.native == nil {
		return nil, errors.New("built-in Pocket library is not configured")
	}
	it, err := b.s.store.GetNativeItem(ctx, id)
	if err != nil {
		return nil, &jellyfin.Error{Status: 404, Msg: "not found"}
	}
	pi, err := b.s.native.DecidePlayback(it, body)
	if err == nil && pi != nil {
		b.s.nativeSess.claim(b.u.ID, it.ID, pi.PlaySessionID, b.effClientKey())
	}
	return pi, err
}

func (b *nativeBackend) Report(ctx context.Context, kind string, body map[string]any) error {
	_, err := b.reportChecked(ctx, kind, body)
	return err
}

// reportChecked saves playback progress unless the report comes from a superseded or
// stale background session on another device. Returns true when progress was accepted.
func (b *nativeBackend) reportChecked(ctx context.Context, kind string, body map[string]any) (bool, error) {
	itemID, _ := body["ItemId"].(string)
	sessID, _ := body["PlaySessionId"].(string)
	if itemID == "" {
		return false, nil
	}
	posTicks := anyInt64(body["PositionTicks"])
	paused, _ := body["IsPaused"].(bool)
	it, err := b.s.store.GetNativeItem(ctx, itemID)
	if err != nil {
		return false, nil
	}
	st, _ := b.s.store.GetSettings(ctx, b.u.ID)
	pct := st.Completion
	if pct < 50 || pct > 100 {
		pct = 90
	}
	ud := b.s.store.GetNativeUserData(ctx, b.u.ID, itemID)
	clientKey := b.effClientKey()
	lkind := strings.ToLower(kind)
	if lkind == "" {
		// Fresh playback start (/Sessions/Playing) claims ownership for this device/session.
		b.s.nativeSess.claim(b.u.ID, itemID, sessID, clientKey)
	} else if stale, reason := b.s.nativeSess.isStaleReport(b.u.ID, itemID, sessID, clientKey, kind, paused, posTicks, ud.PositionTicks); stale {
		if b.s.log != nil {
			b.s.log.Info("ignoring stale playback report", "kind", kind, "reason", reason, "item_id", itemID, "client", clientKey, "stale_pos_s", posTicks/jellyfin.Ticks, "kept_pos_s", ud.PositionTicks/jellyfin.Ticks)
		}
		return false, nil
	}

	ud.LastPlayedDate = store.Now()
	done := it.RunTimeTicks > 0 && posTicks*100 >= it.RunTimeTicks*int64(pct)

	switch lkind {
	case "stopped":
		if sessID != "" {
			b.s.nativeSess.remove(sessID)
			if b.s.native != nil {
				b.s.native.StopTranscode(sessID)
			}
		}
		if done {
			ud.Played = true
			ud.PlayCount++
			ud.PositionTicks = 0
		} else if posTicks >= 15*jellyfin.Ticks {
			ud.PositionTicks = posTicks
		}
	default:
		if sessID != "" {
			b.s.nativeSess.set(&nativeSession{
				SessionID:  sessID,
				UserID:     b.u.ID,
				UserName:   b.account,
				ClientName: firstNonEmpty(b.clientName, "Pocket Watch"),
				DeviceName: b.deviceName,
				ItemID:     itemID,
				Position:   posTicks,
				IsPaused:   paused,
			})
		}
		if done {
			ud.Played = true
			if ud.PlayCount == 0 {
				ud.PlayCount = 1
			}
			ud.PositionTicks = 0
		} else if posTicks > 0 {
			ud.PositionTicks = posTicks
		}
	}
	return true, b.s.store.SaveNativeUserData(ctx, ud)
}

func (b *nativeBackend) StopEncoding(ctx context.Context, playSessionID string) error {
	if b.s.native != nil && playSessionID != "" {
		b.s.native.StopTranscode(playSessionID)
	}
	return nil
}

// Segments returns persisted auto-detected (audio fingerprint / black-frame) and chapter segments.
func (b *nativeBackend) Segments(ctx context.Context, id string) ([]jellyfin.Segment, error) {
	if rows, err := b.s.store.NativeSegments(ctx, id); err == nil && len(rows) > 0 {
		out := make([]jellyfin.Segment, 0, len(rows))
		for _, sg := range rows {
			out = append(out, jellyfin.Segment{
				ID:         store.NativeID("seg", id, sg.Type, strconv.FormatInt(sg.StartTicks, 10)),
				ItemID:     id,
				Type:       sg.Type,
				StartTicks: sg.StartTicks,
				EndTicks:   sg.EndTicks,
			})
		}
		return out, nil
	}
	it, err := b.s.store.GetNativeItem(ctx, id)
	if err != nil || it.ChaptersJSON == "" || it.ChaptersJSON == "[]" {
		return nil, nil
	}
	var chs []jellyfin.Chapter
	if json.Unmarshal([]byte(it.ChaptersJSON), &chs) != nil || len(chs) == 0 {
		return nil, nil
	}
	var segs []jellyfin.Segment
	for i, ch := range chs {
		low := strings.ToLower(strings.TrimSpace(ch.Name))
		var typ string
		switch {
		case low == "intro" || low == "opening" || low == "opening credits" || low == "theme" || low == "op":
			typ = "Intro"
		case low == "recap" || low == "previously on":
			typ = "Recap"
		case low == "credits" || low == "end credits" || low == "outro" || low == "ending" || low == "ed":
			typ = "Outro"
		}
		if typ == "" {
			continue
		}
		end := it.RunTimeTicks
		if i+1 < len(chs) {
			end = chs[i+1].StartPositionTicks
		}
		if end > ch.StartPositionTicks {
			segs = append(segs, jellyfin.Segment{
				ID:         store.NativeID("seg", id, typ, strconv.FormatInt(ch.StartPositionTicks, 10)),
				ItemID:     id,
				Type:       typ,
				StartTicks: ch.StartPositionTicks,
				EndTicks:   end,
			})
		}
	}
	return segs, nil
}

// ---- conversion helpers ----

func (b *nativeBackend) wrapItems(ctx context.Context, items []store.NativeItem) *jellyfin.Items {
	if len(items) == 0 {
		return &jellyfin.Items{Items: []jellyfin.Item{}}
	}
	ids := make([]string, 0, len(items))
	seriesIDs := map[string]bool{}
	for _, it := range items {
		ids = append(ids, it.ID)
		if it.SeriesID != "" {
			seriesIDs[it.SeriesID] = true
		}
	}
	udMap := b.s.store.NativeUserDataMap(ctx, b.u.ID, ids)
	epBySeries, epBySeason := b.s.store.NativeEpisodeCounts(ctx)
	unpBySeries, unpBySeason := b.s.store.NativeUnplayedCounts(ctx, b.u.ID)
	seasonCounts := b.s.store.NativeSeriesSeasonCounts(ctx)

	seriesMap := map[string]*store.NativeItem{}
	if len(seriesIDs) > 0 {
		sids := make([]string, 0, len(seriesIDs))
		for id := range seriesIDs {
			sids = append(sids, id)
		}
		if shows, err := b.s.store.NativeItemsByIDs(ctx, sids); err == nil {
			for i := range shows {
				cp := shows[i]
				seriesMap[cp.ID] = &cp
			}
		}
	}

	out := make([]jellyfin.Item, 0, len(items))
	for _, it := range items {
		out = append(out, b.toJFItem(it, udMap[it.ID], seriesMap[it.SeriesID], epBySeries, epBySeason, unpBySeries, unpBySeason, seasonCounts, nil, false))
	}
	return &jellyfin.Items{Items: out, TotalRecordCount: len(out)}
}

func (b *nativeBackend) toJFItem(
	it store.NativeItem,
	ud store.NativeUserData,
	series *store.NativeItem,
	epBySeries, epBySeason, unpBySeries, unpBySeason, seasonCounts map[string]int,
	people []store.NativePerson,
	full bool,
) jellyfin.Item {
	tag := "v3" + firstNonEmpty(it.ImageTag, "1")
	imgTags := map[string]string{}
	var backdropTags []string
	if it.Type == "Episode" {
		if it.ThumbPath != "" || it.Path != "" {
			imgTags["Primary"] = tag
		}
	} else {
		if it.PosterPath != "" {
			imgTags["Primary"] = tag
		}
		if it.ThumbPath != "" {
			imgTags["Thumb"] = tag
		}
		if it.LogoPath != "" {
			imgTags["Logo"] = tag
		}
		if it.BackdropPath != "" {
			backdropTags = []string{tag}
		}
	}

	jf := jellyfin.Item{
		ID:                it.ID,
		Name:              it.Name,
		OriginalTitle:     it.OriginalTitle,
		SortName:          it.SortName,
		Type:              it.Type,
		MediaType:         jfMediaType(it.Type),
		IsFolder:          it.Type == "Series" || it.Type == "Season",
		ProductionYear:    it.Year,
		PremiereDate:      normalizeJFDate(it.PremiereDate),
		EndDate:           normalizeJFDate(it.EndDate),
		DateCreated:       normalizeJFDate(it.DateCreated),
		Status:            it.Status,
		OfficialRating:    it.OfficialRating,
		CommunityRating:   it.CommunityRating,
		CriticRating:      it.CriticRating,
		RunTimeTicks:      it.RunTimeTicks,
		Overview:          it.Overview,
		Genres:            it.Genres,
		SeriesID:          it.SeriesID,
		SeriesName:        it.SeriesName,
		SeasonID:          it.SeasonID,
		ImageTags:         imgTags,
		BackdropImageTags: backdropTags,
		ProviderIDs:       map[string]string{},
	}
	if it.Tagline != "" {
		jf.Taglines = []string{it.Tagline}
	}
	if len(it.Genres) > 0 {
		for _, g := range it.Genres {
			if g != "" {
				jf.GenreItems = append(jf.GenreItems, jellyfin.NameID{Name: g, ID: store.NativeID("genre", g)})
			}
		}
	}
	if it.Studio != "" {
		jf.Studios = []jellyfin.NameID{{Name: it.Studio, ID: store.NativeID("studio", it.Studio)}}
	}
	if it.TMDBID != "" {
		jf.ProviderIDs["Tmdb"] = it.TMDBID
	}
	if it.IMDBID != "" {
		jf.ProviderIDs["Imdb"] = it.IMDBID
	}
	if it.TVDBID != "" {
		jf.ProviderIDs["Tvdb"] = it.TVDBID
	}
	switch it.Type {
	case "Series":
		jf.ChildCount = seasonCounts[it.ID]
		jf.RecursiveItemCount = epBySeries[it.ID]
		jf.PrimaryImageAspectRatio = 0.6667
	case "Season":
		jf.IndexNumber = it.SeasonNum
		jf.ChildCount = epBySeason[it.ID]
		jf.RecursiveItemCount = epBySeason[it.ID]
		jf.PrimaryImageAspectRatio = 0.6667
		if series != nil && series.PosterPath != "" {
			jf.SeriesPrimaryImageTag = "v3" + firstNonEmpty(series.ImageTag, "1")
		}
		if series != nil && series.BackdropPath != "" {
			jf.ParentBackdropItemID = series.ID
			jf.ParentBackdropImageTags = []string{"v3" + firstNonEmpty(series.ImageTag, "1")}
		}
	case "Episode":
		jf.ParentIndexNumber = it.SeasonNum
		jf.IndexNumber = it.EpisodeNum
		jf.IndexNumberEnd = it.EpisodeEnd
		jf.PrimaryImageAspectRatio = 1.7778
		if it.SeasonNum != nil {
			jf.SeasonName = fmt.Sprintf("Season %d", *it.SeasonNum)
		}
		if series != nil {
			if series.PosterPath != "" {
				jf.SeriesPrimaryImageTag = "v3" + firstNonEmpty(series.ImageTag, "1")
			}
			if series.BackdropPath != "" {
				jf.ParentBackdropItemID = series.ID
				jf.ParentBackdropImageTags = []string{"v3" + firstNonEmpty(series.ImageTag, "1")}
			}
			if series.LogoPath != "" {
				jf.ParentLogoItemID = series.ID
				jf.ParentLogoImageTag = "v3" + firstNonEmpty(series.ImageTag, "1")
			}
		}
	case "Movie":
		jf.PrimaryImageAspectRatio = 0.6667
	}

	jud := &jellyfin.UserData{
		PlaybackPositionTicks: ud.PositionTicks,
		PlayCount:             ud.PlayCount,
		IsFavorite:            ud.IsFavorite,
		Played:                ud.Played,
		Key:                   it.ID,
		ItemID:                it.ID,
		LastPlayedDate:        normalizeJFDate(ud.LastPlayedDate),
	}
	if it.Type == "Series" {
		unp := unpBySeries[it.ID]
		jud.UnplayedItemCount = &unp
		if epBySeries[it.ID] > 0 && unp == 0 {
			jud.Played = true
		}
	} else if it.Type == "Season" {
		unp := unpBySeason[it.ID]
		jud.UnplayedItemCount = &unp
		if epBySeason[it.ID] > 0 && unp == 0 {
			jud.Played = true
		}
	} else if it.RunTimeTicks > 0 && ud.PositionTicks > 0 {
		pct := float64(ud.PositionTicks) * 100 / float64(it.RunTimeTicks)
		if pct > 100 {
			pct = 100
		}
		jud.PlayedPercentage = &pct
	}
	jf.UserData = jud

	if full || it.Type == "Movie" || it.Type == "Episode" {
		if it.Path != "" {
			var streams []jellyfin.MediaStream
			_ = json.Unmarshal([]byte(it.StreamsJSON), &streams)
			normalizeMediaStreams(streams)
			if streams == nil {
				streams = []jellyfin.MediaStream{}
			}
			defAudio := -1
			for _, st := range streams {
				if st.Type == "Audio" && st.IsDefault {
					defAudio = st.Index
					break
				}
			}
			if defAudio < 0 {
				for _, st := range streams {
					if st.Type == "Audio" {
						defAudio = st.Index
						break
					}
				}
			}
			ms := jellyfin.MediaSource{
				Protocol:               "File",
				Type:                   "Default",
				ID:                     it.ID,
				Name:                   filepath.Base(it.Path),
				Container:              it.Container,
				Size:                   it.FileSize,
				Bitrate:                it.Bitrate,
				RunTimeTicks:           it.RunTimeTicks,
				ETag:                   tag,
				MediaStreams:           streams,
				SupportsDirectPlay:     true,
				SupportsDirectStream:   true,
				SupportsTranscoding:    true,
				SupportsProbing:        true,
				TranscodingSubProtocol: "hls",
			}
			if defAudio >= 0 {
				ms.DefaultAudioStreamIndex = &defAudio
			}
			jf.MediaSources = []jellyfin.MediaSource{ms}
		}
	}
	if full {
		if b.s.native != nil && (it.Type == "Movie" || it.Type == "Episode") {
			jf.Trickplay = b.s.native.TrickplayInfo(it.ID)
		}
		if it.ChaptersJSON != "" && it.ChaptersJSON != "[]" {
			_ = json.Unmarshal([]byte(it.ChaptersJSON), &jf.Chapters)
			chDate := firstNonEmpty(normalizeJFDate(it.DateCreated), "2020-01-01T00:00:00Z")
			for i := range jf.Chapters {
				if jf.Chapters[i].ImageDateModified == "" {
					jf.Chapters[i].ImageDateModified = chDate
				}
				if jf.Chapters[i].ImageTag == "" {
					jf.Chapters[i].ImageTag = "ch2"
				}
			}
		}
		for _, p := range people {
			jp := jellyfin.Person{ID: p.ID, Name: p.Name, Role: p.Role, Type: normalizePersonKind(p.Kind), PrimaryImageTag: "p1"}
			jf.People = append(jf.People, jp)
		}
	}
	return jf
}

func jfMediaType(itemType string) string {
	if itemType == "Movie" || itemType == "Episode" || itemType == "Video" {
		return "Video"
	}
	return "Unknown"
}

func normalizeJFDate(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if len(s) == 10 && s[4] == '-' && s[7] == '-' {
		return s + "T00:00:00Z"
	}
	if _, err := time.Parse(time.RFC3339, s); err == nil {
		return s
	}
	if t, err := time.Parse("2006-01-02 15:04:05", s); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	return ""
}

func normalizePersonKind(k string) string {
	switch k {
	case "Actor", "Director", "Writer", "Producer", "GuestStar", "Composer":
		return k
	default:
		return "Actor"
	}
}

func normalizeMediaStreams(streams []jellyfin.MediaStream) {
	for i := range streams {
		st := &streams[i]
		if st.VideoRange == "" {
			st.VideoRange = "Unknown"
		}
		if st.VideoRangeType == "" {
			st.VideoRangeType = "Unknown"
		}
		if st.AudioSpatialFormat == "" {
			st.AudioSpatialFormat = "None"
		}
		if st.LocalizedUndefined == "" {
			st.LocalizedUndefined = "Undefined"
		}
		if st.LocalizedDefault == "" {
			st.LocalizedDefault = "Default"
		}
		if st.LocalizedForced == "" {
			st.LocalizedForced = "Forced"
		}
		if st.LocalizedExternal == "" {
			st.LocalizedExternal = "External"
		}
		if st.LocalizedHearingImpaired == "" {
			st.LocalizedHearingImpaired = "Hearing Impaired"
		}
		if st.Type == "Subtitle" && (st.IsTextSubtitleStream || st.IsExternal) {
			st.SupportsExternalStream = true
		}
	}
}

func (b *nativeBackend) collectionToJF(c store.NativeCollection) *jellyfin.Item {
	it := &jellyfin.Item{
		ID:                      c.ID,
		Name:                    c.Name,
		SortName:                c.SortName,
		Type:                    "BoxSet",
		MediaType:               "Unknown",
		IsFolder:                true,
		Overview:                c.Overview,
		ChildCount:              c.ItemCount,
		RecursiveItemCount:      c.ItemCount,
		DateCreated:             normalizeJFDate(c.CreatedAt),
		PrimaryImageAspectRatio: 0.6667,
		ImageTags:               map[string]string{},
		UserData:                &jellyfin.UserData{Key: c.ID, ItemID: c.ID},
	}
	if c.FirstItemID != "" {
		it.ImageTags["Primary"] = "1"
		it.BackdropImageTags = []string{"1"}
	}
	return it
}

func (b *nativeBackend) playlistToJF(p store.NativePlaylist) *jellyfin.Item {
	it := &jellyfin.Item{
		ID:                      p.ID,
		Name:                    p.Name,
		SortName:                store.SortTitle(p.Name),
		Type:                    "Playlist",
		MediaType:               "Unknown",
		IsFolder:                true,
		Overview:                p.Overview,
		ChildCount:              p.ItemCount,
		RecursiveItemCount:      p.ItemCount,
		DateCreated:             normalizeJFDate(p.CreatedAt),
		PrimaryImageAspectRatio: 0.6667,
		ImageTags:               map[string]string{},
		UserData:                &jellyfin.UserData{Key: p.ID, ItemID: p.ID},
	}
	if p.FirstItemID != "" {
		it.ImageTags["Primary"] = "1"
		it.BackdropImageTags = []string{"1"}
	}
	return it
}

func sortItems(items []jellyfin.Item, sortByRaw, sortOrder string) {
	if len(items) < 2 {
		return
	}
	primary := ""
	if sortByRaw != "" {
		primary = strings.ToLower(strings.TrimSpace(strings.Split(sortByRaw, ",")[0]))
	}
	if primary == "random" {
		rng := rand.New(rand.NewSource(time.Now().UnixNano()))
		rng.Shuffle(len(items), func(i, j int) { items[i], items[j] = items[j], items[i] })
		return
	}
	desc := strings.EqualFold(sortOrder, "Descending")
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		var cmp int
		switch primary {
		case "indexnumber":
			cmp = cmpInt(intPtrVal(a.ParentIndexNumber), intPtrVal(b.ParentIndexNumber))
			if cmp == 0 {
				cmp = cmpInt(intPtrVal(a.IndexNumber), intPtrVal(b.IndexNumber))
			}
		case "datecreated":
			cmp = strings.Compare(a.DateCreated, b.DateCreated)
		case "productionyear", "premieredate":
			if a.ProductionYear != b.ProductionYear {
				cmp = cmpInt(a.ProductionYear, b.ProductionYear)
			} else {
				cmp = strings.Compare(a.PremiereDate, b.PremiereDate)
			}
		case "communityrating":
			cmp = cmpFloat(a.CommunityRating, b.CommunityRating)
		case "criticrating":
			cmp = cmpFloat(a.CriticRating, b.CriticRating)
		case "runtime":
			cmp = cmpInt64(a.RunTimeTicks, b.RunTimeTicks)
		case "dateplayed":
			da, db := "", ""
			if a.UserData != nil {
				da = a.UserData.LastPlayedDate
			}
			if b.UserData != nil {
				db = b.UserData.LastPlayedDate
			}
			cmp = strings.Compare(da, db)
		default:
			cmp = strings.Compare(strings.ToLower(a.SortName), strings.ToLower(b.SortName))
		}
		if cmp == 0 {
			return strings.ToLower(a.SortName) < strings.ToLower(b.SortName)
		}
		if desc {
			return cmp > 0
		}
		return cmp < 0
	})
}

func cmpInt(a, b int) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func cmpInt64(a, b int64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func cmpFloat(a, b float64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func intPtrVal(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func csvSet(s string) map[string]bool {
	out := map[string]bool{}
	for _, p := range splitCSV(s) {
		out[strings.ToLower(p)] = true
	}
	return out
}

func anyInt64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	}
	return 0
}
