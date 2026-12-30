package native

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/abjelosevic88/pocket-homelab-watch/internal/store"
)

// Options configures the built-in Pocket Watch library engine.
type Options struct {
	MoviesDir    string
	ShowsDir     string
	DataDir      string
	TranscodeDir string
	FFmpegPath   string
	FFprobePath  string
	HWAccel      string
	TMDBKeyFunc  func(ctx context.Context) string
	HWAccelFunc  func(ctx context.Context) string
	Log          *slog.Logger
}

// Engine scans local media folders into SQLite, serves images/subtitles/direct streams,
// and manages FFmpeg HLS remux/transcoding sessions.
type Engine struct {
	store        *store.Store
	log          *slog.Logger
	moviesDir    string
	showsDir     string
	dataDir      string
	artDir       string
	subsDir      string
	trickplayDir string
	transcodeDir string
	ffmpegBin    string
	ffprobeBin   string
	tmdbKeyFunc  func(ctx context.Context) string
	hwAccelFunc  func(ctx context.Context) string

	hwMu   sync.RWMutex
	hwInfo HWInfo

	scanMu   sync.Mutex
	scanning bool
	lastScan string
	lastErr  string

	analyzeMu  sync.Mutex
	analyzing  bool
	analyzeMsg string

	subMu    sync.Mutex
	subLocks map[string]*sync.Mutex

	tcMu           sync.Mutex
	transcodes     map[string]*TranscodeSession
	directSessions map[string]directSession // playSessionID -> authorized DirectPlay item
}

type directSession struct {
	itemID  string
	expires time.Time
}

// New creates a built-in Pocket Watch media engine.
func New(st *store.Store, opts Options) *Engine {
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	artDir := filepath.Join(opts.DataDir, "native-art")
	subsDir := filepath.Join(opts.DataDir, "native-subs")
	tpDir := filepath.Join(opts.DataDir, "native-trickplay")
	tcDir := opts.TranscodeDir
	if tcDir == "" {
		tcDir = filepath.Join(opts.DataDir, "transcode")
	}
	_ = os.MkdirAll(artDir, 0o755)
	_ = os.MkdirAll(subsDir, 0o755)
	_ = os.MkdirAll(tpDir, 0o755)
	_ = os.RemoveAll(tcDir) // clean stale transcode dirs from previous runs
	_ = os.MkdirAll(tcDir, 0o755)

	e := &Engine{
		store:          st,
		log:            log,
		moviesDir:      strings.TrimRight(opts.MoviesDir, "/"),
		showsDir:       strings.TrimRight(opts.ShowsDir, "/"),
		dataDir:        opts.DataDir,
		artDir:         artDir,
		subsDir:        subsDir,
		trickplayDir:   tpDir,
		transcodeDir:   tcDir,
		ffmpegBin:      findBinary(opts.FFmpegPath, "/usr/lib/jellyfin-ffmpeg/ffmpeg", "ffmpeg"),
		ffprobeBin:     findBinary(opts.FFprobePath, "/usr/lib/jellyfin-ffmpeg/ffprobe", "ffprobe"),
		tmdbKeyFunc:    opts.TMDBKeyFunc,
		hwAccelFunc:    opts.HWAccelFunc,
		subLocks:       map[string]*sync.Mutex{},
		transcodes:     map[string]*TranscodeSession{},
		directSessions: map[string]directSession{},
	}
	e.hwInfo = DetectHWAccel(e.ffmpegBin, opts.HWAccel)
	log.Info("pocket watch native engine ready",
		"movies_dir", e.moviesDir,
		"shows_dir", e.showsDir,
		"ffmpeg", e.ffmpegBin,
		"ffprobe", e.ffprobeBin,
		"hwaccel", e.hwInfo.Active,
		"hwaccel_detail", e.hwInfo.Detail,
	)
	return e
}

func findBinary(explicit string, candidates ...string) string {
	if explicit != "" {
		if _, err := os.Stat(explicit); err == nil {
			return explicit
		}
		if p, err := exec.LookPath(explicit); err == nil {
			return p
		}
	}
	for _, c := range candidates {
		if filepath.IsAbs(c) {
			if _, err := os.Stat(c); err == nil {
				return c
			}
			continue
		}
		if p, err := exec.LookPath(c); err == nil {
			return p
		}
	}
	return ""
}

// MoviesDir returns the configured primary movies directory.
func (e *Engine) MoviesDir() string { return e.moviesDir }

// ShowsDir returns the configured primary shows directory.
func (e *Engine) ShowsDir() string { return e.showsDir }

// FFmpegPath returns the detected ffmpeg binary path.
func (e *Engine) FFmpegPath() string { return e.ffmpegBin }

// HWInfo returns detected hardware acceleration info.
func (e *Engine) HWStatus() HWInfo {
	e.hwMu.RLock()
	defer e.hwMu.RUnlock()
	return e.hwInfo
}

// RefreshHW re-evaluates hardware acceleration when the admin changes settings.
func (e *Engine) RefreshHW(mode string) HWInfo {
	info := DetectHWAccel(e.ffmpegBin, mode)
	e.hwMu.Lock()
	e.hwInfo = info
	e.hwMu.Unlock()
	return info
}

// Status reports current scan state.
func (e *Engine) Status() (scanning bool, lastScan, lastErr string) {
	e.scanMu.Lock()
	defer e.scanMu.Unlock()
	return e.scanning, e.lastScan, e.lastErr
}

// AnalyzeStatus reports background Trickplay + Intro/Credits analysis progress.
func (e *Engine) AnalyzeStatus(ctx context.Context) map[string]any {
	e.analyzeMu.Lock()
	running, msg := e.analyzing, e.analyzeMsg
	e.analyzeMu.Unlock()
	intros, outros := e.store.NativeSegmentStats(ctx)
	return map[string]any{
		"running":         running,
		"message":         msg,
		"trickplay_ready": e.TrickplayCount(),
		"intros_detected": intros,
		"outros_detected": outros,
	}
}

// Analyze runs gentle background Intro/Credits detection and Trickplay generation for items that don't have them yet.
func (e *Engine) Analyze(ctx context.Context) {
	if e.ffmpegBin == "" {
		return
	}
	e.analyzeMu.Lock()
	if e.analyzing {
		e.analyzeMu.Unlock()
		return
	}
	e.analyzing = true
	e.analyzeMsg = "Detecting TV intros and credits…"
	e.analyzeMu.Unlock()
	defer func() {
		e.analyzeMu.Lock()
		e.analyzing = false
		e.analyzeMsg = ""
		e.analyzeMu.Unlock()
	}()

	all, err := e.store.AllNativeMedia(ctx)
	if err != nil {
		return
	}
	// 1. Save chapter-based segments and NFO <set> collections for all items first (instant).
	bySeason := map[string][]store.NativeItem{}
	var playables []store.NativeItem
	for _, it := range all {
		if it.Type == "Movie" && it.Path != "" {
			dir := filepath.Dir(it.Path)
			stem := strings.TrimSuffix(filepath.Base(it.Path), filepath.Ext(it.Path))
			for _, nfo := range []string{filepath.Join(dir, stem+".nfo"), filepath.Join(dir, "movie.nfo")} {
				if m, err := ParseNFO(nfo); err == nil && m.SetName != "" {
					_ = e.store.EnsureAutoCollection(ctx, m.SetName, m.SetOverview, it.ID)
					break
				}
			}
		}
		if it.Type == "Movie" || it.Type == "Episode" {
			e.SaveChapterSegments(ctx, &it)
			playables = append(playables, it)
		}
		if it.Type == "Episode" && it.SeasonID != "" {
			bySeason[it.SeasonID] = append(bySeason[it.SeasonID], it)
		}
	}

	// 1b. Pre-warm chapter thumbnails across all movies first (instant from Trickplay tiles,
	// or fast keyframe seeks for 4K movies awaiting Trickplay) so Wholphin movie pages never stall.
	e.analyzeMu.Lock()
	e.analyzeMsg = "Pre-warming movie chapter thumbnails…"
	e.analyzeMu.Unlock()
	for _, it := range playables {
		if ctx.Err() != nil {
			return
		}
		if it.Type == "Movie" {
			e.PrewarmItemChapters(ctx, it)
		} else if e.HasTrickplay(it.ID, it.ModTime) {
			e.PrewarmChaptersFromTrickplay(it.ID, it.ChaptersJSON, it.RunTimeTicks)
		}
	}

	// 2. Audio-fingerprint intro detection per TV season.
	introsFound := 0
	for _, eps := range bySeason {
		if ctx.Err() != nil {
			return
		}
		introsFound += e.DetectSeasonIntros(ctx, eps)
	}
	if introsFound > 0 {
		e.log.Info("auto-detected TV intros", "count", introsFound)
	}

	// 3. Credits black-frame detection for TV episodes without chapter Outro.
	for _, it := range playables {
		if ctx.Err() != nil {
			return
		}
		if it.Type == "Episode" {
			e.DetectCreditsBlack(ctx, it)
		}
	}

	// 4. Generate Trickplay seek thumbnails (movies first, then episodes, skipping already generated).
	sort.SliceStable(playables, func(i, j int) bool {
		if playables[i].Type != playables[j].Type {
			return playables[i].Type == "Movie"
		}
		return playables[i].DateCreated > playables[j].DateCreated
	})
	e.analyzeMu.Lock()
	e.analyzeMsg = "Generating seek preview thumbnails…"
	e.analyzeMu.Unlock()
	gen := 0
	for _, it := range playables {
		if ctx.Err() != nil {
			return
		}
		if e.HasTrickplay(it.ID, it.ModTime) {
			e.PrewarmChaptersFromTrickplay(it.ID, it.ChaptersJSON, it.RunTimeTicks)
			continue
		}
		if err := e.GenerateTrickplay(ctx, it); err != nil {
			e.log.Debug("trickplay generation skipped", "item", it.Name, "err", err)
		} else {
			gen++
			e.PrewarmChaptersFromTrickplay(it.ID, it.ChaptersJSON, it.RunTimeTicks)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(150 * time.Millisecond):
		}
	}
	if gen > 0 {
		e.log.Info("trickplay thumbnails generated", "count", gen)
	}
}

// ScanReport summarises a scan run.
type ScanReport struct {
	Movies   int `json:"movies"`
	Series   int `json:"series"`
	Episodes int `json:"episodes"`
	Added    int `json:"added"`
	Pruned   int `json:"pruned"`
}

// Scan walks MOVIES_DIR, SHOWS_DIR and any enabled native_sources, updating SQLite incrementally.
func (e *Engine) Scan(ctx context.Context) (*ScanReport, error) {
	e.scanMu.Lock()
	if e.scanning {
		e.scanMu.Unlock()
		return nil, nil
	}
	e.scanning = true
	e.scanMu.Unlock()
	defer func() {
		e.scanMu.Lock()
		e.scanning = false
		e.lastScan = store.Now()
		e.scanMu.Unlock()
	}()

	var tmdb *tmdbClient
	if e.tmdbKeyFunc != nil {
		if k := strings.TrimSpace(e.tmdbKeyFunc(ctx)); k != "" {
			tmdb = newTMDB(k, e.artDir)
		}
	}

	type rootSpec struct {
		sourceID string
		kind     string // movie | series
		dir      string
	}
	var roots []rootSpec
	if e.moviesDir != "" {
		roots = append(roots, rootSpec{sourceID: "", kind: "movie", dir: e.moviesDir})
	}
	if e.showsDir != "" {
		roots = append(roots, rootSpec{sourceID: "", kind: "series", dir: e.showsDir})
	}
	if srcs, err := e.store.ListNativeSources(ctx); err == nil {
		for _, src := range srcs {
			if src.Enabled && src.Path != "" {
				roots = append(roots, rootSpec{sourceID: src.ID, kind: src.Kind, dir: src.Path})
			}
		}
	}

	keepBySource := map[string]map[string]bool{"": {}}
	var totalAdded, totalPruned int
	var firstErr string

	for _, r := range roots {
		if ctx.Err() != nil {
			break
		}
		if keepBySource[r.sourceID] == nil {
			keepBySource[r.sourceID] = map[string]bool{}
		}
		existing, _ := e.store.NativeFileStats(ctx, r.sourceID)
		var count int
		var err error
		if r.kind == "series" {
			count, err = e.scanShowsRoot(ctx, r.sourceID, r.dir, existing, keepBySource[r.sourceID], tmdb)
		} else {
			count, err = e.scanMoviesRoot(ctx, r.sourceID, r.dir, existing, keepBySource[r.sourceID], tmdb)
		}
		if err != nil {
			e.log.Warn("native scan root failed", "dir", r.dir, "kind", r.kind, "err", err)
			if firstErr == "" {
				firstErr = err.Error()
			}
			if r.sourceID != "" {
				e.store.UpdateNativeSourceStats(ctx, r.sourceID, count, err.Error())
			}
		} else {
			totalAdded += count
			if r.sourceID != "" {
				e.store.UpdateNativeSourceStats(ctx, r.sourceID, count, "")
			}
		}
	}

	// Prune deleted files per source.
	for srcID, keep := range keepBySource {
		n, err := e.store.PruneNativeItems(ctx, srcID, keep)
		if err == nil {
			totalPruned += n
		}
	}

	e.scanMu.Lock()
	e.lastErr = firstErr
	e.scanMu.Unlock()

	m, s, ep := e.store.NativeCounts(ctx)
	e.log.Info("native library scan finished", "movies", m, "series", s, "episodes", ep, "pruned", totalPruned)
	return &ScanReport{Movies: m, Series: s, Episodes: ep, Added: totalAdded, Pruned: totalPruned}, nil
}

func (e *Engine) scanMoviesRoot(ctx context.Context, sourceID, root string, existing map[string]store.NativeFileStat, keep map[string]bool, tmdb *tmdbClient) (int, error) {
	fi, err := os.Stat(root)
	if err != nil {
		return 0, err
	}
	if !fi.IsDir() {
		return 0, fmt.Errorf("%s is not a directory", root)
	}
	var files []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != root && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if IsVideoFile(p) {
			files = append(files, p)
		}
		return nil
	})
	sort.Strings(files)

	count := 0
	for _, p := range files {
		if ctx.Err() != nil {
			break
		}
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		rel, _ := filepath.Rel(root, p)
		id := store.NativeID("movie", sourceID, filepath.ToSlash(rel))
		keep[id] = true
		count++

		if prev, ok := existing[p]; ok && prev.ID == id && prev.FileSize == info.Size() && prev.ModTime == info.ModTime().Unix() {
			// File unchanged: check if external subtitles changed or artwork is missing; otherwise fast-skip!
			if cur, err := e.store.GetNativeItem(ctx, id); err == nil {
				e.refreshExternalSubs(ctx, cur)
				continue
			}
		}

		it, people, setName, setOverview := e.buildMovieItem(ctx, sourceID, id, p, rel, info, tmdb)
		if err := e.store.UpsertNativeItem(ctx, it); err != nil {
			e.log.Warn("upsert movie", "path", p, "err", err)
			continue
		}
		e.SaveChapterSegments(ctx, it)
		if setName != "" {
			_ = e.store.EnsureAutoCollection(ctx, setName, setOverview, it.ID)
		}
		if len(people) > 0 {
			_ = e.store.ReplaceNativeItemPeople(ctx, it.ID, people)
		}
	}
	return count, nil
}

func (e *Engine) buildMovieItem(ctx context.Context, sourceID, id, path, rel string, info os.FileInfo, tmdb *tmdbClient) (*store.NativeItem, []store.NativePerson, string, string) {
	dir := filepath.Dir(path)
	// Prefer parent folder name when movie lives in its own folder ("Movie (2024)/file.mkv").
	nameHint := filepath.Base(path)
	if strings.Contains(filepath.ToSlash(rel), "/") {
		nameHint = filepath.Base(dir)
	}
	title, yr := ParseTitleYear(nameHint)
	if title == "" {
		title = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}

	it := &store.NativeItem{
		ID:          id,
		SourceID:    sourceID,
		Type:        "Movie",
		Path:        path,
		RelPath:     filepath.ToSlash(rel),
		FileSize:    info.Size(),
		ModTime:     info.ModTime().Unix(),
		Name:        title,
		SortName:    store.SortTitle(title),
		Year:        yr,
		DateCreated: info.ModTime().UTC().Format(time.RFC3339),
	}

	var people []store.NativePerson
	var setName, setOverview string
	// 1. Check NFO (<stem>.nfo or movie.nfo)
	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	for _, nfo := range []string{filepath.Join(dir, stem+".nfo"), filepath.Join(dir, "movie.nfo")} {
		if m, err := ParseNFO(nfo); err == nil {
			applyNFO(it, m)
			people = m.People
			setName, setOverview = m.SetName, m.SetOverview
			break
		}
	}

	// 2. Local artwork
	art := DiscoverMovieArtwork(path)
	it.PosterPath, it.BackdropPath, it.ThumbPath, it.LogoPath = art.Poster, art.Backdrop, art.Thumb, art.Logo

	// 3. FFprobe media streams & chapters
	probe, _ := ProbeFile(ctx, e.ffprobeBin, path)
	if probe != nil {
		it.Container = probe.Container
		it.RunTimeTicks = probe.RunTimeTicks
		it.Bitrate = probe.Bitrate
		extSubs := DiscoverExternalSubtitles(path, probe.Streams)
		allStreams := append(probe.Streams, extSubs...)
		if b, err := json.Marshal(allStreams); err == nil {
			it.StreamsJSON = string(b)
		}
		if b, err := json.Marshal(probe.Chapters); err == nil {
			it.ChaptersJSON = string(b)
		}
	}

	// 4. Optional TMDB enrichment for missing fields/art
	if tmdb != nil && (it.Overview == "" || it.PosterPath == "" || it.BackdropPath == "" || it.TMDBID == "") {
		if tp := tmdb.enrichMovie(ctx, it); len(tp) > 0 && len(people) == 0 {
			people = tp
		}
	}

	it.ImageTag = imageTagFor(it.PosterPath, it.BackdropPath, it.ThumbPath, it.LogoPath)
	return it, people, setName, setOverview
}

func (e *Engine) scanShowsRoot(ctx context.Context, sourceID, root string, existing map[string]store.NativeFileStat, keep map[string]bool, tmdb *tmdbClient) (int, error) {
	fi, err := os.Stat(root)
	if err != nil {
		return 0, err
	}
	if !fi.IsDir() {
		return 0, fmt.Errorf("%s is not a directory", root)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0, err
	}

	epCount := 0
	for _, entry := range entries {
		if ctx.Err() != nil {
			break
		}
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		seriesDir := filepath.Join(root, entry.Name())
		// Collect all video files inside this show folder (supports both flat and Season N subfolders).
		var epFiles []string
		_ = filepath.WalkDir(seriesDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() && p != seriesDir && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			if !d.IsDir() && IsVideoFile(p) {
				epFiles = append(epFiles, p)
			}
			return nil
		})
		if len(epFiles) == 0 {
			continue
		}
		sort.Strings(epFiles)

		seriesID := store.NativeID("series", sourceID, entry.Name())
		keep[seriesID] = true

		seriesInfo, _ := entry.Info()
		seriesItem, seriesPeople, tvData := e.buildSeriesItem(ctx, sourceID, seriesID, seriesDir, entry.Name(), seriesInfo, tmdb)
		if err := e.store.UpsertNativeItem(ctx, seriesItem); err != nil {
			e.log.Warn("upsert series", "dir", seriesDir, "err", err)
			continue
		}
		if len(seriesPeople) > 0 {
			_ = e.store.ReplaceNativeItemPeople(ctx, seriesItem.ID, seriesPeople)
		}

		// Track seasons we see for this show.
		seasonsSeen := map[int]string{}
		for _, p := range epFiles {
			if ctx.Err() != nil {
				break
			}
			info, err := os.Stat(p)
			if err != nil {
				continue
			}
			rel, _ := filepath.Rel(root, p)
			epID := store.NativeID("episode", sourceID, filepath.ToSlash(rel))
			keep[epID] = true
			epCount++

			sNum, eNum, eEnd, epTitle, parsed := ParseEpisodeFilename(p)
			// If filename didn't have season number, check parent directory name.
			parentDir := filepath.Dir(p)
			if !parsed {
				if dn, ok := ParseSeasonDir(filepath.Base(parentDir)); ok {
					sNum = dn
				} else {
					sNum = 1
				}
			}
			seasonID := store.NativeID("season", seriesID, strconv.Itoa(sNum))
			keep[seasonID] = true
			if _, ok := seasonsSeen[sNum]; !ok {
				seasonsSeen[sNum] = parentDir
			}

			if prev, ok := existing[p]; ok && prev.ID == epID && prev.FileSize == info.Size() && prev.ModTime == info.ModTime().Unix() {
				if cur, err := e.store.GetNativeItem(ctx, epID); err == nil {
					if applyTVMazeEpisodeMetadata(tvData, cur) {
						_ = e.store.UpsertNativeItem(ctx, cur)
					}
					e.refreshExternalSubs(ctx, cur)
					continue
				}
			}

			epItem := e.buildEpisodeItem(ctx, sourceID, epID, seriesItem, seasonID, sNum, eNum, eEnd, epTitle, p, rel, info, tmdb)
			applyTVMazeEpisodeMetadata(tvData, epItem)
			if err := e.store.UpsertNativeItem(ctx, epItem); err != nil {
				e.log.Warn("upsert episode", "path", p, "err", err)
			} else {
				e.SaveChapterSegments(ctx, epItem)
			}
		}

		// Upsert season items.
		for sNum, sDir := range seasonsSeen {
			seasonID := store.NativeID("season", seriesID, strconv.Itoa(sNum))
			sName := fmt.Sprintf("Season %d", sNum)
			if sNum == 0 {
				sName = "Specials"
			}
			sn := sNum
			sPoster := DiscoverSeasonArtwork(seriesDir, sDir, sNum)
			if sPoster == "" {
				sPoster = e.tvmazeSeasonPoster(ctx, tvData, seriesItem.ID, sNum)
			}
			if sPoster == "" {
				sPoster = seriesItem.PosterPath
			}
			sItem := &store.NativeItem{
				ID:           seasonID,
				SourceID:     sourceID,
				Type:         "Season",
				Path:         sDir,
				Name:         sName,
				SortName:     fmt.Sprintf("%04d", sNum),
				SeriesID:     seriesItem.ID,
				SeriesName:   seriesItem.Name,
				SeasonNum:    &sn,
				PosterPath:   sPoster,
				BackdropPath: seriesItem.BackdropPath,
				ImageTag:     imageTagFor(sPoster, seriesItem.BackdropPath, "", ""),
				DateCreated:  seriesItem.DateCreated,
			}
			_ = e.store.UpsertNativeItem(ctx, sItem)
		}
	}
	return epCount, nil
}

func (e *Engine) buildSeriesItem(ctx context.Context, sourceID, id, dir, dirName string, info os.FileInfo, tmdb *tmdbClient) (*store.NativeItem, []store.NativePerson, *tvmazeShow) {
	title, yr := ParseTitleYear(dirName)
	if title == "" {
		title = dirName
	}
	created := store.Now()
	var mod int64
	if info != nil {
		created = info.ModTime().UTC().Format(time.RFC3339)
		mod = info.ModTime().Unix()
	}
	it := &store.NativeItem{
		ID:          id,
		SourceID:    sourceID,
		Type:        "Series",
		Path:        dir,
		RelPath:     dirName,
		ModTime:     mod,
		Name:        title,
		SortName:    store.SortTitle(title),
		Year:        yr,
		DateCreated: created,
	}
	var people []store.NativePerson
	if m, err := ParseNFO(filepath.Join(dir, "tvshow.nfo")); err == nil {
		applyNFO(it, m)
		people = m.People
	}
	art := DiscoverSeriesArtwork(dir)
	it.PosterPath, it.BackdropPath, it.ThumbPath, it.LogoPath = art.Poster, art.Backdrop, art.Thumb, art.Logo
	if tmdb != nil && (it.Overview == "" || it.PosterPath == "" || it.BackdropPath == "" || it.TMDBID == "") {
		if tp := tmdb.enrichSeries(ctx, it); len(tp) > 0 && len(people) == 0 {
			people = tp
		}
	}
	// Free zero-config TVMaze metadata & official artwork bundle (show + seasons + episodes).
	tvData := e.enrichSeriesTVMaze(ctx, it)
	it.ImageTag = imageTagFor(it.PosterPath, it.BackdropPath, it.ThumbPath, it.LogoPath)
	return it, people, tvData
}

func (e *Engine) buildEpisodeItem(ctx context.Context, sourceID, id string, series *store.NativeItem, seasonID string, sNum, eNum, eEnd int, epTitle, path, rel string, info os.FileInfo, tmdb *tmdbClient) *store.NativeItem {
	sn := sNum
	var en, ee *int
	if eNum > 0 {
		v := eNum
		en = &v
	}
	if eEnd > eNum {
		v := eEnd
		ee = &v
	}
	name := epTitle
	if name == "" {
		if eNum > 0 {
			name = fmt.Sprintf("Episode %d", eNum)
		} else {
			name = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
		}
	}
	it := &store.NativeItem{
		ID:           id,
		SourceID:     sourceID,
		Type:         "Episode",
		Path:         path,
		RelPath:      filepath.ToSlash(rel),
		FileSize:     info.Size(),
		ModTime:      info.ModTime().Unix(),
		Name:         name,
		SortName:     fmt.Sprintf("%03d-%03d %s", sNum, eNum, name),
		Year:         series.Year,
		Genres:       series.Genres,
		SeriesID:     series.ID,
		SeriesName:   series.Name,
		SeasonID:     seasonID,
		SeasonNum:    &sn,
		EpisodeNum:   en,
		EpisodeEnd:   ee,
		PosterPath:   series.PosterPath,
		BackdropPath: series.BackdropPath,
		ThumbPath:    DiscoverEpisodeThumb(path),
		DateCreated:  info.ModTime().UTC().Format(time.RFC3339),
	}
	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if m, err := ParseNFO(filepath.Join(filepath.Dir(path), stem+".nfo")); err == nil {
		applyNFO(it, m)
		if m.Season != nil {
			it.SeasonNum = m.Season
		}
		if m.Episode != nil {
			it.EpisodeNum = m.Episode
		}
	}
	probe, _ := ProbeFile(ctx, e.ffprobeBin, path)
	if probe != nil {
		it.Container = probe.Container
		it.RunTimeTicks = probe.RunTimeTicks
		it.Bitrate = probe.Bitrate
		extSubs := DiscoverExternalSubtitles(path, probe.Streams)
		allStreams := append(probe.Streams, extSubs...)
		if b, err := json.Marshal(allStreams); err == nil {
			it.StreamsJSON = string(b)
		}
		if b, err := json.Marshal(probe.Chapters); err == nil {
			it.ChaptersJSON = string(b)
		}
	}
	if tmdb != nil && series.TMDBID != "" && (it.Overview == "" || it.ThumbPath == "" || strings.HasPrefix(it.Name, "Episode ")) {
		tmdb.enrichEpisode(ctx, series.TMDBID, it)
	}
	it.ImageTag = imageTagFor(it.ThumbPath, it.PosterPath, it.BackdropPath, "")
	return it
}

// refreshExternalSubs updates external subtitle entries if new .srt/.vtt files appeared next to a video.
func (e *Engine) refreshExternalSubs(ctx context.Context, it *store.NativeItem) {
	if it.Path == "" {
		return
	}
	var cur []struct {
		IsExternal bool `json:"IsExternal"`
	}
	_ = json.Unmarshal([]byte(it.StreamsJSON), &cur)
	var embedded []any
	var all []json.RawMessage
	if json.Unmarshal([]byte(it.StreamsJSON), &all) != nil {
		return
	}
	for i, raw := range all {
		if i < len(cur) && !cur[i].IsExternal {
			embedded = append(embedded, raw)
		}
	}
	// Decode embedded streams properly to compute next index.
	var embTyped []struct {
		Index int `json:"Index"`
	}
	for _, raw := range embedded {
		var x struct {
			Index int `json:"Index"`
		}
		if b, ok := raw.(json.RawMessage); ok && json.Unmarshal(b, &x) == nil {
			embTyped = append(embTyped, x)
		}
	}
	// Rebuild full stream list only when external subtitle count or paths changed.
	var existingStreams []any
	var fullStreams []map[string]any
	if json.Unmarshal([]byte(it.StreamsJSON), &fullStreams) != nil {
		return
	}
	var embJF []any
	oldExtPaths := []string{}
	for _, m := range fullStreams {
		if ext, _ := m["IsExternal"].(bool); ext {
			if p, _ := m["Path"].(string); p != "" {
				oldExtPaths = append(oldExtPaths, p)
			}
		} else {
			embJF = append(embJF, m)
		}
	}
	// Re-discover external subs.
	var existingJF []struct {
		Index int `json:"Index"`
	}
	_ = existingStreams
	_ = existingJF
	_ = embTyped
	newExt := DiscoverExternalSubtitles(it.Path, nil)
	newExtPaths := make([]string, 0, len(newExt))
	for _, s := range newExt {
		newExtPaths = append(newExtPaths, s.Path)
	}
	if strings.Join(oldExtPaths, "\x00") == strings.Join(newExtPaths, "\x00") {
		return
	}
	for _, s := range newExt {
		embJF = append(embJF, s)
	}
	if b, err := json.Marshal(embJF); err == nil {
		it.StreamsJSON = string(b)
		_ = e.store.UpsertNativeItem(ctx, it)
	}
}

func applyNFO(it *store.NativeItem, m *NFOMeta) {
	if m.Title != "" {
		it.Name = m.Title
	}
	if m.OriginalTitle != "" {
		it.OriginalTitle = m.OriginalTitle
	}
	if m.SortTitle != "" {
		it.SortName = m.SortTitle
	} else if m.Title != "" {
		it.SortName = store.SortTitle(m.Title)
	}
	if m.Year > 0 {
		it.Year = m.Year
	}
	if m.PremiereDate != "" {
		it.PremiereDate = m.PremiereDate
	}
	if m.EndDate != "" {
		it.EndDate = m.EndDate
	}
	if m.Status != "" {
		it.Status = m.Status
	}
	if m.OfficialRating != "" {
		it.OfficialRating = m.OfficialRating
	}
	if m.CommunityRating > 0 {
		it.CommunityRating = m.CommunityRating
	}
	if m.CriticRating > 0 {
		it.CriticRating = m.CriticRating
	}
	if m.Overview != "" {
		it.Overview = m.Overview
	}
	if m.Tagline != "" {
		it.Tagline = m.Tagline
	}
	if len(m.Genres) > 0 {
		it.Genres = m.Genres
	}
	if m.Studio != "" {
		it.Studio = m.Studio
	}
	if m.TMDBID != "" {
		it.TMDBID = m.TMDBID
	}
	if m.IMDBID != "" {
		it.IMDBID = m.IMDBID
	}
	if m.TVDBID != "" {
		it.TVDBID = m.TVDBID
	}
}

func imageTagFor(paths ...string) string {
	var parts []string
	for _, p := range paths {
		if p == "" {
			continue
		}
		if fi, err := os.Stat(p); err == nil {
			parts = append(parts, p+"|"+strconv.FormatInt(fi.ModTime().Unix(), 10)+"|"+strconv.FormatInt(fi.Size(), 10))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return store.NativeID(parts...)[:12]
}
