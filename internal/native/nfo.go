package native

import (
	"encoding/xml"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/abjelosevic88/pocket-homelab-watch/internal/store"
)

// NFOMeta holds metadata parsed from Kodi / Jellyfin XML .nfo files.
type NFOMeta struct {
	Title           string
	OriginalTitle   string
	SortTitle       string
	Year            int
	PremiereDate    string
	EndDate         string
	Status          string
	OfficialRating  string
	CommunityRating float64
	CriticRating    float64
	Overview        string
	Tagline         string
	Genres          []string
	Studio          string
	TMDBID          string
	IMDBID          string
	TVDBID          string
	SetName         string
	SetOverview     string
	Season          *int
	Episode         *int
	People          []store.NativePerson
}

type xmlNFO struct {
	Title         string   `xml:"title"`
	OriginalTitle string   `xml:"originaltitle"`
	SortTitle     string   `xml:"sorttitle"`
	Year          string   `xml:"year"`
	Premiered     string   `xml:"premiered"`
	Aired         string   `xml:"aired"`
	ReleaseDate   string   `xml:"releasedate"`
	EndDate       string   `xml:"enddate"`
	Status        string   `xml:"status"`
	MPAA          string   `xml:"mpaa"`
	Rating        string   `xml:"rating"`
	CriticRating  string   `xml:"criticrating"`
	Plot          string   `xml:"plot"`
	Outline       string   `xml:"outline"`
	Tagline       string   `xml:"tagline"`
	Genres        []string `xml:"genre"`
	Studios       []string `xml:"studio"`
	TMDBID        string   `xml:"tmdbid"`
	IMDBID        string   `xml:"imdbid"`
	TVDBID        string   `xml:"tvdbid"`
	ID            string   `xml:"id"`
	Season        string   `xml:"season"`
	Episode       string   `xml:"episode"`
	Set           struct {
		Name     string `xml:"name"`
		Overview string `xml:"overview"`
	} `xml:"set"`
	UniqueIDs []struct {
		Type  string `xml:"type,attr"`
		Value string `xml:",chardata"`
	} `xml:"uniqueid"`
	Ratings []struct {
		Name  string `xml:"name,attr"`
		Value string `xml:"value"`
	} `xml:"ratings>rating"`
	Actors []struct {
		Name  string `xml:"name"`
		Role  string `xml:"role"`
		Thumb string `xml:"thumb"`
	} `xml:"actor"`
	Directors []string `xml:"director"`
	Writers   []string `xml:"credits"`
	Writers2  []string `xml:"writer"`
}

// ParseNFO reads a movie.nfo, tvshow.nfo or episode.nfo file.
func ParseNFO(path string) (*NFOMeta, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var raw xmlNFO
	if err := xml.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	m := &NFOMeta{
		Title:          strings.TrimSpace(raw.Title),
		OriginalTitle:  strings.TrimSpace(raw.OriginalTitle),
		SortTitle:      strings.TrimSpace(raw.SortTitle),
		EndDate:        strings.TrimSpace(raw.EndDate),
		Status:         strings.TrimSpace(raw.Status),
		OfficialRating: strings.TrimSpace(raw.MPAA),
		Overview:       strings.TrimSpace(firstStr(raw.Plot, raw.Outline)),
		Tagline:        strings.TrimSpace(raw.Tagline),
		TMDBID:         strings.TrimSpace(raw.TMDBID),
		IMDBID:         strings.TrimSpace(raw.IMDBID),
		TVDBID:         strings.TrimSpace(raw.TVDBID),
	}
	m.PremiereDate = strings.TrimSpace(firstStr(raw.Premiered, raw.Aired, raw.ReleaseDate))
	if y, err := strconv.Atoi(strings.TrimSpace(raw.Year)); err == nil && y > 1800 {
		m.Year = y
	} else if len(m.PremiereDate) >= 4 {
		if y, err := strconv.Atoi(m.PremiereDate[:4]); err == nil && y > 1800 {
			m.Year = y
		}
	}
	if r, err := strconv.ParseFloat(strings.TrimSpace(raw.Rating), 64); err == nil && r > 0 {
		m.CommunityRating = r
	} else {
		for _, rt := range raw.Ratings {
			if r, err := strconv.ParseFloat(strings.TrimSpace(rt.Value), 64); err == nil && r > 0 {
				m.CommunityRating = r
				break
			}
		}
	}
	if r, err := strconv.ParseFloat(strings.TrimSpace(raw.CriticRating), 64); err == nil && r > 0 {
		m.CriticRating = r
	}
	seenG := map[string]bool{}
	for _, g := range raw.Genres {
		g = strings.TrimSpace(g)
		if g != "" && !seenG[g] {
			seenG[g] = true
			m.Genres = append(m.Genres, g)
		}
	}
	if len(raw.Studios) > 0 {
		m.Studio = strings.TrimSpace(raw.Studios[0])
	}
	for _, u := range raw.UniqueIDs {
		val := strings.TrimSpace(u.Value)
		if val == "" {
			continue
		}
		switch strings.ToLower(u.Type) {
		case "tmdb":
			if m.TMDBID == "" {
				m.TMDBID = val
			}
		case "imdb":
			if m.IMDBID == "" {
				m.IMDBID = val
			}
		case "tvdb":
			if m.TVDBID == "" {
				m.TVDBID = val
			}
		}
	}
	if m.IMDBID == "" && strings.HasPrefix(strings.TrimSpace(raw.ID), "tt") {
		m.IMDBID = strings.TrimSpace(raw.ID)
	}
	m.SetName = strings.TrimSpace(raw.Set.Name)
	m.SetOverview = strings.TrimSpace(raw.Set.Overview)
	if s, err := strconv.Atoi(strings.TrimSpace(raw.Season)); err == nil {
		m.Season = &s
	}
	if e, err := strconv.Atoi(strings.TrimSpace(raw.Episode)); err == nil {
		m.Episode = &e
	}
	for _, d := range raw.Directors {
		if d = strings.TrimSpace(d); d != "" {
			m.People = append(m.People, store.NativePerson{Name: d, Kind: "Director"})
		}
	}
	for _, w := range append(raw.Writers, raw.Writers2...) {
		if w = strings.TrimSpace(w); w != "" {
			m.People = append(m.People, store.NativePerson{Name: w, Kind: "Writer"})
		}
	}
	for _, a := range raw.Actors {
		if n := strings.TrimSpace(a.Name); n != "" {
			m.People = append(m.People, store.NativePerson{
				Name:      n,
				Role:      strings.TrimSpace(a.Role),
				Kind:      "Actor",
				PhotoPath: strings.TrimSpace(a.Thumb),
			})
		}
	}
	return m, nil
}

// LocalArtwork holds discovered local image paths for a movie, show, season or episode.
type LocalArtwork struct {
	Poster   string
	Backdrop string
	Thumb    string
	Logo     string
}

var imgExts = []string{".jpg", ".jpeg", ".png", ".webp"}

func firstExistingImage(dir string, stems ...string) string {
	for _, stem := range stems {
		for _, ext := range imgExts {
			p := filepath.Join(dir, stem+ext)
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				return p
			}
		}
	}
	return ""
}

// DiscoverMovieArtwork looks for poster, backdrop, thumb and logo images next to a movie.
func DiscoverMovieArtwork(videoPath string) LocalArtwork {
	dir := filepath.Dir(videoPath)
	stem := strings.TrimSuffix(filepath.Base(videoPath), filepath.Ext(videoPath))
	return LocalArtwork{
		Poster:   firstExistingImage(dir, stem+"-poster", "poster", "folder", "cover", "movie"),
		Backdrop: firstExistingImage(dir, stem+"-fanart", stem+"-backdrop", "backdrop", "fanart", "backdrop1"),
		Thumb:    firstExistingImage(dir, stem+"-thumb", stem+"-landscape", "landscape", "thumb"),
		Logo:     firstExistingImage(dir, stem+"-logo", stem+"-clearlogo", "logo", "clearlogo"),
	}
}

// DiscoverSeriesArtwork looks for show artwork in the series folder.
func DiscoverSeriesArtwork(seriesDir string) LocalArtwork {
	return LocalArtwork{
		Poster:   firstExistingImage(seriesDir, "poster", "folder", "cover"),
		Backdrop: firstExistingImage(seriesDir, "backdrop", "fanart"),
		Thumb:    firstExistingImage(seriesDir, "landscape", "thumb", "banner"),
		Logo:     firstExistingImage(seriesDir, "logo", "clearlogo"),
	}
}

// DiscoverSeasonArtwork looks for a season poster in the season dir or series dir.
func DiscoverSeasonArtwork(seriesDir, seasonDir string, seasonNum int) string {
	if seasonDir != "" && seasonDir != seriesDir {
		if p := firstExistingImage(seasonDir, "poster", "folder"); p != "" {
			return p
		}
	}
	if seasonNum == 0 {
		return firstExistingImage(seriesDir, "season-specials-poster", "season00-poster")
	}
	s2 := strconv.Itoa(seasonNum)
	if seasonNum < 10 {
		s2 = "0" + s2
	}
	return firstExistingImage(seriesDir, "season"+s2+"-poster", "season"+strconv.Itoa(seasonNum)+"-poster")
}

// DiscoverEpisodeThumb looks for an episode thumbnail next to the episode file.
func DiscoverEpisodeThumb(videoPath string) string {
	dir := filepath.Dir(videoPath)
	stem := strings.TrimSuffix(filepath.Base(videoPath), filepath.Ext(videoPath))
	return firstExistingImage(dir, stem+"-thumb", stem)
}

func firstStr(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
