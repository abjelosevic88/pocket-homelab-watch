package native

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/abjelosevic88/pocket-homelab-watch/internal/jellyfin"
	"github.com/abjelosevic88/pocket-homelab-watch/internal/store"
)

const hlsSegDuration = 6 // seconds per VOD HLS segment

// HWInfo describes detected hardware transcoding support.
type HWInfo struct {
	Requested     string   `json:"requested"`
	Active        string   `json:"active"` // vaapi | qsv | nvenc | videotoolbox | none
	Available     []string `json:"available"`
	Detail        string   `json:"detail"`
	RenderDevice  string   `json:"render_device,omitempty"`
	HasTonemap    bool     `json:"has_tonemap"`
	HasOpenCL     bool     `json:"has_opencl"`
	FFmpegFound   bool     `json:"ffmpeg_found"`
	FFmpegVersion string   `json:"ffmpeg_version,omitempty"`
}

// DetectHWAccel probes FFmpeg encoders, filters, and GPU devices.
func DetectHWAccel(ffmpegBin, requested string) HWInfo {
	if requested == "" {
		requested = "auto"
	}
	info := HWInfo{Requested: requested, Active: "none", Available: []string{"none"}}
	if ffmpegBin == "" {
		info.Detail = "FFmpeg not found — direct play only"
		return info
	}
	info.FFmpegFound = true
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if out, err := exec.CommandContext(ctx, ffmpegBin, "-version").Output(); err == nil {
		if line, _, ok := strings.Cut(string(out), "\n"); ok {
			info.FFmpegVersion = strings.TrimSpace(line)
		}
	}
	encoders := ""
	if out, err := exec.CommandContext(ctx, ffmpegBin, "-hide_banner", "-encoders").Output(); err == nil {
		encoders = string(out)
	}
	filters := ""
	if out, err := exec.CommandContext(ctx, ffmpegBin, "-hide_banner", "-filters").Output(); err == nil {
		filters = string(out)
	}
	info.HasTonemap = strings.Contains(filters, "tonemap_vaapi") || strings.Contains(filters, "tonemap_opencl") || strings.Contains(filters, "libplacebo") || strings.Contains(filters, "zscale")
	info.HasOpenCL = strings.Contains(filters, "tonemap_opencl")

	// Find DRM render node on Linux (Intel/AMD GPU).
	renderDev := ""
	if entries, err := filepath.Glob("/dev/dri/renderD*"); err == nil && len(entries) > 0 {
		for _, dev := range entries {
			if f, err := os.OpenFile(dev, os.O_RDWR, 0); err == nil {
				_ = f.Close()
				renderDev = dev
				break
			}
		}
	}
	info.RenderDevice = renderDev

	hasVAAPI := renderDev != "" && strings.Contains(encoders, "h264_vaapi")
	hasQSV := renderDev != "" && strings.Contains(encoders, "h264_qsv")
	hasNVENC := false
	if _, err := os.Stat("/dev/nvidia0"); err == nil && strings.Contains(encoders, "h264_nvenc") {
		hasNVENC = true
	}
	hasVT := runtime.GOOS == "darwin" && strings.Contains(encoders, "h264_videotoolbox")

	if hasVAAPI {
		info.Available = append(info.Available, "vaapi")
	}
	if hasQSV {
		info.Available = append(info.Available, "qsv")
	}
	if hasNVENC {
		info.Available = append(info.Available, "nvenc")
	}
	if hasVT {
		info.Available = append(info.Available, "videotoolbox")
	}

	pick := func(want string) string {
		switch want {
		case "none", "off", "software":
			return "none"
		case "vaapi":
			if hasVAAPI {
				return "vaapi"
			}
		case "qsv":
			if hasQSV {
				return "qsv"
			}
		case "nvenc":
			if hasNVENC {
				return "nvenc"
			}
		case "videotoolbox":
			if hasVT {
				return "videotoolbox"
			}
		case "auto":
			// Prefer VAAPI on Linux Intel/AMD (broadest filter & tone-map support), then QSV, NVENC, VideoToolbox.
			if hasVAAPI {
				return "vaapi"
			}
			if hasQSV {
				return "qsv"
			}
			if hasNVENC {
				return "nvenc"
			}
			if hasVT {
				return "videotoolbox"
			}
		}
		return "none"
	}

	info.Active = pick(strings.ToLower(requested))
	switch info.Active {
	case "vaapi":
		info.Detail = "Hardware transcoding ready (VAAPI on " + renderDev + ")"
	case "qsv":
		info.Detail = "Hardware transcoding ready (Intel QSV on " + renderDev + ")"
	case "nvenc":
		info.Detail = "Hardware transcoding ready (NVIDIA NVENC)"
	case "videotoolbox":
		info.Detail = "Hardware transcoding ready (Apple VideoToolbox)"
	default:
		info.Detail = "Software transcoding (libx264)"
	}
	return info
}

// PlaybackRequest is the parsed Jellyfin PlaybackInfo POST body.
type PlaybackRequest struct {
	MaxStreamingBitrate  int64          `json:"MaxStreamingBitrate"`
	AudioStreamIndex     *int           `json:"AudioStreamIndex"`
	SubtitleStreamIndex  *int           `json:"SubtitleStreamIndex"`
	EnableDirectPlay     *bool          `json:"EnableDirectPlay"`
	EnableDirectStream   *bool          `json:"EnableDirectStream"`
	EnableTranscoding    *bool          `json:"EnableTranscoding"`
	AllowVideoStreamCopy *bool          `json:"AllowVideoStreamCopy"`
	AllowAudioStreamCopy *bool          `json:"AllowAudioStreamCopy"`
	DeviceProfile        *DeviceProfile `json:"DeviceProfile"`
}

type DeviceProfile struct {
	MaxStreamingBitrate int64               `json:"MaxStreamingBitrate"`
	DirectPlayProfiles  []DirectPlayProfile `json:"DirectPlayProfiles"`
	TranscodingProfiles []TranscodeProfile  `json:"TranscodingProfiles"`
	CodecProfiles       []CodecProfile      `json:"CodecProfiles"`
}

type DirectPlayProfile struct {
	Container  string `json:"Container"`
	Type       string `json:"Type"`
	VideoCodec string `json:"VideoCodec"`
	AudioCodec string `json:"AudioCodec"`
}

type TranscodeProfile struct {
	Container        string `json:"Container"`
	Type             string `json:"Type"`
	VideoCodec       string `json:"VideoCodec"`
	AudioCodec       string `json:"AudioCodec"`
	Protocol         string `json:"Protocol"`
	MaxAudioChannels string `json:"MaxAudioChannels"`
}

type CodecProfile struct {
	Type       string `json:"Type"`
	Codec      string `json:"Codec"`
	Conditions []struct {
		Condition string `json:"Condition"`
		Property  string `json:"Property"`
		Value     string `json:"Value"`
	} `json:"Conditions"`
}

// TranscodePlan captures all encoding decisions for a single play session.
type TranscodePlan struct {
	PlaySessionID string
	ItemID        string
	FilePath      string
	DurationSec   float64
	VideoCopy     bool
	AudioCopy     bool
	AudioIndex    int // ffprobe stream index (-1 = first audio)
	BurnSubIndex  int // ffprobe stream index (-1 = none)
	MaxBitrate    int64
	MaxWidth      int
	MaxChannels   int
	SourceHDR     bool
	SourceVideo   jellyfin.MediaStream
}

// DecidePlayback builds a Jellyfin-compatible PlaybackInfo response and registers a transcode plan if needed.
func (e *Engine) DecidePlayback(it *store.NativeItem, rawBody map[string]any) (*jellyfin.PlaybackInfo, error) {
	var req PlaybackRequest
	if rawBody != nil {
		if b, err := json.Marshal(rawBody); err == nil {
			_ = json.Unmarshal(b, &req)
		}
	}
	streams := decodeStreams(it.StreamsJSON)
	var videoStream *jellyfin.MediaStream
	var audioStreams []jellyfin.MediaStream
	var subStreams []jellyfin.MediaStream
	for i := range streams {
		switch streams[i].Type {
		case "Video":
			if videoStream == nil {
				videoStream = &streams[i]
			}
		case "Audio":
			audioStreams = append(audioStreams, streams[i])
		case "Subtitle":
			subStreams = append(subStreams, streams[i])
		}
	}

	defAudio := -1
	for _, a := range audioStreams {
		if a.IsDefault {
			defAudio = a.Index
			break
		}
	}
	if defAudio < 0 && len(audioStreams) > 0 {
		defAudio = audioStreams[0].Index
	}

	chosenAudio := defAudio
	if req.AudioStreamIndex != nil && *req.AudioStreamIndex >= 0 {
		chosenAudio = *req.AudioStreamIndex
	}
	var audioStream *jellyfin.MediaStream
	for i := range audioStreams {
		if audioStreams[i].Index == chosenAudio {
			audioStream = &audioStreams[i]
			break
		}
	}
	if audioStream == nil && len(audioStreams) > 0 {
		audioStream = &audioStreams[0]
		chosenAudio = audioStream.Index
	}

	burnSub := -1
	if req.SubtitleStreamIndex != nil && *req.SubtitleStreamIndex >= 0 {
		for _, sub := range subStreams {
			if sub.Index == *req.SubtitleStreamIndex && !sub.IsTextSubtitleStream && !sub.IsExternal {
				burnSub = sub.Index
				break
			}
		}
	}

	maxBitrate := req.MaxStreamingBitrate
	if maxBitrate <= 0 && req.DeviceProfile != nil && req.DeviceProfile.MaxStreamingBitrate > 0 {
		maxBitrate = req.DeviceProfile.MaxStreamingBitrate
	}
	if maxBitrate <= 0 {
		maxBitrate = 120_000_000
	}

	maxChannels := 2
	maxWidth := 0
	if req.DeviceProfile != nil {
		for _, tp := range req.DeviceProfile.TranscodingProfiles {
			if tp.Type == "Video" && tp.MaxAudioChannels != "" {
				if n, err := strconv.Atoi(tp.MaxAudioChannels); err == nil && n > maxChannels {
					maxChannels = n
				}
			}
		}
		for _, cp := range req.DeviceProfile.CodecProfiles {
			for _, cond := range cp.Conditions {
				if cp.Type == "VideoAudio" && cond.Property == "AudioChannels" {
					if n, err := strconv.Atoi(cond.Value); err == nil && n > maxChannels {
						maxChannels = n
					}
				}
				if cp.Type == "Video" && cond.Property == "Width" {
					if n, err := strconv.Atoi(cond.Value); err == nil && n > 0 {
						maxWidth = n
					}
				}
			}
		}
	}

	allowDirect := req.EnableDirectPlay == nil || *req.EnableDirectPlay
	allowVideoCopy := req.AllowVideoStreamCopy == nil || *req.AllowVideoStreamCopy
	allowAudioCopy := req.AllowAudioStreamCopy == nil || *req.AllowAudioStreamCopy

	canDirect := allowDirect && burnSub < 0 && canDirectPlay(it, videoStream, audioStream, maxBitrate, maxChannels, req.DeviceProfile)

	// Decide HLS remux vs full transcode.
	isHDR := videoStream != nil && videoStream.VideoRange == "HDR"
	videoCopy := false
	if allowVideoCopy && burnSub < 0 && videoStream != nil {
		vCodec := strings.ToLower(videoStream.Codec)
		withinBitrate := it.Bitrate <= 0 || it.Bitrate <= maxBitrate
		withinWidth := maxWidth <= 0 || videoStream.Width <= maxWidth
		if withinBitrate && withinWidth {
			if vCodec == "h264" && !isHDR {
				videoCopy = true
			} else if vCodec == "hevc" && clientAllowsHLSVideo(req.DeviceProfile, "hevc") {
				videoCopy = true
			}
		}
	}
	audioCopy := false
	if allowAudioCopy && audioStream != nil {
		aCodec := strings.ToLower(audioStream.Codec)
		if (aCodec == "aac" || aCodec == "mp3") && (audioStream.Channels <= maxChannels || audioStream.Channels <= 2) {
			audioCopy = true
		} else if (aCodec == "ac3" || aCodec == "eac3") && clientAllowsHLSAudio(req.DeviceProfile, aCodec) && audioStream.Channels <= maxChannels {
			audioCopy = true
		}
	}

	playSessionID := store.RandomToken(16)
	durSec := float64(it.RunTimeTicks) / float64(jellyfin.Ticks)
	if durSec <= 0 {
		durSec = 3600 // fallback if ffprobe could not determine duration
	}

	plan := TranscodePlan{
		PlaySessionID: playSessionID,
		ItemID:        it.ID,
		FilePath:      it.Path,
		DurationSec:   durSec,
		VideoCopy:     videoCopy,
		AudioCopy:     audioCopy,
		AudioIndex:    chosenAudio,
		BurnSubIndex:  burnSub,
		MaxBitrate:    maxBitrate,
		MaxWidth:      maxWidth,
		MaxChannels:   maxChannels,
		SourceHDR:     isHDR,
	}
	if videoStream != nil {
		plan.SourceVideo = *videoStream
	}

	if canDirect {
		e.registerDirectSession(playSessionID, it.ID)
	} else if e.ffmpegBin != "" {
		e.registerTranscode(plan)
	}

	// Build Jellyfin MediaSource with all non-nullable MediaSourceInfo / MediaStream fields.
	if streams == nil {
		streams = []jellyfin.MediaStream{}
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
		ETag:                   it.ImageTag,
		MediaStreams:           streams,
		SupportsDirectPlay:     canDirect,
		SupportsDirectStream:   canDirect,
		SupportsTranscoding:    e.ffmpegBin != "",
		SupportsProbing:        true,
		TranscodingSubProtocol: "http",
	}
	if defAudio >= 0 {
		ms.DefaultAudioStreamIndex = &defAudio
	}
	if !canDirect && e.ffmpegBin != "" {
		q := url.Values{
			"MediaSourceId": {it.ID},
			"PlaySessionId": {playSessionID},
		}
		if chosenAudio >= 0 {
			q.Set("AudioStreamIndex", strconv.Itoa(chosenAudio))
		}
		if burnSub >= 0 {
			q.Set("SubtitleStreamIndex", strconv.Itoa(burnSub))
		}
		ms.TranscodingURL = "/Videos/" + it.ID + "/hls/" + playSessionID + "/master.m3u8?" + q.Encode()
		ms.TranscodingSubProtocol = "hls"
		ms.TranscodingContainer = "ts"
	}

	// Populate DeliveryMethod & DeliveryUrl matching real Jellyfin Server:
	// - On DirectPlay (e.g. Wholphin / Android TV / MPV): embedded MKV/MP4 subtitles use
	//   DeliveryMethod="Embed" (decoded straight from the container in 0 ms, zero FFmpeg!)
	//   while external sidecar files (.srt/.ass/.vtt) use DeliveryMethod="External" with
	//   a matching extension so ExoPlayer's MIME type matches the bytes and serves in ~1 ms.
	// - On HLS transcoding (web browsers): all text tracks use External WebVTT.
	for i := range ms.MediaStreams {
		st := &ms.MediaStreams[i]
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
		if st.Type == "Subtitle" {
			if st.IsTextSubtitleStream {
				st.SupportsExternalStream = true
				if canDirect && !st.IsExternal {
					st.DeliveryMethod = "Embed"
					st.DeliveryURL = ""
				} else {
					st.DeliveryMethod = "External"
					ext := "vtt"
					if canDirect && st.IsExternal {
						switch strings.ToLower(st.Codec) {
						case "subrip", "srt":
							ext = "srt"
						case "ass":
							ext = "ass"
						case "ssa":
							ext = "ssa"
						}
					}
					st.DeliveryURL = fmt.Sprintf("/Videos/%s/%s/Subtitles/%d/0/Stream.%s", it.ID, it.ID, st.Index, ext)
				}
			} else if st.Index == burnSub {
				st.DeliveryMethod = "Encode"
			} else if canDirect && !st.IsExternal {
				st.DeliveryMethod = "Embed"
			}
		}
	}

	return &jellyfin.PlaybackInfo{
		MediaSources:  []jellyfin.MediaSource{ms},
		PlaySessionID: playSessionID,
	}, nil
}

func canDirectPlay(it *store.NativeItem, video, audio *jellyfin.MediaStream, maxBitrate int64, maxChannels int, dp *DeviceProfile) bool {
	if it.Path == "" {
		return false
	}
	if maxBitrate > 0 && it.Bitrate > 0 && it.Bitrate > maxBitrate {
		return false
	}
	cont := strings.ToLower(it.Container)
	vCodec := ""
	if video != nil {
		vCodec = strings.ToLower(video.Codec)
	}
	aCodec := ""
	if audio != nil {
		aCodec = strings.ToLower(audio.Codec)
		if audio.Channels > maxChannels && maxChannels > 0 && dp != nil {
			// Check if client explicitly supports multi-channel direct play
			if maxChannels < 6 && audio.Channels > 2 {
				return false
			}
		}
	}
	// If no DeviceProfile was sent (e.g. direct call from simple native client), allow MP4/WebM/MKV H.264/HEVC.
	if dp == nil || len(dp.DirectPlayProfiles) == 0 {
		return cont == "mp4" || cont == "m4v" || cont == "webm"
	}
	for _, p := range dp.DirectPlayProfiles {
		if p.Type != "" && !strings.EqualFold(p.Type, "Video") {
			continue
		}
		if p.Container != "" && !csvContains(p.Container, cont) {
			continue
		}
		if vCodec != "" && p.VideoCodec != "" && !csvContains(p.VideoCodec, vCodec) {
			continue
		}
		if aCodec != "" && p.AudioCodec != "" && !csvContains(p.AudioCodec, aCodec) {
			continue
		}
		return true
	}
	return false
}

func clientAllowsHLSVideo(dp *DeviceProfile, codec string) bool {
	if dp == nil {
		return false
	}
	for _, tp := range dp.TranscodingProfiles {
		if tp.Type == "Video" && csvContains(tp.VideoCodec, codec) {
			return true
		}
	}
	return false
}

func clientAllowsHLSAudio(dp *DeviceProfile, codec string) bool {
	if dp == nil {
		return false
	}
	for _, tp := range dp.TranscodingProfiles {
		if tp.Type == "Video" && csvContains(tp.AudioCodec, codec) {
			return true
		}
	}
	return false
}

func csvContains(csv, needle string) bool {
	needle = strings.ToLower(strings.TrimSpace(needle))
	for _, p := range strings.Split(csv, ",") {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == needle || (needle == "h265" && p == "hevc") || (needle == "hevc" && p == "h265") || (needle == "mkv" && p == "matroska") || (needle == "matroska" && p == "mkv") {
			return true
		}
	}
	return false
}

// ---- VOD Seekable HLS Transcode Session Manager ----

// TranscodeSession manages on-demand FFmpeg HLS segmentation for one play session.
type TranscodeSession struct {
	plan       TranscodePlan
	dir        string
	totalSegs  int
	mu         sync.Mutex
	cmd        *exec.Cmd
	cancel     context.CancelFunc
	startIdx   int
	lastAccess time.Time
	hwFailed   bool
	closed     bool
}

func (e *Engine) registerDirectSession(playSessionID, itemID string) {
	e.tcMu.Lock()
	defer e.tcMu.Unlock()
	if e.directSessions == nil {
		e.directSessions = map[string]directSession{}
	}
	now := time.Now()
	for k, v := range e.directSessions {
		if now.After(v.expires) {
			delete(e.directSessions, k)
		}
	}
	e.directSessions[playSessionID] = directSession{itemID: itemID, expires: now.Add(6 * time.Hour)}
}

// ValidDirectSession reports whether playSessionID was issued by PlaybackInfo for itemID.
// Jellyfin clients (Wholphin/ExoPlayer) fetch /Videos/{id}/stream?static=true&playSessionId=...
// without an Authorization header, relying on the 128-bit playSessionId capability token.
func (e *Engine) ValidDirectSession(playSessionID, itemID string) bool {
	if playSessionID == "" || itemID == "" {
		return false
	}
	e.tcMu.Lock()
	defer e.tcMu.Unlock()
	ds, ok := e.directSessions[playSessionID]
	if !ok || time.Now().After(ds.expires) || ds.itemID != itemID {
		return false
	}
	// Refresh sliding expiry while playback continues (long movies / paused sessions).
	ds.expires = time.Now().Add(6 * time.Hour)
	e.directSessions[playSessionID] = ds
	return true
}

func (e *Engine) registerTranscode(plan TranscodePlan) *TranscodeSession {
	dir := filepath.Join(e.transcodeDir, plan.PlaySessionID)
	_ = os.MkdirAll(dir, 0o755)
	total := int(math.Ceil(plan.DurationSec / float64(hlsSegDuration)))
	if total < 1 {
		total = 1
	}
	ts := &TranscodeSession{
		plan:       plan,
		dir:        dir,
		totalSegs:  total,
		startIdx:   -1,
		lastAccess: time.Now(),
	}
	e.tcMu.Lock()
	e.transcodes[plan.PlaySessionID] = ts
	e.tcMu.Unlock()
	return ts
}

func (e *Engine) getTranscode(playSessionID string) *TranscodeSession {
	e.tcMu.Lock()
	defer e.tcMu.Unlock()
	ts := e.transcodes[playSessionID]
	if ts != nil {
		ts.mu.Lock()
		ts.lastAccess = time.Now()
		ts.mu.Unlock()
	}
	return ts
}

// StopTranscode kills FFmpeg and deletes temporary segments for playSessionID.
func (e *Engine) StopTranscode(playSessionID string) {
	e.tcMu.Lock()
	ts := e.transcodes[playSessionID]
	delete(e.transcodes, playSessionID)
	e.tcMu.Unlock()
	if ts != nil {
		ts.Close()
	}
}

// SweepTranscodes stops idle transcode sessions (no segment requested for 15 minutes).
func (e *Engine) SweepTranscodes() {
	e.tcMu.Lock()
	var stale []*TranscodeSession
	for id, ts := range e.transcodes {
		ts.mu.Lock()
		idle := time.Since(ts.lastAccess) > 15*time.Minute
		ts.mu.Unlock()
		if idle {
			stale = append(stale, ts)
			delete(e.transcodes, id)
		}
	}
	e.tcMu.Unlock()
	for _, ts := range stale {
		ts.Close()
	}
}

// Close stops all active transcode sessions on shutdown.
func (e *Engine) Close() {
	e.tcMu.Lock()
	all := make([]*TranscodeSession, 0, len(e.transcodes))
	for id, ts := range e.transcodes {
		all = append(all, ts)
		delete(e.transcodes, id)
	}
	e.tcMu.Unlock()
	for _, ts := range all {
		ts.Close()
	}
}

func (ts *TranscodeSession) Close() {
	ts.mu.Lock()
	ts.closed = true
	ts.stopLocked()
	ts.mu.Unlock()
	_ = os.RemoveAll(ts.dir)
}

func (ts *TranscodeSession) stopLocked() {
	if ts.cancel != nil {
		ts.cancel()
		ts.cancel = nil
	}
	if ts.cmd != nil && ts.cmd.Process != nil {
		_ = ts.cmd.Process.Kill()
		_, _ = ts.cmd.Process.Wait()
		ts.cmd = nil
	}
}

func (ts *TranscodeSession) segPath(idx int) string {
	return filepath.Join(ts.dir, fmt.Sprintf("seg_%06d.ts", idx))
}

func (ts *TranscodeSession) highestReadyLocked() int {
	entries, err := os.ReadDir(ts.dir)
	if err != nil {
		return -1
	}
	best := -1
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "seg_") && strings.HasSuffix(name, ".ts") {
			n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(name, "seg_"), ".ts"))
			if err == nil && n > best {
				best = n
			}
		}
	}
	return best
}

// MasterPlaylist returns the HLS master playlist referencing main.m3u8.
func (ts *TranscodeSession) MasterPlaylist(query string) string {
	bw := ts.plan.MaxBitrate
	if bw <= 0 || bw > 25_000_000 {
		bw = 8_000_000
	}
	mainURL := "main.m3u8"
	if query != "" {
		mainURL += "?" + query
	}
	return fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-STREAM-INF:BANDWIDTH=%d\n%s\n", bw, mainURL)
}

// MainPlaylist returns a full VOD HLS media playlist so scrubbing works across the entire duration.
func (ts *TranscodeSession) MainPlaylist(query string) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	b.WriteString("#EXT-X-VERSION:3\n")
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", hlsSegDuration+1)
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	suffix := ""
	if query != "" {
		suffix = "?" + query
	}
	rem := ts.plan.DurationSec
	for i := 0; i < ts.totalSegs; i++ {
		d := float64(hlsSegDuration)
		if rem < d && rem > 0.1 {
			d = rem
		}
		rem -= d
		fmt.Fprintf(&b, "#EXTINF:%.3f,\nseg_%06d.ts%s\n", d, i, suffix)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}

// EnsureSegment ensures seg_{idx}.ts is ready on disk, starting or seeking FFmpeg as needed.
func (e *Engine) EnsureSegment(ctx context.Context, ts *TranscodeSession, idx int) (string, error) {
	if idx < 0 || idx >= ts.totalSegs {
		return "", os.ErrNotExist
	}
	target := ts.segPath(idx)
	if fi, err := os.Stat(target); err == nil && fi.Size() > 0 {
		return target, nil
	}

	ts.mu.Lock()
	if ts.closed {
		ts.mu.Unlock()
		return "", context.Canceled
	}
	ts.lastAccess = time.Now()
	needStart := false
	if ts.cmd == nil || ts.startIdx < 0 {
		needStart = true
	} else {
		head := ts.highestReadyLocked()
		if head < ts.startIdx {
			head = ts.startIdx
		}
		// User sought backward before our FFmpeg start, or jumped well ahead of current encode position.
		if idx < ts.startIdx || idx > head+5 {
			needStart = true
		}
	}
	if needStart {
		ts.stopLocked()
		if err := e.startFFmpegLocked(ts, idx, !ts.hwFailed); err != nil {
			ts.mu.Unlock()
			return "", err
		}
	}
	ts.mu.Unlock()

	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if fi, err := os.Stat(target); err == nil && fi.Size() > 0 {
			return target, nil
		}
		// Check if hardware FFmpeg died early and we should auto-fallback to software libx264!
		ts.mu.Lock()
		if ts.closed {
			ts.mu.Unlock()
			return "", context.Canceled
		}
		if ts.cmd != nil && ts.cmd.ProcessState != nil {
			if ts.cmd.ProcessState.Success() {
				// FFmpeg finished cleanly; if the target still doesn't exist, we reached EOF.
				if fi, err := os.Stat(target); err == nil && fi.Size() > 0 {
					ts.mu.Unlock()
					return target, nil
				}
				ts.mu.Unlock()
				return "", os.ErrNotExist
			}
			if !ts.hwFailed && !ts.plan.VideoCopy {
				ts.hwFailed = true
				e.log.Warn("hardware transcode failed, falling back to software libx264", "item", ts.plan.ItemID, "seg", idx)
				_ = e.startFFmpegLocked(ts, idx, false)
			} else {
				ts.mu.Unlock()
				return "", fmt.Errorf("transcode process exited before segment %d was ready", idx)
			}
		}
		ts.mu.Unlock()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(80 * time.Millisecond):
		}
	}
	return "", fmt.Errorf("timed out waiting for segment %d", idx)
}

func (e *Engine) startFFmpegLocked(ts *TranscodeSession, startIdx int, allowHW bool) error {
	p := ts.plan
	hw := e.HWStatus()
	hwMode := "none"
	if allowHW && !p.VideoCopy {
		hwMode = hw.Active
	}

	seekSec := float64(startIdx * hlsSegDuration)
	args := e.buildFFmpegArgs(p, hw, hwMode, seekSec, startIdx, ts.dir)

	pctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(pctx, e.ffmpegBin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &limitedBuffer{buf: &stderr, max: 8192}
	if err := cmd.Start(); err != nil {
		cancel()
		return err
	}
	ts.cmd = cmd
	ts.cancel = cancel
	ts.startIdx = startIdx

	// Reap the process in the background and log non-cancelled failures.
	go func(c *exec.Cmd, mode string) {
		err := c.Wait()
		if err != nil && pctx.Err() == nil {
			e.log.Debug("ffmpeg transcode exited", "item", p.ItemID, "hw", mode, "err", err, "stderr", strings.TrimSpace(stderr.String()))
		}
	}(cmd, hwMode)
	return nil
}

func (e *Engine) buildFFmpegArgs(p TranscodePlan, hw HWInfo, hwMode string, seekSec float64, startIdx int, outDir string) []string {
	args := []string{"-hide_banner", "-loglevel", "warning"}

	// Hardware device initialization before input.
	if hwMode == "vaapi" && hw.RenderDevice != "" {
		args = append(args, "-init_hw_device", "vaapi=va:"+hw.RenderDevice, "-filter_hw_device", "va")
	} else if hwMode == "qsv" && hw.RenderDevice != "" {
		args = append(args, "-init_hw_device", "vaapi=va:"+hw.RenderDevice, "-init_hw_device", "qsv=qs@va", "-filter_hw_device", "qs")
	}

	if seekSec > 0 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", seekSec))
	}
	args = append(args, "-i", p.FilePath)

	// Decide target resolution & bitrate when transcoding video.
	targetH := 0
	if !p.VideoCopy {
		switch {
		case p.MaxBitrate <= 1_500_000:
			targetH = 480
		case p.MaxBitrate <= 4_500_000:
			targetH = 720
		case p.MaxBitrate <= 12_000_000:
			targetH = 1080
		}
		if p.MaxWidth > 0 && p.SourceVideo.Width > p.MaxWidth && p.SourceVideo.Height > 0 {
			h := int(float64(p.SourceVideo.Height) * float64(p.MaxWidth) / float64(p.SourceVideo.Width))
			h = (h / 2) * 2
			if targetH == 0 || h < targetH {
				targetH = h
			}
		}
		if targetH > 0 && p.SourceVideo.Height > 0 && targetH >= p.SourceVideo.Height {
			targetH = 0
		}
	}

	// Video mapping & encoding.
	if p.VideoCopy {
		args = append(args, "-map", "0:v:0", "-c:v", "copy")
	} else {
		// Build video filter (optional subtitle burn-in, HDR tone-mapping, scaling, hwupload).
		if p.BurnSubIndex >= 0 {
			fc := fmt.Sprintf("[0:v:0][0:%d]overlay=eof_action=pass", p.BurnSubIndex)
			if p.SourceHDR && hw.HasTonemap {
				fc += ",zscale=t=linear:npl=100,format=gbrpf32le,zscale=p=bt709,tonemap=hable:desat=0,zscale=t=bt709:m=bt709:r=tv,format=yuv420p"
			}
			if targetH > 0 {
				fc += fmt.Sprintf(",scale=-2:%d", targetH)
			}
			if hwMode == "vaapi" {
				fc += ",format=nv12,hwupload"
			}
			fc += "[vout]"
			args = append(args, "-filter_complex", fc, "-map", "[vout]")
		} else {
			args = append(args, "-map", "0:v:0")
			var vf []string
			if p.SourceHDR {
				if hwMode == "vaapi" && strings.Contains(hw.Detail, "VAAPI") && hw.HasTonemap {
					// Software or VAAPI HDR -> SDR tone mapping into nv12.
					vf = append(vf, "zscale=t=linear:npl=100,format=gbrpf32le,zscale=p=bt709,tonemap=hable:desat=0,zscale=t=bt709:m=bt709:r=tv")
				} else if hw.HasTonemap {
					vf = append(vf, "zscale=t=linear:npl=100,format=gbrpf32le,zscale=p=bt709,tonemap=hable:desat=0,zscale=t=bt709:m=bt709:r=tv")
				}
			}
			if targetH > 0 {
				vf = append(vf, fmt.Sprintf("scale=-2:%d", targetH))
			}
			switch hwMode {
			case "vaapi":
				vf = append(vf, "format=nv12,hwupload")
			case "qsv":
				vf = append(vf, "format=nv12,hwupload=extra_hw_frames=64")
			default:
				vf = append(vf, "format=yuv420p")
			}
			if len(vf) > 0 {
				args = append(args, "-vf", strings.Join(vf, ","))
			}
		}

		maxRate := p.MaxBitrate
		if maxRate <= 0 || maxRate > 25_000_000 {
			maxRate = 12_000_000
		}
		bufSize := maxRate * 2
		switch hwMode {
		case "vaapi":
			args = append(args, "-c:v", "h264_vaapi", "-qp", "21", "-maxrate", strconv.FormatInt(maxRate, 10), "-bufsize", strconv.FormatInt(bufSize, 10))
		case "qsv":
			args = append(args, "-c:v", "h264_qsv", "-preset", "veryfast", "-global_quality", "21", "-maxrate", strconv.FormatInt(maxRate, 10), "-bufsize", strconv.FormatInt(bufSize, 10))
		case "nvenc":
			args = append(args, "-c:v", "h264_nvenc", "-preset", "p4", "-cq", "21", "-maxrate", strconv.FormatInt(maxRate, 10), "-bufsize", strconv.FormatInt(bufSize, 10))
		case "videotoolbox":
			args = append(args, "-c:v", "h264_videotoolbox", "-b:v", strconv.FormatInt(maxRate, 10))
		default:
			args = append(args, "-c:v", "libx264", "-preset", "veryfast", "-crf", "21", "-pix_fmt", "yuv420p", "-maxrate", strconv.FormatInt(maxRate, 10), "-bufsize", strconv.FormatInt(bufSize, 10))
		}
		args = append(args, "-g", "48", "-keyint_min", "48", "-sc_threshold", "0", "-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%d)", hlsSegDuration))
	}

	// Audio mapping & encoding.
	if p.AudioIndex >= 0 {
		args = append(args, "-map", fmt.Sprintf("0:%d?", p.AudioIndex))
	} else {
		args = append(args, "-map", "0:a:0?")
	}
	if p.AudioCopy {
		args = append(args, "-c:a", "copy")
	} else {
		ch := 2
		br := "192k"
		if p.MaxChannels >= 6 {
			ch = 6
			br = "384k"
		}
		args = append(args, "-c:a", "aac", "-ac", strconv.Itoa(ch), "-b:a", br)
	}

	// HLS VOD segment output with atomic temp_file renames!
	args = append(args,
		"-sn",
		"-avoid_negative_ts", "disabled",
		"-output_ts_offset", fmt.Sprintf("%.3f", seekSec),
		"-f", "hls",
		"-hls_time", strconv.Itoa(hlsSegDuration),
		"-hls_list_size", "0",
		"-hls_flags", "temp_file+independent_segments",
		"-start_number", strconv.Itoa(startIdx),
		"-hls_segment_filename", filepath.Join(outDir, "seg_%06d.ts"),
		filepath.Join(outDir, "live.m3u8"),
	)
	return args
}

// ServeHLS handles /Videos/{id}/hls/{playSessionID}/{file}.
func (e *Engine) ServeHLS(w http.ResponseWriter, r *http.Request, playSessionID, filename string) {
	ts := e.getTranscode(playSessionID)
	if ts == nil {
		http.NotFound(w, r)
		return
	}
	switch {
	case filename == "master.m3u8":
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(ts.MasterPlaylist(r.URL.RawQuery)))
	case filename == "main.m3u8":
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(ts.MainPlaylist(r.URL.RawQuery)))
	case strings.HasPrefix(filename, "seg_") && strings.HasSuffix(filename, ".ts"):
		idx, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(filename, "seg_"), ".ts"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		segFile, err := e.EnsureSegment(r.Context(), ts, idx)
		if err != nil {
			if r.Context().Err() == nil {
				http.Error(w, "segment unavailable: "+err.Error(), http.StatusBadGateway)
			}
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		w.Header().Set("Cache-Control", "private, max-age=3600")
		http.ServeFile(w, r, segFile)
	default:
		http.NotFound(w, r)
	}
}

func decodeStreams(raw string) []jellyfin.MediaStream {
	var out []jellyfin.MediaStream
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	return out
}

type limitedBuffer struct {
	buf *bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.buf.Len() < l.max {
		rem := l.max - l.buf.Len()
		if len(p) > rem {
			_, _ = l.buf.Write(p[:rem])
		} else {
			_, _ = l.buf.Write(p)
		}
	}
	return len(p), nil
}
