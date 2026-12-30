package native

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/abjelosevic88/pocket-homelab-watch/internal/jellyfin"
	"github.com/abjelosevic88/pocket-homelab-watch/internal/store"
)

const (
	trickplayWidth      = 320
	trickplayTileWidth  = 10
	trickplayTileHeight = 10
	trickplayIntervalMS = 10000 // 1 thumbnail every 10 seconds
)

type trickplayMetaFile struct {
	Width          int   `json:"width"`
	Height         int   `json:"height"`
	TileWidth      int   `json:"tile_width"`
	TileHeight     int   `json:"tile_height"`
	ThumbnailCount int   `json:"thumbnail_count"`
	Interval       int   `json:"interval"`
	ModTime        int64 `json:"mod_time"`
}

func (e *Engine) trickplayDirFor(itemID string, width int) string {
	return filepath.Join(e.trickplayDir, itemID, strconv.Itoa(width))
}

// TrickplayInfo returns Jellyfin-compatible Trickplay metadata if generated for itemID.
func (e *Engine) TrickplayInfo(itemID string) map[string]map[string]jellyfin.Trickplay {
	if e.trickplayDir == "" {
		return nil
	}
	metaPath := filepath.Join(e.trickplayDirFor(itemID, trickplayWidth), "meta.json")
	b, err := os.ReadFile(metaPath)
	if err != nil {
		return nil
	}
	var m trickplayMetaFile
	if json.Unmarshal(b, &m) != nil || m.ThumbnailCount <= 0 || m.Interval <= 0 {
		return nil
	}
	tp := jellyfin.Trickplay{
		Width:          m.Width,
		Height:         m.Height,
		TileWidth:      m.TileWidth,
		TileHeight:     m.TileHeight,
		ThumbnailCount: m.ThumbnailCount,
		Interval:       m.Interval,
		Bandwidth:      100000,
	}
	return map[string]map[string]jellyfin.Trickplay{
		itemID: {
			strconv.Itoa(m.Width): tp,
		},
	}
}

// HasTrickplay reports whether up-to-date trickplay tiles exist for item.
func (e *Engine) HasTrickplay(itemID string, modTime int64) bool {
	metaPath := filepath.Join(e.trickplayDirFor(itemID, trickplayWidth), "meta.json")
	b, err := os.ReadFile(metaPath)
	if err != nil {
		return false
	}
	var m trickplayMetaFile
	if json.Unmarshal(b, &m) != nil || m.ThumbnailCount <= 0 {
		return false
	}
	return modTime == 0 || m.ModTime == modTime
}

// GenerateTrickplay generates 320px 10x10 keyframe-only seek preview sprite sheets via FFmpeg.
func (e *Engine) GenerateTrickplay(ctx context.Context, it store.NativeItem) error {
	if e.ffmpegBin == "" || it.Path == "" || it.RunTimeTicks < 30*jellyfin.Ticks {
		return nil
	}
	if e.HasTrickplay(it.ID, it.ModTime) {
		return nil
	}
	dir := e.trickplayDirFor(it.ID, trickplayWidth)
	tmpDir := dir + ".tmp"
	_ = os.RemoveAll(tmpDir)
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	// Compute scaled height preserving aspect ratio (even pixels).
	h := 180
	streams := decodeStreams(it.StreamsJSON)
	for _, st := range streams {
		if st.Type == "Video" && st.Width > 0 && st.Height > 0 {
			h = int(math.Round(float64(st.Height) * float64(trickplayWidth) / float64(st.Width)))
			h = (h / 2) * 2
			if h < 60 {
				h = 60
			}
			break
		}
	}

	durSec := float64(it.RunTimeTicks) / float64(jellyfin.Ticks)
	thumbCount := int(math.Ceil(durSec / float64(trickplayIntervalMS/1000)))
	if thumbCount < 1 {
		thumbCount = 1
	}

	// Allow up to 15 minutes for long 3-4h 4K UHD Blu-ray remuxes (e.g. LOTR Extended, Rogue One).
	tctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()

	// Keyframe-only decode (-skip_frame nokey) is 10-30x faster than full decode.
	vf := fmt.Sprintf("fps=1/%d,scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2,tile=%dx%d",
		trickplayIntervalMS/1000, trickplayWidth, h, trickplayWidth, h, trickplayTileWidth, trickplayTileHeight)
	cmd := exec.CommandContext(tctx, e.ffmpegBin,
		"-hide_banner", "-loglevel", "error",
		"-threads", "2",
		"-skip_frame", "nokey",
		"-i", it.Path,
		"-an", "-sn", "-dn",
		"-vf", vf,
		"-vsync", "vfr",
		"-q:v", "6",
		"-start_number", "0",
		"-y", filepath.Join(tmpDir, "%d.jpg"),
	)
	if err := cmd.Run(); err != nil {
		return err
	}

	// Verify at least tile 0.jpg was produced.
	if fi, err := os.Stat(filepath.Join(tmpDir, "0.jpg")); err != nil || fi.Size() == 0 {
		return fmt.Errorf("no trickplay tile generated")
	}

	meta := trickplayMetaFile{
		Width:          trickplayWidth,
		Height:         h,
		TileWidth:      trickplayTileWidth,
		TileHeight:     trickplayTileHeight,
		ThumbnailCount: thumbCount,
		Interval:       trickplayIntervalMS,
		ModTime:        it.ModTime,
	}
	b, _ := json.Marshal(meta)
	if err := os.WriteFile(filepath.Join(tmpDir, "meta.json"), b, 0o644); err != nil {
		return err
	}

	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	return os.Rename(tmpDir, dir)
}

// ServeTrickplay serves /Videos/{id}/Trickplay/{width}/{tile}.jpg.
func (e *Engine) ServeTrickplay(w http.ResponseWriter, r *http.Request, itemID string, width, tileIdx int) bool {
	if width <= 0 {
		width = trickplayWidth
	}
	p := filepath.Join(e.trickplayDirFor(itemID, width), strconv.Itoa(tileIdx)+".jpg")
	if _, err := os.Stat(p); err != nil && width != trickplayWidth {
		// Fall back to our generated 320px tiles if client asked for another width.
		p = filepath.Join(e.trickplayDirFor(itemID, trickplayWidth), strconv.Itoa(tileIdx)+".jpg")
	}
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		return false
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=2592000, immutable")
	http.ServeContent(w, r, filepath.Base(p), fi.ModTime(), f)
	return true
}

// TrickplayCount returns how many items currently have generated trickplay thumbnails.
func (e *Engine) TrickplayCount() int {
	if e.trickplayDir == "" {
		return 0
	}
	entries, err := os.ReadDir(e.trickplayDir)
	if err != nil {
		return 0
	}
	n := 0
	for _, ent := range entries {
		if ent.IsDir() && !strings.HasSuffix(ent.Name(), ".tmp") {
			if _, err := os.Stat(filepath.Join(e.trickplayDir, ent.Name(), strconv.Itoa(trickplayWidth), "meta.json")); err == nil {
				n++
			}
		}
	}
	return n
}
