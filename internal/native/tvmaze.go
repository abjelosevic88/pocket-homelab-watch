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
	"regexp"
	"strings"
	"time"

	"github.com/abjelosevic88/pocket-homelab-watch/internal/store"
)

var reHTMLTag = regexp.MustCompile(`<[^>]+>`)

type tvmazeShow struct {
	Name      string   `json:"name"`
	Summary   string   `json:"summary"`
	Premiered string   `json:"premiered"`
	Status    string   `json:"status"`
	Genres    []string `json:"genres"`
	Network   *struct {
		Name string `json:"name"`
	} `json:"network"`
	WebChannel *struct {
		Name string `json:"name"`
	} `json:"webChannel"`
	Rating struct {
		Average float64 `json:"average"`
	} `json:"rating"`
	Image struct {
		Original string `json:"original"`
		Medium   string `json:"medium"`
	} `json:"image"`
	Embedded struct {
		Images []struct {
			Type        string `json:"type"`
			Main        bool   `json:"main"`
			Resolutions struct {
				Original struct {
					URL    string `json:"url"`
					Width  int    `json:"width"`
					Height int    `json:"height"`
				} `json:"original"`
			} `json:"resolutions"`
		} `json:"images"`
		Seasons []struct {
			Number int `json:"number"`
			Image  struct {
				Original string `json:"original"`
				Medium   string `json:"medium"`
			} `json:"image"`
		} `json:"seasons"`
		Episodes []struct {
			Season  int    `json:"season"`
			Number  int    `json:"number"`
			Name    string `json:"name"`
			Summary string `json:"summary"`
			Airdate string `json:"airdate"`
			Rating  struct {
				Average float64 `json:"average"`
			} `json:"rating"`
			Image struct {
				Original string `json:"original"`
				Medium   string `json:"medium"`
			} `json:"image"`
		} `json:"episodes"`
	} `json:"_embedded"`
}

func (e *Engine) loadOrFetchTVMaze(ctx context.Context, seriesID, seriesName string) *tvmazeShow {
	if e.artDir == "" || seriesID == "" || seriesName == "" {
		return nil
	}
	showDir := filepath.Join(e.artDir, "shows")
	_ = os.MkdirAll(showDir, 0o755)
	cachePath := filepath.Join(showDir, seriesID+"_tvmaze.json")
	missMarker := filepath.Join(showDir, seriesID+".miss")

	if b, err := os.ReadFile(cachePath); err == nil && len(b) > 2 {
		var cached tvmazeShow
		if json.Unmarshal(b, &cached) == nil && cached.Name != "" {
			return &cached
		}
	}
	if fi, err := os.Stat(missMarker); err == nil && time.Since(fi.ModTime()) < 24*time.Hour {
		return nil
	}

	query := strings.TrimSpace(seriesName)
	query = strings.ReplaceAll(query, " - ", ": ")

	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	u := "https://api.tvmaze.com/singlesearch/shows?q=" + url.QueryEscape(query) + "&embed[]=images&embed[]=seasons&embed[]=episodes"
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", "PocketWatch/1.0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = os.WriteFile(missMarker, []byte("1"), 0o644)
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil
	}
	var data tvmazeShow
	if json.Unmarshal(raw, &data) != nil || data.Name == "" {
		return nil
	}
	_ = os.WriteFile(cachePath, raw, 0o644)
	return &data
}

// enrichSeriesTVMaze fills missing show poster, backdrop, overview, genres and returns
// the cached TVMaze bundle so seasons and episodes can use official artwork & metadata too.
func (e *Engine) enrichSeriesTVMaze(ctx context.Context, it *store.NativeItem) *tvmazeShow {
	if e.artDir == "" || it == nil || it.Name == "" {
		return nil
	}
	data := e.loadOrFetchTVMaze(ctx, it.ID, it.Name)
	if data == nil {
		return nil
	}
	showDir := filepath.Join(e.artDir, "shows")
	posterDst := filepath.Join(showDir, it.ID+"_poster.jpg")
	backdropDst := filepath.Join(showDir, it.ID+"_backdrop.jpg")

	if it.Overview == "" && data.Summary != "" {
		it.Overview = strings.TrimSpace(reHTMLTag.ReplaceAllString(data.Summary, ""))
	}
	if it.PremiereDate == "" && data.Premiered != "" {
		it.PremiereDate = data.Premiered
		if it.Year == 0 && len(data.Premiered) >= 4 {
			if y := parseYear4(data.Premiered[:4]); y > 1900 {
				it.Year = y
			}
		}
	}
	if it.Status == "" && data.Status != "" {
		if strings.EqualFold(data.Status, "Running") {
			it.Status = "Continuing"
		} else {
			it.Status = data.Status
		}
	}
	if len(it.Genres) == 0 && len(data.Genres) > 0 {
		it.Genres = data.Genres
	}
	if it.Studio == "" {
		if data.Network != nil && strings.TrimSpace(data.Network.Name) != "" {
			it.Studio = strings.TrimSpace(data.Network.Name)
		} else if data.WebChannel != nil && strings.TrimSpace(data.WebChannel.Name) != "" {
			it.Studio = strings.TrimSpace(data.WebChannel.Name)
		}
	}
	if it.CommunityRating == 0 && data.Rating.Average > 0 {
		it.CommunityRating = data.Rating.Average
	}

	if it.PosterPath == "" {
		if fi, err := os.Stat(posterDst); err == nil && fi.Size() > 0 {
			it.PosterPath = posterDst
		} else {
			posterURL := data.Image.Original
			if posterURL == "" {
				posterURL = data.Image.Medium
			}
			if posterURL != "" && downloadArtFile(ctx, posterURL, posterDst) {
				it.PosterPath = posterDst
			}
		}
	}
	if it.BackdropPath == "" {
		if fi, err := os.Stat(backdropDst); err == nil && fi.Size() > 0 {
			it.BackdropPath = backdropDst
		} else {
			backdropURL := ""
			bestW := 0
			for _, img := range data.Embedded.Images {
				if strings.EqualFold(img.Type, "background") && img.Resolutions.Original.URL != "" {
					if img.Resolutions.Original.Width >= bestW {
						backdropURL = img.Resolutions.Original.URL
						bestW = img.Resolutions.Original.Width
					}
				}
			}
			if backdropURL == "" {
				for _, img := range data.Embedded.Images {
					if strings.EqualFold(img.Type, "banner") && img.Resolutions.Original.URL != "" {
						backdropURL = img.Resolutions.Original.URL
						break
					}
				}
			}
			if backdropURL == "" {
				for _, img := range data.Embedded.Images {
					if img.Resolutions.Original.URL != "" && img.Resolutions.Original.Width > img.Resolutions.Original.Height {
						backdropURL = img.Resolutions.Original.URL
						break
					}
				}
			}
			if backdropURL == "" {
				for _, ep := range data.Embedded.Episodes {
					if ep.Image.Original != "" {
						backdropURL = ep.Image.Original
						break
					}
					if ep.Image.Medium != "" {
						backdropURL = ep.Image.Medium
						break
					}
				}
			}
			if backdropURL != "" && downloadArtFile(ctx, backdropURL, backdropDst) {
				it.BackdropPath = backdropDst
			}
		}
	}
	return data
}

// tvmazeSeasonPoster downloads and caches the official poster for a season if available.
func (e *Engine) tvmazeSeasonPoster(ctx context.Context, data *tvmazeShow, seriesID string, seasonNum int) string {
	if data == nil || e.artDir == "" {
		return ""
	}
	dst := filepath.Join(e.artDir, "shows", fmt.Sprintf("%s_s%d.jpg", seriesID, seasonNum))
	if fi, err := os.Stat(dst); err == nil && fi.Size() > 0 {
		return dst
	}
	for _, s := range data.Embedded.Seasons {
		if s.Number == seasonNum {
			u := s.Image.Original
			if u == "" {
				u = s.Image.Medium
			}
			if u != "" && downloadArtFile(ctx, u, dst) {
				return dst
			}
			break
		}
	}
	return ""
}

// applyTVMazeEpisodeMetadata fills missing official title, overview, air date and rating for an episode.
func applyTVMazeEpisodeMetadata(data *tvmazeShow, ep *store.NativeItem) bool {
	if data == nil || ep == nil || ep.SeasonNum == nil || ep.EpisodeNum == nil {
		return false
	}
	sn, en := *ep.SeasonNum, *ep.EpisodeNum
	for _, te := range data.Embedded.Episodes {
		if te.Season != sn || te.Number != en {
			continue
		}
		changed := false
		if te.Name != "" && (ep.Name == "" || strings.HasPrefix(ep.Name, "Episode ")) {
			ep.Name = te.Name
			ep.SortName = store.SortTitle(te.Name)
			changed = true
		}
		if ep.Overview == "" && te.Summary != "" {
			ep.Overview = strings.TrimSpace(reHTMLTag.ReplaceAllString(te.Summary, ""))
			changed = true
		}
		if ep.PremiereDate == "" && te.Airdate != "" {
			ep.PremiereDate = te.Airdate
			changed = true
		}
		if ep.CommunityRating == 0 && te.Rating.Average > 0 {
			ep.CommunityRating = te.Rating.Average
			changed = true
		}
		return changed
	}
	return false
}

// ensureTVMazeEpisodeThumb fetches the official TVMaze episode still on demand (and caches it on disk)
// so Wholphin & Pocket Watch get official curated stills instead of random FFmpeg frames.
func (e *Engine) ensureTVMazeEpisodeThumb(ctx context.Context, it *store.NativeItem) string {
	if e.artDir == "" || it == nil || it.Type != "Episode" || it.SeriesID == "" || it.SeasonNum == nil || it.EpisodeNum == nil {
		return ""
	}
	epDir := filepath.Join(e.artDir, "episodes")
	dst := filepath.Join(epDir, it.ID+".jpg")
	if fi, err := os.Stat(dst); err == nil && fi.Size() > 0 {
		return dst
	}
	miss := filepath.Join(epDir, it.ID+".miss")
	if fi, err := os.Stat(miss); err == nil && time.Since(fi.ModTime()) < 24*time.Hour {
		return ""
	}
	data := e.loadOrFetchTVMaze(ctx, it.SeriesID, it.SeriesName)
	if data == nil {
		return ""
	}
	sn, en := *it.SeasonNum, *it.EpisodeNum
	for _, te := range data.Embedded.Episodes {
		if te.Season != sn || te.Number != en {
			continue
		}
		u := te.Image.Original
		if u == "" {
			u = te.Image.Medium
		}
		if u == "" {
			break
		}
		_ = os.MkdirAll(epDir, 0o755)
		if downloadArtFile(ctx, u, dst) {
			return dst
		}
		return ""
	}
	_ = os.MkdirAll(epDir, 0o755)
	_ = os.WriteFile(miss, []byte("1"), 0o644)
	return ""
}

// ensurePersonPhoto resolves and permanently caches an actor/director portrait under
// DATA_DIR/native-art/people/{id}.jpg from:
// 1) existing cache, 2) local file path from NFO (copied into cache), 3) HTTP(S) URL from NFO,
// or 4) free TVMaze people search fallback (zero API key required).
func (e *Engine) ensurePersonPhoto(ctx context.Context, p *store.NativePerson) string {
	if e.artDir == "" || p == nil || p.ID == "" {
		return ""
	}
	dir := filepath.Join(e.artDir, "people")
	dst := filepath.Join(dir, p.ID+".jpg")
	if fi, err := os.Stat(dst); err == nil && fi.Size() > 0 {
		return dst
	}
	if p.PhotoPath != "" {
		if strings.HasPrefix(p.PhotoPath, "http://") || strings.HasPrefix(p.PhotoPath, "https://") {
			_ = os.MkdirAll(dir, 0o755)
			if downloadArtFile(ctx, p.PhotoPath, dst) {
				return dst
			}
		} else if fi, err := os.Stat(p.PhotoPath); err == nil && !fi.IsDir() && fi.Size() > 0 {
			// Copy into Pocket Watch's own cache so portraits remain even if external folders are removed.
			_ = os.MkdirAll(dir, 0o755)
			if copyFile(p.PhotoPath, dst) {
				return dst
			}
			return p.PhotoPath
		}
	}
	if p.Name == "" {
		return ""
	}
	miss := filepath.Join(dir, p.ID+".miss")
	if fi, err := os.Stat(miss); err == nil && time.Since(fi.ModTime()) < 7*24*time.Hour {
		return ""
	}
	reqCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	u := "https://api.tvmaze.com/search/people?q=" + url.QueryEscape(strings.TrimSpace(p.Name))
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u, nil)
	if err == nil {
		req.Header.Set("User-Agent", "PocketWatch/1.0")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				var results []struct {
					Person struct {
						Name  string `json:"name"`
						Image struct {
							Original string `json:"original"`
							Medium   string `json:"medium"`
						} `json:"image"`
					} `json:"person"`
				}
				if json.NewDecoder(io.LimitReader(resp.Body, 256<<10)).Decode(&results) == nil {
					for _, r := range results {
						if !strings.EqualFold(strings.TrimSpace(r.Person.Name), strings.TrimSpace(p.Name)) {
							continue
						}
						imgURL := r.Person.Image.Original
						if imgURL == "" {
							imgURL = r.Person.Image.Medium
						}
						if imgURL != "" {
							_ = os.MkdirAll(dir, 0o755)
							if downloadArtFile(ctx, imgURL, dst) {
								return dst
							}
						}
						break
					}
				}
			}
		}
	}
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(miss, []byte("1"), 0o644)
	return ""
}

func copyFile(src, dst string) bool {
	in, err := os.Open(src)
	if err != nil {
		return false
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return false
	}
	_, err = io.Copy(out, in)
	_ = out.Close()
	if err != nil {
		_ = os.Remove(tmp)
		return false
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return false
	}
	return true
}

func downloadArtFile(ctx context.Context, rawURL, dst string) bool {
	dctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(dctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", "PocketWatch/1.0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		return false
	}
	defer resp.Body.Close()
	tmp := dst + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return false
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, 15<<20))
	_ = f.Close()
	if err != nil || n < 512 {
		_ = os.Remove(tmp)
		return false
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return false
	}
	return true
}

func parseYear4(s string) int {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int(r-'0')
	}
	return n
}
