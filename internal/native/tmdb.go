package native

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/abjelosevic88/pocket-homelab-watch/internal/store"
)

const tmdbAPIBase = "https://api.themoviedb.org/3"
const tmdbImgBase = "https://image.tmdb.org/t/p"

type tmdbClient struct {
	key    string
	artDir string
	http   *http.Client
}

func newTMDB(key, artDir string) *tmdbClient {
	return &tmdbClient{
		key:    strings.TrimSpace(key),
		artDir: artDir,
		http:   &http.Client{Timeout: 15 * time.Second},
	}
}

func (c *tmdbClient) get(ctx context.Context, path string, q url.Values, out any) error {
	if c.key == "" {
		return fmt.Errorf("no TMDB key")
	}
	if q == nil {
		q = url.Values{}
	}
	u := tmdbAPIBase + path
	// Support both TMDB v3 API key (short hex) and v4 Bearer token (JWT).
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	if strings.HasPrefix(c.key, "eyJ") || len(c.key) > 64 {
		req.Header.Set("Authorization", "Bearer "+c.key)
	} else {
		q.Set("api_key", c.key)
	}
	if len(q) > 0 {
		req.URL.RawQuery = q.Encode()
	}
	req.Header.Set("Accept", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		return fmt.Errorf("TMDB HTTP %d", res.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(out)
}

func (c *tmdbClient) downloadImage(ctx context.Context, tmdbPath, size, localName string) string {
	if tmdbPath == "" || c.artDir == "" {
		return ""
	}
	ext := filepath.Ext(tmdbPath)
	if ext == "" {
		ext = ".jpg"
	}
	dst := filepath.Join(c.artDir, localName+ext)
	if fi, err := os.Stat(dst); err == nil && fi.Size() > 0 {
		return dst
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, tmdbImgBase+"/"+size+tmdbPath, nil)
	if err != nil {
		return ""
	}
	res, err := c.http.Do(req)
	if err != nil {
		return ""
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return ""
	}
	tmp := dst + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return ""
	}
	_, err = io.Copy(f, io.LimitReader(res.Body, 16<<20))
	_ = f.Close()
	if err != nil {
		_ = os.Remove(tmp)
		return ""
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return ""
	}
	return dst
}

// enrichMovie fills missing metadata and artwork on a Movie from TMDB.
func (c *tmdbClient) enrichMovie(ctx context.Context, it *store.NativeItem) []store.NativePerson {
	if c == nil || c.key == "" {
		return nil
	}
	tmdbID := it.TMDBID
	if tmdbID == "" {
		q := url.Values{"query": {it.Name}}
		if it.Year > 0 {
			q.Set("year", strconv.Itoa(it.Year))
		}
		var search struct {
			Results []struct {
				ID int `json:"id"`
			} `json:"results"`
		}
		if err := c.get(ctx, "/search/movie", q, &search); err != nil || len(search.Results) == 0 {
			return nil
		}
		tmdbID = strconv.Itoa(search.Results[0].ID)
		it.TMDBID = tmdbID
	}
	var detail struct {
		ID            int     `json:"id"`
		IMDBID        string  `json:"imdb_id"`
		Title         string  `json:"title"`
		OriginalTitle string  `json:"original_title"`
		Overview      string  `json:"overview"`
		Tagline       string  `json:"tagline"`
		ReleaseDate   string  `json:"release_date"`
		VoteAverage   float64 `json:"vote_average"`
		PosterPath    string  `json:"poster_path"`
		BackdropPath  string  `json:"backdrop_path"`
		Genres        []struct {
			Name string `json:"name"`
		} `json:"genres"`
		ProductionCompanies []struct {
			Name string `json:"name"`
		} `json:"production_companies"`
		Credits struct {
			Cast []struct {
				ID          int    `json:"id"`
				Name        string `json:"name"`
				Character   string `json:"character"`
				ProfilePath string `json:"profile_path"`
			} `json:"cast"`
			Crew []struct {
				ID          int    `json:"id"`
				Name        string `json:"name"`
				Job         string `json:"job"`
				ProfilePath string `json:"profile_path"`
			} `json:"crew"`
		} `json:"credits"`
	}
	if err := c.get(ctx, "/movie/"+url.PathEscape(tmdbID), url.Values{"append_to_response": {"credits"}}, &detail); err != nil {
		return nil
	}
	if it.Overview == "" {
		it.Overview = detail.Overview
	}
	if it.Tagline == "" {
		it.Tagline = detail.Tagline
	}
	if it.OriginalTitle == "" {
		it.OriginalTitle = detail.OriginalTitle
	}
	if it.PremiereDate == "" {
		it.PremiereDate = detail.ReleaseDate
	}
	if it.Year == 0 && len(detail.ReleaseDate) >= 4 {
		it.Year, _ = strconv.Atoi(detail.ReleaseDate[:4])
	}
	if it.IMDBID == "" {
		it.IMDBID = detail.IMDBID
	}
	if it.CommunityRating == 0 && detail.VoteAverage > 0 {
		it.CommunityRating = detail.VoteAverage
	}
	if len(it.Genres) == 0 {
		for _, g := range detail.Genres {
			it.Genres = append(it.Genres, g.Name)
		}
	}
	if it.Studio == "" && len(detail.ProductionCompanies) > 0 {
		it.Studio = detail.ProductionCompanies[0].Name
	}
	if it.PosterPath == "" && detail.PosterPath != "" {
		it.PosterPath = c.downloadImage(ctx, detail.PosterPath, "w780", it.ID+"_poster")
	}
	if it.BackdropPath == "" && detail.BackdropPath != "" {
		it.BackdropPath = c.downloadImage(ctx, detail.BackdropPath, "w1280", it.ID+"_backdrop")
	}
	var people []store.NativePerson
	for _, cr := range detail.Credits.Crew {
		if cr.Job == "Director" || cr.Job == "Writer" || cr.Job == "Screenplay" {
			kind := "Writer"
			if cr.Job == "Director" {
				kind = "Director"
			}
			people = append(people, store.NativePerson{Name: cr.Name, Kind: kind, TMDBID: strconv.Itoa(cr.ID)})
		}
	}
	for i, ca := range detail.Credits.Cast {
		if i >= 20 {
			break
		}
		people = append(people, store.NativePerson{Name: ca.Name, Role: ca.Character, Kind: "Actor", TMDBID: strconv.Itoa(ca.ID)})
	}
	return people
}

// enrichSeries fills missing metadata and artwork on a Series from TMDB.
func (c *tmdbClient) enrichSeries(ctx context.Context, it *store.NativeItem) []store.NativePerson {
	if c == nil || c.key == "" {
		return nil
	}
	tmdbID := it.TMDBID
	if tmdbID == "" {
		q := url.Values{"query": {it.Name}}
		if it.Year > 0 {
			q.Set("first_air_date_year", strconv.Itoa(it.Year))
		}
		var search struct {
			Results []struct {
				ID int `json:"id"`
			} `json:"results"`
		}
		if err := c.get(ctx, "/search/tv", q, &search); err != nil || len(search.Results) == 0 {
			return nil
		}
		tmdbID = strconv.Itoa(search.Results[0].ID)
		it.TMDBID = tmdbID
	}
	var detail struct {
		ID           int     `json:"id"`
		Name         string  `json:"name"`
		OriginalName string  `json:"original_name"`
		Overview     string  `json:"overview"`
		Tagline      string  `json:"tagline"`
		FirstAirDate string  `json:"first_air_date"`
		LastAirDate  string  `json:"last_air_date"`
		Status       string  `json:"status"`
		VoteAverage  float64 `json:"vote_average"`
		PosterPath   string  `json:"poster_path"`
		BackdropPath string  `json:"backdrop_path"`
		Genres       []struct {
			Name string `json:"name"`
		} `json:"genres"`
		Networks []struct {
			Name string `json:"name"`
		} `json:"networks"`
		ExternalIDs struct {
			IMDBID string `json:"imdb_id"`
			TVDBID int    `json:"tvdb_id"`
		} `json:"external_ids"`
		Credits struct {
			Cast []struct {
				ID        int    `json:"id"`
				Name      string `json:"name"`
				Character string `json:"character"`
			} `json:"cast"`
		} `json:"credits"`
	}
	if err := c.get(ctx, "/tv/"+url.PathEscape(tmdbID), url.Values{"append_to_response": {"credits,external_ids"}}, &detail); err != nil {
		return nil
	}
	if it.Overview == "" {
		it.Overview = detail.Overview
	}
	if it.Tagline == "" {
		it.Tagline = detail.Tagline
	}
	if it.OriginalTitle == "" {
		it.OriginalTitle = detail.OriginalName
	}
	if it.PremiereDate == "" {
		it.PremiereDate = detail.FirstAirDate
	}
	if it.EndDate == "" && strings.EqualFold(detail.Status, "Ended") {
		it.EndDate = detail.LastAirDate
	}
	if it.Status == "" {
		switch strings.ToLower(detail.Status) {
		case "ended", "canceled", "cancelled":
			it.Status = "Ended"
		case "returning series", "in production":
			it.Status = "Continuing"
		default:
			it.Status = detail.Status
		}
	}
	if it.Year == 0 && len(detail.FirstAirDate) >= 4 {
		it.Year, _ = strconv.Atoi(detail.FirstAirDate[:4])
	}
	if it.IMDBID == "" {
		it.IMDBID = detail.ExternalIDs.IMDBID
	}
	if it.TVDBID == "" && detail.ExternalIDs.TVDBID > 0 {
		it.TVDBID = strconv.Itoa(detail.ExternalIDs.TVDBID)
	}
	if it.CommunityRating == 0 && detail.VoteAverage > 0 {
		it.CommunityRating = detail.VoteAverage
	}
	if len(it.Genres) == 0 {
		for _, g := range detail.Genres {
			it.Genres = append(it.Genres, g.Name)
		}
	}
	if it.Studio == "" && len(detail.Networks) > 0 {
		it.Studio = detail.Networks[0].Name
	}
	if it.PosterPath == "" && detail.PosterPath != "" {
		it.PosterPath = c.downloadImage(ctx, detail.PosterPath, "w780", it.ID+"_poster")
	}
	if it.BackdropPath == "" && detail.BackdropPath != "" {
		it.BackdropPath = c.downloadImage(ctx, detail.BackdropPath, "w1280", it.ID+"_backdrop")
	}
	var people []store.NativePerson
	for i, ca := range detail.Credits.Cast {
		if i >= 20 {
			break
		}
		people = append(people, store.NativePerson{Name: ca.Name, Role: ca.Character, Kind: "Actor", TMDBID: strconv.Itoa(ca.ID)})
	}
	return people
}

// enrichEpisode fills missing episode title, overview, air date and still from TMDB.
func (c *tmdbClient) enrichEpisode(ctx context.Context, seriesTMDB string, ep *store.NativeItem) {
	if c == nil || c.key == "" || seriesTMDB == "" || ep.SeasonNum == nil || ep.EpisodeNum == nil {
		return
	}
	path := fmt.Sprintf("/tv/%s/season/%d/episode/%d", url.PathEscape(seriesTMDB), *ep.SeasonNum, *ep.EpisodeNum)
	var detail struct {
		Name        string  `json:"name"`
		Overview    string  `json:"overview"`
		AirDate     string  `json:"air_date"`
		VoteAverage float64 `json:"vote_average"`
		StillPath   string  `json:"still_path"`
	}
	if err := c.get(ctx, path, nil, &detail); err != nil {
		return
	}
	if detail.Name != "" && (ep.Name == "" || strings.HasPrefix(ep.Name, "Episode ")) {
		ep.Name = detail.Name
		ep.SortName = store.SortTitle(ep.Name)
	}
	if ep.Overview == "" {
		ep.Overview = detail.Overview
	}
	if ep.PremiereDate == "" {
		ep.PremiereDate = detail.AirDate
	}
	if ep.CommunityRating == 0 && detail.VoteAverage > 0 {
		ep.CommunityRating = detail.VoteAverage
	}
	if ep.ThumbPath == "" && detail.StillPath != "" {
		ep.ThumbPath = c.downloadImage(ctx, detail.StillPath, "w780", ep.ID+"_thumb")
	}
}
