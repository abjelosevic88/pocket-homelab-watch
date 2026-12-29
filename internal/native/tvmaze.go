package native

import (
	"context"
	"encoding/json"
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

// enrichSeriesTVMaze fills missing show poster, backdrop and overview from TVMaze
// (free, no API key required) and caches downloaded artwork under artDir/shows/.
func (e *Engine) enrichSeriesTVMaze(ctx context.Context, it *store.NativeItem) {
	if e.artDir == "" || it == nil || it.Name == "" {
		return
	}
	if it.PosterPath != "" && it.BackdropPath != "" && it.Overview != "" {
		return
	}
	showDir := filepath.Join(e.artDir, "shows")
	_ = os.MkdirAll(showDir, 0o755)
	posterDst := filepath.Join(showDir, it.ID+"_poster.jpg")
	backdropDst := filepath.Join(showDir, it.ID+"_backdrop.jpg")
	missMarker := filepath.Join(showDir, it.ID+".miss")

	// Reuse already-cached TVMaze files immediately without hitting the network.
	if it.PosterPath == "" {
		if fi, err := os.Stat(posterDst); err == nil && fi.Size() > 0 {
			it.PosterPath = posterDst
		}
	}
	if it.BackdropPath == "" {
		if fi, err := os.Stat(backdropDst); err == nil && fi.Size() > 0 {
			it.BackdropPath = backdropDst
		}
	}
	if it.PosterPath != "" && it.BackdropPath != "" {
		return
	}
	// Avoid hammering TVMaze for unknown folder names on every 15-minute scan (retry after 24h).
	if fi, err := os.Stat(missMarker); err == nil && time.Since(fi.ModTime()) < 24*time.Hour {
		return
	}

	// Clean show title ("Dexter - Resurrection" -> "Dexter: Resurrection", strip "(2024)").
	query := strings.TrimSpace(it.Name)
	query = strings.ReplaceAll(query, " - ", ": ")

	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	u := "https://api.tvmaze.com/singlesearch/shows?q=" + url.QueryEscape(query) + "&embed=images"
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u, nil)
	if err != nil {
		return
	}
	req.Header.Set("User-Agent", "PocketWatch/1.0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = os.WriteFile(missMarker, []byte("1"), 0o644)
		return
	}

	var data struct {
		Name      string   `json:"name"`
		Summary   string   `json:"summary"`
		Premiered string   `json:"premiered"`
		Status    string   `json:"status"`
		Genres    []string `json:"genres"`
		Rating    struct {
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
						URL string `json:"url"`
					} `json:"original"`
				} `json:"resolutions"`
			} `json:"images"`
		} `json:"_embedded"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512<<10)).Decode(&data); err != nil {
		return
	}

	if it.Overview == "" && data.Summary != "" {
		clean := strings.TrimSpace(reHTMLTag.ReplaceAllString(data.Summary, ""))
		it.Overview = clean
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
	if it.CommunityRating == 0 && data.Rating.Average > 0 {
		it.CommunityRating = data.Rating.Average
	}

	posterURL := data.Image.Original
	if posterURL == "" {
		posterURL = data.Image.Medium
	}
	backdropURL := ""
	for _, img := range data.Embedded.Images {
		if strings.EqualFold(img.Type, "background") && img.Resolutions.Original.URL != "" {
			backdropURL = img.Resolutions.Original.URL
			if img.Main {
				break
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

	if it.PosterPath == "" && posterURL != "" {
		if downloadArtFile(ctx, posterURL, posterDst) {
			it.PosterPath = posterDst
		}
	}
	if it.BackdropPath == "" && backdropURL != "" {
		if downloadArtFile(ctx, backdropURL, backdropDst) {
			it.BackdropPath = backdropDst
		}
	}
	if it.PosterPath == "" && it.BackdropPath == "" {
		_ = os.WriteFile(missMarker, []byte("1"), 0o644)
	}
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
