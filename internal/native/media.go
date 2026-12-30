package native

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/abjelosevic88/pocket-homelab-watch/internal/jellyfin"
	"github.com/abjelosevic88/pocket-homelab-watch/internal/store"
)

// normUUID strips dashes from 36-char Jellyfin UUIDs so both hyphenated and 32-hex IDs match.
func normUUID(id string) string {
	if len(id) == 36 && id[8] == '-' && id[13] == '-' && id[18] == '-' && id[23] == '-' {
		return strings.ToLower(strings.ReplaceAll(id, "-", ""))
	}
	return id
}

// ServeImage serves artwork for a native item or person, generating an episode still via FFmpeg if needed.
func (e *Engine) ServeImage(w http.ResponseWriter, r *http.Request, id, imgType string) bool {
	ctx := r.Context()
	id = normUUID(id)
	// Check person first if not an item.
	it, err := e.store.GetNativeItem(ctx, id)
	if err != nil {
		if p, perr := e.store.GetNativePerson(ctx, id); perr == nil && p.PhotoPath != "" {
			if strings.HasPrefix(p.PhotoPath, "http://") || strings.HasPrefix(p.PhotoPath, "https://") {
				return false
			}
			return e.serveImageFile(w, r, p.PhotoPath)
		}
		return false
	}

	var path string
	switch strings.ToLower(imgType) {
	case "primary":
		if it.Type == "Episode" {
			path = it.ThumbPath
			if path == "" {
				path = e.ensureTVMazeEpisodeThumb(ctx, it)
			}
			if path == "" && it.Path != "" && e.ffmpegBin != "" {
				path = e.ensureEpisodeThumb(ctx, it.ID, it.Path, it.RunTimeTicks)
			}
			if path == "" {
				path = it.PosterPath
			}
		} else {
			path = it.PosterPath
		}
	case "backdrop":
		path = it.BackdropPath
		if path == "" {
			path = it.ThumbPath
		}
	case "thumb", "banner", "art":
		path = it.ThumbPath
		if path == "" && it.Type == "Episode" {
			path = e.ensureTVMazeEpisodeThumb(ctx, it)
		}
		if path == "" {
			path = it.BackdropPath
		}
		if path == "" && it.Type == "Episode" && it.Path != "" && e.ffmpegBin != "" {
			path = e.ensureEpisodeThumb(ctx, it.ID, it.Path, it.RunTimeTicks)
		}
	case "logo":
		path = it.LogoPath
	default:
		path = it.PosterPath
	}
	if path == "" {
		return false
	}
	return e.serveImageFile(w, r, path)
}

func (e *Engine) serveImageFile(w http.ResponseWriter, r *http.Request, path string) bool {
	// Respect Jellyfin resize params (fillWidth, fillHeight, maxWidth, maxHeight) so
	// Android TV / phone clients get lightweight ~25 KB thumbnails instead of 2000x3000 1.5 MB JPEGs.
	maxW := firstPosInt(r.URL.Query(), "fillWidth", "maxWidth", "width")
	maxH := firstPosInt(r.URL.Query(), "fillHeight", "maxHeight", "height")
	if (maxW > 0 || maxH > 0) && e.artDir != "" {
		if resized := e.resizedImage(path, maxW, maxH); resized != "" {
			path = resized
		}
	}

	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		return false
	}
	// Use ETag (If-None-Match) instead of http.ServeContent's If-Modified-Since check,
	// so clients with a stale If-Modified-Since from a previous 404 never receive a bogus 304.
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%d", path, fi.Size(), fi.ModTime().Unix())))
	etag := `"` + hex.EncodeToString(sum[:8]) + `"`
	w.Header().Set("ETag", etag)
	if r.URL.Query().Get("tag") != "" {
		w.Header().Set("Cache-Control", "public, max-age=2592000, immutable")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if inm := strings.TrimSpace(r.Header.Get("If-None-Match")); inm != "" && inm == etag {
		w.WriteHeader(http.StatusNotModified)
		return true
	}
	ct := "image/jpeg"
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		ct = "image/png"
	case ".webp":
		ct = "image/webp"
	case ".svg":
		ct = "image/svg+xml"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return true
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
	return true
}

func firstPosInt(q map[string][]string, keys ...string) int {
	for _, want := range keys {
		for k, vs := range q {
			if strings.EqualFold(k, want) && len(vs) > 0 {
				if n, err := strconv.Atoi(vs[0]); err == nil && n > 0 {
					return n
				}
			}
		}
	}
	return 0
}

func (e *Engine) resizedImage(srcPath string, maxW, maxH int) string {
	ext := strings.ToLower(filepath.Ext(srcPath))
	if ext != ".jpg" && ext != ".jpeg" && ext != ".png" {
		return ""
	}
	fi, err := os.Stat(srcPath)
	if err != nil || fi.Size() < 64*1024 {
		// Already tiny (<64 KB), serve directly without re-encoding.
		return ""
	}
	// Bucket sizes to avoid unbounded cache entries (round up to nearest 64px, cap at 1920).
	bucket := func(v int) int {
		if v <= 0 {
			return 0
		}
		if v > 1920 {
			v = 1920
		}
		return ((v + 63) / 64) * 64
	}
	bw, bh := bucket(maxW), bucket(maxH)
	keySum := sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%d|%dx%d", srcPath, fi.Size(), fi.ModTime().Unix(), bw, bh)))
	cacheDir := filepath.Join(e.artDir, "resized")
	dst := filepath.Join(cacheDir, hex.EncodeToString(keySum[:12])+".jpg")
	if dfi, err := os.Stat(dst); err == nil && dfi.Size() > 0 {
		return dst
	}

	f, err := os.Open(srcPath)
	if err != nil {
		return ""
	}
	img, _, err := image.Decode(f)
	_ = f.Close()
	if err != nil {
		return ""
	}
	sb := img.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	if sw <= 0 || sh <= 0 {
		return ""
	}
	// Compute target dimensions preserving aspect ratio (never upscale).
	tw, th := sw, sh
	if bw > 0 && tw > bw {
		th = th * bw / tw
		tw = bw
	}
	if bh > 0 && th > bh {
		tw = tw * bh / th
		th = bh
	}
	if tw >= sw && th >= sh {
		return ""
	}
	if tw < 16 {
		tw = 16
	}
	if th < 16 {
		th = 16
	}

	out := downscaleBilinear(img, tw, th)
	_ = os.MkdirAll(cacheDir, 0o755)
	tmp := dst + ".tmp"
	of, err := os.Create(tmp)
	if err != nil {
		return ""
	}
	err = jpeg.Encode(of, out, &jpeg.Options{Quality: 85})
	_ = of.Close()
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

func downscaleBilinear(src image.Image, tw, th int) *image.RGBA {
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, tw, th))
	xRatio := float64(sw) / float64(tw)
	yRatio := float64(sh) / float64(th)
	for y := 0; y < th; y++ {
		sy := (float64(y)+0.5)*yRatio - 0.5
		if sy < 0 {
			sy = 0
		}
		y0 := int(sy)
		y1 := y0 + 1
		if y1 >= sh {
			y1 = sh - 1
		}
		wy := sy - float64(y0)
		for x := 0; x < tw; x++ {
			sx := (float64(x)+0.5)*xRatio - 0.5
			if sx < 0 {
				sx = 0
			}
			x0 := int(sx)
			x1 := x0 + 1
			if x1 >= sw {
				x1 = sw - 1
			}
			wx := sx - float64(x0)

			c00 := color.RGBAModel.Convert(src.At(sb.Min.X+x0, sb.Min.Y+y0)).(color.RGBA)
			c10 := color.RGBAModel.Convert(src.At(sb.Min.X+x1, sb.Min.Y+y0)).(color.RGBA)
			c01 := color.RGBAModel.Convert(src.At(sb.Min.X+x0, sb.Min.Y+y1)).(color.RGBA)
			c11 := color.RGBAModel.Convert(src.At(sb.Min.X+x1, sb.Min.Y+y1)).(color.RGBA)

			blend := func(a, b, c, d uint8) uint8 {
				top := float64(a)*(1-wx) + float64(b)*wx
				bot := float64(c)*(1-wx) + float64(d)*wx
				v := top*(1-wy) + bot*wy + 0.5
				if v < 0 {
					return 0
				}
				if v > 255 {
					return 255
				}
				return uint8(v)
			}
			dst.SetRGBA(x, y, color.RGBA{
				R: blend(c00.R, c10.R, c01.R, c11.R),
				G: blend(c00.G, c10.G, c01.G, c11.G),
				B: blend(c00.B, c10.B, c01.B, c11.B),
				A: 255,
			})
		}
	}
	return dst
}

var chapterSem = make(chan struct{}, 3)

// ServeChapterImage extracts (on demand, fast keyframe seek) and caches a 16:9 scene
// thumbnail for chapterIdx of item id, matching Jellyfin's /Items/{id}/Images/Chapter/{idx}.
func (e *Engine) ServeChapterImage(w http.ResponseWriter, r *http.Request, id string, chapterIdx int) bool {
	if chapterIdx < 0 || e.artDir == "" {
		return false
	}
	ctx := r.Context()
	id = normUUID(id)
	it, err := e.store.GetNativeItem(ctx, id)
	if err != nil || it.Path == "" || it.ChaptersJSON == "" || it.ChaptersJSON == "[]" {
		return false
	}
	var chs []jellyfin.Chapter
	if json.Unmarshal([]byte(it.ChaptersJSON), &chs) != nil || chapterIdx >= len(chs) {
		return false
	}
	chapDir := filepath.Join(e.artDir, "chapters")
	dst := filepath.Join(chapDir, fmt.Sprintf("%s_%d.jpg", it.ID, chapterIdx))
	if fi, err := os.Stat(dst); err == nil && fi.Size() > 0 {
		return e.serveImageFile(w, r, dst)
	}

	startSec := chapterStartSec(chs, chapterIdx, it.RunTimeTicks)
	// Fast path (~5 ms, zero FFmpeg / zero 4K MKV seek): slice directly from Trickplay tile if ready!
	if e.extractChapterFromTrickplay(it.ID, startSec, dst) {
		return e.serveImageFile(w, r, dst)
	}

	if e.ffmpegBin == "" {
		return false
	}
	select {
	case chapterSem <- struct{}{}:
		defer func() { <-chapterSem }()
	case <-ctx.Done():
		return false
	}
	// Re-check cache after acquiring semaphore (another concurrent request may have generated it).
	if fi, err := os.Stat(dst); err == nil && fi.Size() > 0 {
		return e.serveImageFile(w, r, dst)
	}

	_ = os.MkdirAll(chapDir, 0o755)
	tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	tmp := dst + ".tmp.jpg"
	cmd := exec.CommandContext(tctx, e.ffmpegBin,
		"-hide_banner", "-loglevel", "error",
		"-threads", "2",
		"-noaccurate_seek",
		"-skip_frame", "nokey",
		"-ss", strconv.FormatInt(startSec, 10),
		"-i", it.Path,
		"-an", "-sn", "-dn",
		"-vframes", "1",
		"-vf", "scale=640:360:force_original_aspect_ratio=increase,crop=640:360,setsar=1",
		"-q:v", "4",
		"-y", tmp,
	)
	if err := cmd.Run(); err != nil {
		_ = os.Remove(tmp)
		return false
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return false
	}
	return e.serveImageFile(w, r, dst)
}

func chapterStartSec(chs []jellyfin.Chapter, chapterIdx int, runtimeTicks int64) int64 {
	startSec := chs[chapterIdx].StartPositionTicks / jellyfin.Ticks
	nextSec := runtimeTicks / jellyfin.Ticks
	if chapterIdx+1 < len(chs) {
		nextSec = chs[chapterIdx+1].StartPositionTicks / jellyfin.Ticks
	}
	if nextSec-startSec > 15 {
		startSec += 5
	}
	if startSec < 0 {
		startSec = 0
	}
	return startSec
}

// extractChapterFromTrickplay crops the chapter's matching frame directly from an existing
// Trickplay sprite tile in pure Go (~5 ms, zero FFmpeg, zero MKV seek).
func (e *Engine) extractChapterFromTrickplay(itemID string, startSec int64, dst string) bool {
	if e.trickplayDir == "" {
		return false
	}
	tpDir := e.trickplayDirFor(itemID, trickplayWidth)
	b, err := os.ReadFile(filepath.Join(tpDir, "meta.json"))
	if err != nil {
		return false
	}
	var m trickplayMetaFile
	if json.Unmarshal(b, &m) != nil || m.Width <= 0 || m.Height <= 0 || m.TileWidth <= 0 || m.TileHeight <= 0 || m.Interval <= 0 {
		return false
	}
	intervalSec := int64(m.Interval / 1000)
	if intervalSec <= 0 {
		intervalSec = 10
	}
	thumbIdx := int(startSec / intervalSec)
	if thumbIdx < 0 {
		thumbIdx = 0
	}
	if thumbIdx >= m.ThumbnailCount {
		thumbIdx = m.ThumbnailCount - 1
	}
	perTile := m.TileWidth * m.TileHeight
	tileIdx := thumbIdx / perTile
	inTile := thumbIdx % perTile
	col := inTile % m.TileWidth
	row := inTile / m.TileWidth

	tf, err := os.Open(filepath.Join(tpDir, strconv.Itoa(tileIdx)+".jpg"))
	if err != nil {
		return false
	}
	tileImg, err := jpeg.Decode(tf)
	_ = tf.Close()
	if err != nil {
		return false
	}
	rect := image.Rect(col*m.Width, row*m.Height, (col+1)*m.Width, (row+1)*m.Height).Intersect(tileImg.Bounds())
	if rect.Empty() {
		return false
	}
	type subImager interface {
		SubImage(r image.Rectangle) image.Image
	}
	si, ok := tileImg.(subImager)
	if !ok {
		return false
	}
	sub := si.SubImage(rect)
	_ = os.MkdirAll(filepath.Dir(dst), 0o755)
	tmp := dst + ".tmp.jpg"
	of, err := os.Create(tmp)
	if err != nil {
		return false
	}
	err = jpeg.Encode(of, sub, &jpeg.Options{Quality: 85})
	_ = of.Close()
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

// PrewarmChaptersFromTrickplay slices every chapter thumbnail for an item whose Trickplay
// sprite sheets already exist, so Wholphin loads all chapters in ~1 ms with zero FFmpeg delay.
func (e *Engine) PrewarmChaptersFromTrickplay(itemID, chaptersJSON string, runtimeTicks int64) bool {
	if e.artDir == "" || chaptersJSON == "" || chaptersJSON == "[]" {
		return false
	}
	var chs []jellyfin.Chapter
	if json.Unmarshal([]byte(chaptersJSON), &chs) != nil || len(chs) == 0 {
		return false
	}
	chapDir := filepath.Join(e.artDir, "chapters")
	for i := range chs {
		dst := filepath.Join(chapDir, fmt.Sprintf("%s_%d.jpg", itemID, i))
		if fi, err := os.Stat(dst); err == nil && fi.Size() > 0 {
			continue
		}
		if !e.extractChapterFromTrickplay(itemID, chapterStartSec(chs, i, runtimeTicks), dst) {
			return false // no trickplay for this item yet
		}
	}
	return true
}

// PrewarmItemChapters ensures every chapter thumbnail for a movie/episode is cached on disk,
// using fast Trickplay slicing when available and falling back to fast keyframe FFmpeg seeks.
func (e *Engine) PrewarmItemChapters(ctx context.Context, it store.NativeItem) int {
	if e.artDir == "" || it.Path == "" || it.ChaptersJSON == "" || it.ChaptersJSON == "[]" {
		return 0
	}
	if e.PrewarmChaptersFromTrickplay(it.ID, it.ChaptersJSON, it.RunTimeTicks) {
		return 0
	}
	if e.ffmpegBin == "" {
		return 0
	}
	var chs []jellyfin.Chapter
	if json.Unmarshal([]byte(it.ChaptersJSON), &chs) != nil || len(chs) == 0 {
		return 0
	}
	chapDir := filepath.Join(e.artDir, "chapters")
	_ = os.MkdirAll(chapDir, 0o755)
	done := 0
	for i := range chs {
		if ctx.Err() != nil {
			return done
		}
		dst := filepath.Join(chapDir, fmt.Sprintf("%s_%d.jpg", it.ID, i))
		if fi, err := os.Stat(dst); err == nil && fi.Size() > 0 {
			continue
		}
		startSec := chapterStartSec(chs, i, it.RunTimeTicks)
		tctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		tmp := dst + ".tmp.jpg"
		cmd := exec.CommandContext(tctx, e.ffmpegBin,
			"-hide_banner", "-loglevel", "error",
			"-threads", "2",
			"-noaccurate_seek",
			"-skip_frame", "nokey",
			"-ss", strconv.FormatInt(startSec, 10),
			"-i", it.Path,
			"-an", "-sn", "-dn",
			"-vframes", "1",
			"-vf", "scale=640:360:force_original_aspect_ratio=increase,crop=640:360,setsar=1",
			"-q:v", "4",
			"-y", tmp,
		)
		err := cmd.Run()
		cancel()
		if err != nil {
			_ = os.Remove(tmp)
			continue
		}
		if os.Rename(tmp, dst) == nil {
			done++
		} else {
			_ = os.Remove(tmp)
		}
	}
	return done
}

func (e *Engine) ensureEpisodeThumb(ctx context.Context, itemID, videoPath string, runtimeTicks int64) string {
	dst := filepath.Join(e.artDir, itemID+"_still16x9.jpg")
	if fi, err := os.Stat(dst); err == nil && fi.Size() > 0 {
		return dst
	}
	seekSec := 300
	if rt := int(runtimeTicks / jellyfin.Ticks); rt > 30 {
		seekSec = rt / 4
		if seekSec > 600 {
			seekSec = 600
		}
	}
	tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	tmp := dst + ".tmp.jpg"
	// Scale & center-crop to exact 16:9 (640x360) with square pixels so CinemaScope
	// episodes never appear vertically stretched in 16:9 TV/web episode cards.
	cmd := exec.CommandContext(tctx, e.ffmpegBin,
		"-hide_banner", "-loglevel", "error",
		"-ss", strconv.Itoa(seekSec),
		"-i", videoPath,
		"-vframes", "1",
		"-vf", "scale=640:360:force_original_aspect_ratio=increase,crop=640:360,setsar=1",
		"-q:v", "4",
		"-y", tmp,
	)
	if err := cmd.Run(); err != nil {
		_ = os.Remove(tmp)
		return ""
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return ""
	}
	return dst
}

// ServeDirectStream serves the original video file with full HTTP byte-range support.
func (e *Engine) ServeDirectStream(w http.ResponseWriter, r *http.Request, itemID string) error {
	it, err := e.store.GetNativeItem(r.Context(), itemID)
	if err != nil {
		return err
	}
	f, err := os.Open(it.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if ct := videoMIME(it.Container); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, filepath.Base(it.Path), fi.ModTime(), f)
	return nil
}

func videoMIME(container string) string {
	switch strings.ToLower(container) {
	case "mp4", "m4v":
		return "video/mp4"
	case "mkv", "matroska":
		return "video/x-matroska"
	case "webm":
		return "video/webm"
	case "mov":
		return "video/quicktime"
	case "avi":
		return "video/x-msvideo"
	case "ts", "m2ts":
		return "video/mp2t"
	}
	return "application/octet-stream"
}

// ServeSubtitle serves an external or embedded subtitle track as WebVTT (or its raw format).
// Embedded text tracks are batch-extracted once per video file and cached under DATA_DIR/native-subs,
// avoiding Jellyfin's slow per-request MKV subtitle extraction delay.
func (e *Engine) ServeSubtitle(w http.ResponseWriter, r *http.Request, itemID string, streamIdx int, wantFmt string) error {
	ctx := r.Context()
	it, err := e.store.GetNativeItem(ctx, itemID)
	if err != nil {
		return err
	}
	streams := decodeStreams(it.StreamsJSON)
	var target *jellyfin.MediaStream
	for i := range streams {
		if streams[i].Type == "Subtitle" && streams[i].Index == streamIdx {
			target = &streams[i]
			break
		}
	}
	if target == nil {
		return os.ErrNotExist
	}
	wantFmt = strings.ToLower(strings.TrimPrefix(wantFmt, "."))
	if wantFmt == "" {
		wantFmt = "vtt"
	}

	if target.IsExternal && target.Path != "" {
		if wantFmt == "vtt" {
			ext := strings.ToLower(filepath.Ext(target.Path))
			switch ext {
			case ".vtt":
				w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
				http.ServeFile(w, r, target.Path)
				return nil
			case ".srt":
				raw, err := os.ReadFile(target.Path)
				if err != nil {
					return err
				}
				w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
				w.Header().Set("Cache-Control", "no-cache") // Pocket Subtitles may nudge .srt files
				_, _ = w.Write([]byte(SRTToWebVTT(string(raw))))
				return nil
			}
		} else {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			http.ServeFile(w, r, target.Path)
			return nil
		}
	}

	// Embedded text track (or external .ass/.ssa converted to VTT): extract & cache via FFmpeg.
	cached, err := e.ensureExtractedSub(ctx, it.ID, it.Path, it.ModTime, streams, target)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	http.ServeFile(w, r, cached)
	return nil
}

func (e *Engine) itemSubLock(itemID string) *sync.Mutex {
	e.subMu.Lock()
	defer e.subMu.Unlock()
	m := e.subLocks[itemID]
	if m == nil {
		m = &sync.Mutex{}
		e.subLocks[itemID] = m
	}
	return m
}

func (e *Engine) ensureExtractedSub(ctx context.Context, itemID, videoPath string, videoMod int64, streams []jellyfin.MediaStream, target *jellyfin.MediaStream) (string, error) {
	if e.ffmpegBin == "" {
		return "", fmt.Errorf("ffmpeg not available")
	}
	dir := filepath.Join(e.subsDir, itemID)
	dst := filepath.Join(dir, strconv.Itoa(target.Index)+".vtt")
	if fi, err := os.Stat(dst); err == nil && fi.Size() > 0 && fi.ModTime().Unix() >= videoMod {
		return dst, nil
	}
	mu := e.itemSubLock(itemID)
	mu.Lock()
	defer mu.Unlock()
	if fi, err := os.Stat(dst); err == nil && fi.Size() > 0 && fi.ModTime().Unix() >= videoMod {
		return dst, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}

	// Detach extraction timeout from the HTTP request context so a client retry
	// doesn't kill an in-progress FFmpeg demux right before it finishes caching.
	tctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// External .ass/.ssa conversion (single input).
	if target.IsExternal && target.Path != "" {
		tmp := dst + ".tmp"
		cmd := exec.CommandContext(tctx, e.ffmpegBin, "-hide_banner", "-loglevel", "error", "-y", "-i", target.Path, "-f", "webvtt", tmp)
		if err := cmd.Run(); err != nil {
			_ = os.Remove(tmp)
			return "", err
		}
		if err := os.Rename(tmp, dst); err != nil {
			_ = os.Remove(tmp)
			return "", err
		}
		return dst, nil
	}

	// Single-pass batch extraction of ALL embedded text subtitle tracks in the container!
	args := []string{"-hide_banner", "-loglevel", "error", "-y", "-i", videoPath}
	var outputs [][2]string
	for _, st := range streams {
		if st.Type == "Subtitle" && !st.IsExternal && st.IsTextSubtitleStream {
			finalPath := filepath.Join(dir, strconv.Itoa(st.Index)+".vtt")
			tmpPath := finalPath + ".tmp"
			args = append(args, "-map", fmt.Sprintf("0:%d", st.Index), "-f", "webvtt", tmpPath)
			outputs = append(outputs, [2]string{tmpPath, finalPath})
		}
	}
	if len(outputs) == 0 {
		return "", os.ErrNotExist
	}
	cmd := exec.CommandContext(tctx, e.ffmpegBin, args...)
	if err := cmd.Run(); err != nil {
		for _, pair := range outputs {
			_ = os.Remove(pair[0])
		}
		return "", err
	}
	for _, pair := range outputs {
		if err := os.Rename(pair[0], pair[1]); err != nil {
			_ = os.Remove(pair[0])
		}
	}
	return dst, nil
}

var reSRTTiming = regexp.MustCompile(`^(\d{1,2}:\d{2}:\d{2}),(\d{3})\s*-->\s*(\d{1,2}:\d{2}:\d{2}),(\d{3})(.*)$`)

// SRTToWebVTT converts SubRip (.srt) text to WebVTT instantly in pure Go.
func SRTToWebVTT(srt string) string {
	srt = strings.TrimPrefix(srt, "\xef\xbb\xbf") // strip UTF-8 BOM
	srt = strings.ReplaceAll(srt, "\r\n", "\n")
	srt = strings.ReplaceAll(srt, "\r", "\n")
	lines := strings.Split(srt, "\n")
	var b strings.Builder
	b.Grow(len(srt) + 16)
	b.WriteString("WEBVTT\n\n")
	for _, line := range lines {
		if m := reSRTTiming.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			start, end := padHour(m[1]), padHour(m[3])
			fmt.Fprintf(&b, "%s.%s --> %s.%s%s\n", start, m[2], end, m[4], m[5])
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

func padHour(hms string) string {
	if len(hms) == 7 { // H:MM:SS
		return "0" + hms
	}
	return hms
}
