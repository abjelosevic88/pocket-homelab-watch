// Package native is Pocket Watch's built-in media library, metadata scanner,
// and FFmpeg streaming/transcoding engine — a drop-in, switchable replacement
// for Jellyfin over local media folders.
package native

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/abjelosevic88/pocket-homelab-watch/internal/jellyfin"
)

// VideoExts are the video containers the scanner indexes.
var VideoExts = map[string]bool{
	".mkv": true, ".mp4": true, ".m4v": true, ".avi": true, ".mov": true,
	".webm": true, ".ts": true, ".m2ts": true, ".wmv": true, ".flv": true,
	".mpg": true, ".mpeg": true, ".ogv": true,
}

var subExts = map[string]string{
	".srt": "srt",
	".vtt": "vtt",
	".ass": "ass",
	".ssa": "ssa",
	".sub": "sub",
}

// IsVideoFile reports whether name has a supported video extension and is not a sample/trailer.
func IsVideoFile(name string) bool {
	base := filepath.Base(name)
	if strings.HasPrefix(base, ".") || strings.HasPrefix(base, "._") {
		return false
	}
	ext := strings.ToLower(filepath.Ext(base))
	if !VideoExts[ext] {
		return false
	}
	low := strings.ToLower(strings.TrimSuffix(base, ext))
	if strings.HasSuffix(low, "-trailer") || strings.HasSuffix(low, ".trailer") || low == "trailer" || low == "sample" || strings.HasSuffix(low, "-sample") || strings.HasSuffix(low, ".sample") {
		return false
	}
	return true
}

// ProbeResult is the media metadata read from ffprobe.
type ProbeResult struct {
	Container    string
	DurationSec  float64
	RunTimeTicks int64
	Bitrate      int64
	Streams      []jellyfin.MediaStream
	Chapters     []jellyfin.Chapter
}

type ffprobeOutput struct {
	Format struct {
		FormatName string `json:"format_name"`
		Duration   string `json:"duration"`
		BitRate    string `json:"bit_rate"`
		Size       string `json:"size"`
	} `json:"format"`
	Streams  []ffprobeStream  `json:"streams"`
	Chapters []ffprobeChapter `json:"chapters"`
}

type ffprobeStream struct {
	Index          int               `json:"index"`
	CodecType      string            `json:"codec_type"`
	CodecName      string            `json:"codec_name"`
	Profile        string            `json:"profile"`
	Width          int               `json:"width"`
	Height         int               `json:"height"`
	Channels       int               `json:"channels"`
	ChannelLayout  string            `json:"channel_layout"`
	BitRate        string            `json:"bit_rate"`
	AvgFrameRate   string            `json:"avg_frame_rate"`
	RFrameRate     string            `json:"r_frame_rate"`
	ColorTransfer  string            `json:"color_transfer"`
	ColorPrimaries string            `json:"color_primaries"`
	PixFmt         string            `json:"pix_fmt"`
	Disposition    map[string]int    `json:"disposition"`
	Tags           map[string]string `json:"tags"`
	SideDataList   []struct {
		SideDataType string `json:"side_data_type"`
		DVProfile    int    `json:"dv_profile"`
	} `json:"side_data_list"`
}

type ffprobeChapter struct {
	StartTime string            `json:"start_time"`
	Tags      map[string]string `json:"tags"`
}

// ProbeFile runs ffprobe on a video file and converts streams & chapters into Jellyfin-compatible structs.
func ProbeFile(ctx context.Context, ffprobeBin, path string) (*ProbeResult, error) {
	if ffprobeBin == "" {
		return fallbackProbe(path), nil
	}
	pctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(pctx, ffprobeBin,
		"-v", "quiet",
		"-print_format", "json",
		"-show_format",
		"-show_streams",
		"-show_chapters",
		path,
	)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return fallbackProbe(path), nil
	}
	var raw ffprobeOutput
	if err := json.Unmarshal(out.Bytes(), &raw); err != nil {
		return fallbackProbe(path), nil
	}
	res := &ProbeResult{
		Container: containerOf(path, raw.Format.FormatName),
	}
	if d, err := strconv.ParseFloat(raw.Format.Duration, 64); err == nil && d > 0 {
		res.DurationSec = d
		res.RunTimeTicks = int64(d * float64(jellyfin.Ticks))
	}
	if br, err := strconv.ParseInt(raw.Format.BitRate, 10, 64); err == nil && br > 0 {
		res.Bitrate = br
	}
	for _, st := range raw.Streams {
		if st.Disposition["attached_pic"] == 1 {
			continue
		}
		var typ string
		switch st.CodecType {
		case "video":
			typ = "Video"
		case "audio":
			typ = "Audio"
		case "subtitle":
			typ = "Subtitle"
		default:
			continue
		}
		ms := jellyfin.MediaStream{
			Index:             st.Index,
			Type:              typ,
			Codec:             strings.ToLower(st.CodecName),
			Language:          normLang(tagCI(st.Tags, "language")),
			Title:             tagCI(st.Tags, "title"),
			IsDefault:         st.Disposition["default"] == 1,
			IsForced:          st.Disposition["forced"] == 1,
			IsHearingImpaired: st.Disposition["hearing_impaired"] == 1,
			Width:             st.Width,
			Height:            st.Height,
			Channels:          st.Channels,
			ChannelLayout:     st.ChannelLayout,
		}
		if br, err := strconv.ParseInt(st.BitRate, 10, 64); err == nil && br > 0 {
			ms.BitRate = br
		}
		if typ == "Video" {
			ms.RealFrameRate = parseFPS(st.AvgFrameRate, st.RFrameRate)
			ms.VideoRange, ms.VideoRangeType = detectHDR(st)
		}
		if typ == "Subtitle" {
			ms.IsTextSubtitleStream = isTextSubtitleCodec(ms.Codec)
		}
		ms.DisplayTitle = buildDisplayTitle(ms)
		res.Streams = append(res.Streams, ms)
	}
	for _, ch := range raw.Chapters {
		st, err := strconv.ParseFloat(ch.StartTime, 64)
		if err != nil {
			continue
		}
		name := tagCI(ch.Tags, "title")
		if name == "" {
			name = fmt.Sprintf("Chapter %d", len(res.Chapters)+1)
		}
		res.Chapters = append(res.Chapters, jellyfin.Chapter{
			StartPositionTicks: int64(st * float64(jellyfin.Ticks)),
			Name:               name,
		})
	}
	return res, nil
}

func fallbackProbe(path string) *ProbeResult {
	return &ProbeResult{
		Container: strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), "."),
	}
}

func containerOf(path, formatName string) string {
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
	if ext != "" {
		return ext
	}
	if i := strings.Index(formatName, ","); i > 0 {
		return formatName[:i]
	}
	return formatName
}

func tagCI(tags map[string]string, key string) string {
	for k, v := range tags {
		if strings.EqualFold(k, key) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func parseFPS(avg, real string) float64 {
	for _, s := range []string{avg, real} {
		if s == "" || s == "0/0" {
			continue
		}
		if a, b, ok := strings.Cut(s, "/"); ok {
			num, err1 := strconv.ParseFloat(a, 64)
			den, err2 := strconv.ParseFloat(b, 64)
			if err1 == nil && err2 == nil && den > 0 && num > 0 {
				fps := num / den
				if fps > 1 && fps < 240 {
					return fps
				}
			}
		} else if f, err := strconv.ParseFloat(s, 64); err == nil && f > 1 && f < 240 {
			return f
		}
	}
	return 0
}

func detectHDR(st ffprobeStream) (videoRange, rangeType string) {
	hasDV := false
	hasHDR10Plus := false
	for _, sd := range st.SideDataList {
		t := strings.ToLower(sd.SideDataType)
		if strings.Contains(t, "dovi") || strings.Contains(t, "dolby vision") {
			hasDV = true
		}
		if strings.Contains(t, "hdr10+") || strings.Contains(t, "dynamic hdr") {
			hasHDR10Plus = true
		}
	}
	ct := strings.ToLower(st.ColorTransfer)
	switch {
	case hasDV && ct == "smpte2084":
		return "HDR", "DOVIWithHDR10"
	case hasDV:
		return "HDR", "DOVI"
	case hasHDR10Plus:
		return "HDR", "HDR10Plus"
	case ct == "smpte2084":
		return "HDR", "HDR10"
	case ct == "arib-std-b67":
		return "HDR", "HLG"
	default:
		return "SDR", "SDR"
	}
}

func isTextSubtitleCodec(codec string) bool {
	switch strings.ToLower(codec) {
	case "subrip", "srt", "webvtt", "vtt", "ass", "ssa", "mov_text", "text", "ttml", "sami", "microdvd", "jacosub", "mpl2", "realtext", "stl", "subviewer", "subviewer1", "vplayer":
		return true
	}
	return false
}

// DiscoverExternalSubtitles scans the video's directory for matching .srt/.vtt/.ass/.ssa/.sub files
// and returns them as Jellyfin-compatible external MediaStreams starting after maxIdx.
func DiscoverExternalSubtitles(videoPath string, existing []jellyfin.MediaStream) []jellyfin.MediaStream {
	dir := filepath.Dir(videoPath)
	base := filepath.Base(videoPath)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	lowStem := strings.ToLower(stem)

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	nextIdx := 0
	for _, s := range existing {
		if s.Index >= nextIdx {
			nextIdx = s.Index + 1
		}
	}
	if nextIdx < 100 {
		nextIdx = 100 // keep external subtitle indices cleanly separated from container tracks
	}

	type subCand struct {
		path string
		name string
		ext  string
	}
	var cands []subCand
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		ext := strings.ToLower(filepath.Ext(name))
		if _, ok := subExts[ext]; !ok {
			continue
		}
		lowName := strings.ToLower(strings.TrimSuffix(name, ext))
		if lowName != lowStem && !strings.HasPrefix(lowName, lowStem+".") && !strings.HasPrefix(lowName, lowStem+"_") && !strings.HasPrefix(lowName, lowStem+"-") {
			continue
		}
		cands = append(cands, subCand{path: filepath.Join(dir, name), name: name, ext: ext})
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].name < cands[j].name })

	var out []jellyfin.MediaStream
	for _, c := range cands {
		codec := subExts[c.ext]
		rest := strings.TrimSuffix(c.name, c.ext)
		if len(rest) >= len(stem) {
			rest = rest[len(stem):]
		}
		lang, forced, def, hi := parseSubtitleFlags(rest)
		ms := jellyfin.MediaStream{
			Index:                nextIdx,
			Type:                 "Subtitle",
			Codec:                codec,
			Language:             lang,
			IsDefault:            def,
			IsForced:             forced,
			IsHearingImpaired:    hi,
			IsExternal:           true,
			IsTextSubtitleStream: codec != "sub",
			Path:                 c.path,
		}
		ms.DisplayTitle = buildDisplayTitle(ms)
		out = append(out, ms)
		nextIdx++
	}
	return out
}

func parseSubtitleFlags(suffix string) (lang string, forced, def, hi bool) {
	parts := strings.FieldsFunc(strings.ToLower(suffix), func(r rune) bool {
		return r == '.' || r == '_' || r == '-' || r == ' '
	})
	for _, p := range parts {
		switch p {
		case "forced", "force":
			forced = true
		case "default":
			def = true
		case "sdh", "hi", "cc":
			hi = true
		case "srt", "vtt", "ass", "ssa":
		default:
			if l := normLang(p); l != "" && lang == "" {
				lang = l
			}
		}
	}
	return
}

// langMap maps common 2-letter and variant language codes to ISO 639-2 (3-letter) codes.
var langMap = map[string]string{
	"en": "eng", "eng": "eng", "english": "eng",
	"sr": "srp", "srp": "srp", "scc": "srp", "serbian": "srp",
	"hr": "hrv", "hrv": "hrv", "scr": "hrv", "croatian": "hrv",
	"bs": "bos", "bos": "bos", "bosnian": "bos",
	"sl": "slv", "slv": "slv", "slovenian": "slv",
	"mk": "mkd", "mkd": "mkd", "mac": "mkd", "macedonian": "mkd",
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
	"sv": "swe", "swe": "swe", "no": "nor", "nor": "nor", "da": "dan", "dan": "dan", "fi": "fin", "fin": "fin",
	"tr": "tur", "tur": "tur", "ar": "ara", "ara": "ara", "he": "heb", "heb": "heb",
	"cs": "ces", "ces": "ces", "cze": "ces", "sk": "slk", "slk": "slk", "hu": "hun", "hun": "hun", "ro": "ron", "ron": "ron", "bg": "bul", "bul": "bul", "el": "ell", "ell": "ell", "uk": "ukr", "ukr": "ukr",
}

var langDisplay = map[string]string{
	"eng": "English", "srp": "Serbian", "hrv": "Croatian", "bos": "Bosnian",
	"slv": "Slovenian", "mkd": "Macedonian", "deu": "German", "fra": "French",
	"spa": "Spanish", "ita": "Italian", "por": "Portuguese", "nld": "Dutch",
	"pol": "Polish", "rus": "Russian", "jpn": "Japanese", "kor": "Korean",
	"zho": "Chinese", "swe": "Swedish", "nor": "Norwegian", "dan": "Danish",
	"fin": "Finnish", "tur": "Turkish", "ara": "Arabic", "heb": "Hebrew",
	"ces": "Czech", "slk": "Slovak", "hun": "Hungarian", "ron": "Romanian",
	"bul": "Bulgarian", "ell": "Greek", "ukr": "Ukrainian",
}

func normLang(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" || s == "und" || s == "unknown" {
		return ""
	}
	if v, ok := langMap[s]; ok {
		return v
	}
	// Handle locale tags like en-us, sr-latn
	if base, _, ok := strings.Cut(s, "-"); ok {
		if v, ok := langMap[base]; ok {
			return v
		}
	}
	if len(s) == 3 {
		return s
	}
	return ""
}

func langName(code string) string {
	if n, ok := langDisplay[code]; ok {
		return n
	}
	if code == "" {
		return ""
	}
	return strings.ToUpper(code)
}

func buildDisplayTitle(ms jellyfin.MediaStream) string {
	var parts []string
	if l := langName(ms.Language); l != "" {
		parts = append(parts, l)
	}
	if ms.Title != "" && !strings.EqualFold(ms.Title, langName(ms.Language)) {
		parts = append(parts, ms.Title)
	}
	switch ms.Type {
	case "Audio":
		if ms.Codec != "" {
			parts = append(parts, strings.ToUpper(ms.Codec))
		}
		switch ms.Channels {
		case 1:
			parts = append(parts, "Mono")
		case 2:
			parts = append(parts, "Stereo")
		case 6:
			parts = append(parts, "5.1")
		case 8:
			parts = append(parts, "7.1")
		}
	case "Subtitle":
		if ms.IsForced {
			parts = append(parts, "Forced")
		}
		if ms.IsHearingImpaired {
			parts = append(parts, "SDH")
		}
		if ms.Codec != "" {
			parts = append(parts, strings.ToUpper(ms.Codec))
		}
		if ms.IsExternal {
			parts = append(parts, "External")
		}
	}
	if len(parts) == 0 {
		return fmt.Sprintf("Track %d", ms.Index)
	}
	return strings.Join(parts, " · ")
}

// ---- filename parsing ----

var (
	reYearParen   = regexp.MustCompile(`\s*[\(\[]?((?:19|20)\d{2})[\)\]]?\s*$`)
	reYearInline  = regexp.MustCompile(`[.\s_\(\[]((?:19|20)\d{2})[.\s_\)\]]`)
	reSeasonDir   = regexp.MustCompile(`(?i)^(?:season|series|s)\s*0*(\d+)$`)
	reSpecialsDir = regexp.MustCompile(`(?i)^(?:specials|season\s*0+)$`)
	reEpSxxExx    = regexp.MustCompile(`(?i)[.\s_\-]S(\d{1,2})E(\d{1,3})(?:[-E]+(\d{1,3}))?(?:[.\s_\-]|$)`)
	reEpNxNN      = regexp.MustCompile(`(?i)[.\s_\-](\d{1,2})x(\d{2,3})(?:[.\s_\-]|$)`)
	reReleaseCut  = regexp.MustCompile(`(?i)\b(2160p|1080p|720p|480p|4k|uhd|bluray|blu-ray|bdrip|brrip|web-dl|webdl|webrip|hdtv|remux|repack\d*|proper|hdr10\+?|hdr|dovi|dv|x264|x265|h\.?264|h\.?265|hevc|av1|aac|ac3|eac3|ddp\d?\.?\d?|dts(?:-hd)?|truehd|atmos|flac|10bit|amzn|nf|atvp|dsnp|hmax)\b.*$`)
	reMultiSpace  = regexp.MustCompile(`\s+`)
)

// ParseTitleYear extracts a clean title and optional year from a folder or file name.
func ParseTitleYear(name string) (title string, year int) {
	s := strings.TrimSuffix(name, filepath.Ext(name))
	if m := reYearParen.FindStringSubmatchIndex(s); m != nil {
		y, _ := strconv.Atoi(s[m[2]:m[3]])
		if y >= 1900 && y <= 2100 {
			year = y
			s = strings.TrimSpace(s[:m[0]])
		}
	}
	if year == 0 {
		if m := reYearInline.FindStringSubmatchIndex(s); m != nil {
			y, _ := strconv.Atoi(s[m[2]:m[3]])
			if y >= 1900 && y <= 2100 {
				year = y
				s = strings.TrimSpace(s[:m[0]])
			}
		}
	}
	s = cleanMediaName(s)
	return s, year
}

// ParseEpisodeFilename parses season, episode (and optional end episode) and episode title from a filename.
func ParseEpisodeFilename(name string) (season, episode, episodeEnd int, epTitle string, ok bool) {
	stem := strings.TrimSuffix(filepath.Base(name), filepath.Ext(name))
	padded := " " + stem + " "
	if m := reEpSxxExx.FindStringSubmatchIndex(padded); m != nil {
		season, _ = strconv.Atoi(padded[m[2]:m[3]])
		episode, _ = strconv.Atoi(padded[m[4]:m[5]])
		if m[6] >= 0 && m[7] > m[6] {
			episodeEnd, _ = strconv.Atoi(padded[m[6]:m[7]])
		}
		after := strings.TrimSpace(padded[m[1]:])
		epTitle = cleanEpisodeTitle(after)
		return season, episode, episodeEnd, epTitle, true
	}
	if m := reEpNxNN.FindStringSubmatchIndex(padded); m != nil {
		season, _ = strconv.Atoi(padded[m[2]:m[3]])
		episode, _ = strconv.Atoi(padded[m[4]:m[5]])
		after := strings.TrimSpace(padded[m[1]:])
		epTitle = cleanEpisodeTitle(after)
		return season, episode, 0, epTitle, true
	}
	return 0, 0, 0, "", false
}

// ParseSeasonDir extracts the season number from a directory name like "Season 1", "Season 02", "Specials".
func ParseSeasonDir(name string) (int, bool) {
	name = strings.TrimSpace(name)
	if reSpecialsDir.MatchString(name) {
		return 0, true
	}
	if m := reSeasonDir.FindStringSubmatch(name); m != nil {
		n, err := strconv.Atoi(m[1])
		return n, err == nil
	}
	return 0, false
}

func cleanMediaName(s string) string {
	s = reReleaseCut.ReplaceAllString(s, "")
	// Only replace dots with spaces if there are no spaces already or dots act as separators.
	if !strings.Contains(s, " ") || strings.Count(s, ".") >= 2 {
		s = strings.ReplaceAll(s, ".", " ")
	}
	s = strings.ReplaceAll(s, "_", " ")
	s = strings.TrimRight(s, " -([")
	s = reMultiSpace.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

func cleanEpisodeTitle(s string) string {
	s = reReleaseCut.ReplaceAllString(s, "")
	s = strings.TrimLeft(s, " ._-")
	if !strings.Contains(s, " ") || strings.Count(s, ".") >= 2 {
		s = strings.ReplaceAll(s, ".", " ")
	}
	s = strings.ReplaceAll(s, "_", " ")
	s = strings.Trim(s, " -([")
	s = reMultiSpace.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}
