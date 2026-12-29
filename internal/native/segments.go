package native

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/abjelosevic88/pocket-homelab-watch/internal/jellyfin"
	"github.com/abjelosevic88/pocket-homelab-watch/internal/store"
)

// ---- Automatic Intro & Credits Detection ----
//
// 1. Chapters: MKV chapters named Intro / Opening / Recap / Credits / Outro are saved immediately.
// 2. Audio-fingerprint intro detection: for TV seasons with >= 2 episodes, extracts the first
//    8 minutes of mono 8 kHz audio via FFmpeg, computes compact 6-band spectral energy frames
//    (4 frames/sec), and cross-correlates episode pairs to find the shared opening theme
//    (15s–150s contiguous high-similarity match).
// 3. End-credits fallback: checks black-frame transitions in the last 4 minutes via FFmpeg
//    blackdetect when no chapter Outro exists.

const (
	fpSampleRate = 8000
	fpFrameRate  = 4 // 250ms per frame
	fpFrameSize  = fpSampleRate / fpFrameRate
	fpMaxSec     = 480 // analyze first 8 minutes for TV intros
	fpMinIntroS  = 15
	fpMaxIntroS  = 150
)

// Six logarithmically spaced center frequencies (Hz) spanning speech & theme music fundamentals.
var fpBands = [6]float64{180, 340, 620, 1100, 1950, 3200}

type audioFP struct {
	frames [][6]float32
}

// SaveChapterSegments extracts Intro/Recap/Outro segments from an item's chapters and stores them.
func (e *Engine) SaveChapterSegments(ctx context.Context, it *store.NativeItem) {
	if it == nil || it.ChaptersJSON == "" || it.ChaptersJSON == "[]" {
		return
	}
	var chs []jellyfin.Chapter
	if json.Unmarshal([]byte(it.ChaptersJSON), &chs) != nil || len(chs) == 0 {
		return
	}
	for i, ch := range chs {
		low := strings.ToLower(strings.TrimSpace(ch.Name))
		var typ string
		switch {
		case low == "intro" || low == "opening" || low == "opening credits" || low == "opening theme" || low == "theme" || low == "op":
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
			_ = e.store.SaveNativeSegment(ctx, store.NativeSegment{
				ItemID:     it.ID,
				Type:       typ,
				StartTicks: ch.StartPositionTicks,
				EndTicks:   end,
				Source:     "chapter",
			})
		}
	}
}

// DetectSeasonIntros fingerprints episodes in one season and persists shared intro spans.
func (e *Engine) DetectSeasonIntros(ctx context.Context, eps []store.NativeItem) int {
	if e.ffmpegBin == "" || len(eps) < 2 {
		return 0
	}
	// Skip season if every episode already has an Intro segment.
	needAny := false
	for _, ep := range eps {
		if !e.store.HasNativeSegment(ctx, ep.ID, "Intro") {
			needAny = true
			break
		}
	}
	if !needAny {
		return 0
	}

	// Extract fingerprints for all episodes in this season (up to 30 episodes per season).
	if len(eps) > 30 {
		eps = eps[:30]
	}
	fps := make([]*audioFP, len(eps))
	for i, ep := range eps {
		if ctx.Err() != nil {
			return 0
		}
		if ep.Path == "" {
			continue
		}
		fp, err := e.extractAudioFP(ctx, ep.Path)
		if err == nil && len(fp.frames) >= fpMinIntroS*fpFrameRate {
			fps[i] = fp
		}
	}

	detected := 0
	for i, ep := range eps {
		if ctx.Err() != nil {
			break
		}
		if fps[i] == nil || e.store.HasNativeSegment(ctx, ep.ID, "Intro") {
			continue
		}
		// Compare against up to 2 sibling episodes in the season (prefer neighbors).
		var peers []int
		if i+1 < len(eps) && fps[i+1] != nil {
			peers = append(peers, i+1)
		}
		if i-1 >= 0 && fps[i-1] != nil {
			peers = append(peers, i-1)
		}
		if len(peers) < 2 && i+2 < len(eps) && fps[i+2] != nil {
			peers = append(peers, i+2)
		}
		if len(peers) == 0 {
			for j := range eps {
				if j != i && fps[j] != nil {
					peers = append(peers, j)
					if len(peers) == 2 {
						break
					}
				}
			}
		}
		if len(peers) == 0 {
			continue
		}
		bestStart, bestEnd, bestScore := 0, 0, 0.0
		for _, p := range peers {
			st, en, sc := matchIntroSpan(fps[i], fps[p])
			if sc > bestScore {
				bestStart, bestEnd, bestScore = st, en, sc
			}
		}
		if bestEnd > bestStart && bestScore >= 0.80 {
			startTicks := int64(bestStart) * jellyfin.Ticks / fpFrameRate
			endTicks := int64(bestEnd) * jellyfin.Ticks / fpFrameRate
			if err := e.store.SaveNativeSegment(ctx, store.NativeSegment{
				ItemID:     ep.ID,
				Type:       "Intro",
				StartTicks: startTicks,
				EndTicks:   endTicks,
				Source:     "audio",
			}); err == nil {
				detected++
			}
		}
	}
	return detected
}

func (e *Engine) extractAudioFP(ctx context.Context, path string) (*audioFP, error) {
	tctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(tctx, e.ffmpegBin,
		"-hide_banner", "-loglevel", "error",
		"-t", strconv.Itoa(fpMaxSec),
		"-i", path,
		"-vn", "-sn", "-dn",
		"-ac", "1",
		"-ar", strconv.Itoa(fpSampleRate),
		"-f", "s16le",
		"pipe:1",
	)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return ComputeAudioFP(buf.Bytes()), nil
}

// ComputeAudioFP turns raw 8 kHz mono s16le PCM bytes into normalized 6-band spectral frames.
func ComputeAudioFP(pcm []byte) *audioFP {
	nSamples := len(pcm) / 2
	nFrames := nSamples / fpFrameSize
	if nFrames <= 0 {
		return &audioFP{}
	}
	// Precompute Goertzel coefficients for our 6 bands.
	var coeffs [6]float64
	for b, freq := range fpBands {
		w := 2 * math.Pi * freq / float64(fpSampleRate)
		coeffs[b] = 2 * math.Cos(w)
	}

	frames := make([][6]float32, nFrames)
	samples := make([]float64, fpFrameSize)
	for f := 0; f < nFrames; f++ {
		off := f * fpFrameSize * 2
		for s := 0; s < fpFrameSize; s++ {
			v := int16(binary.LittleEndian.Uint16(pcm[off+s*2 : off+s*2+2]))
			samples[s] = float64(v) / 32768.0
		}
		var vec [6]float64
		var normSq float64
		for b := 0; b < 6; b++ {
			c := coeffs[b]
			var s1, s2 float64
			// Subsample every 2nd sample for speed (still 4 kHz Nyquist, covers up to 3.2 kHz cleanly? No, keep all samples for 3.2 kHz!).
			for s := 0; s < fpFrameSize; s++ {
				s0 := samples[s] + c*s1 - s2
				s2 = s1
				s1 = s0
			}
			power := s1*s1 + s2*s2 - c*s1*s2
			if power < 0 {
				power = 0
			}
			lv := math.Log1p(math.Sqrt(power))
			vec[b] = lv
			normSq += lv * lv
		}
		if normSq > 1e-6 {
			inv := 1.0 / math.Sqrt(normSq)
			for b := 0; b < 6; b++ {
				frames[f][b] = float32(vec[b] * inv)
			}
		}
	}
	return &audioFP{frames: frames}
}

// matchIntroSpan finds the longest contiguous high-similarity matching diagonal between two episode fingerprints.
func matchIntroSpan(a, b *audioFP) (startA, endA int, meanSim float64) {
	na, nb := len(a.frames), len(b.frames)
	minLen := fpMinIntroS * fpFrameRate
	maxLen := fpMaxIntroS * fpFrameRate
	if na < minLen || nb < minLen {
		return 0, 0, 0
	}
	maxLag := 240 * fpFrameRate // intro can appear up to 4 minutes earlier/later (e.g. cold open)

	bestRank := 0.0
	bestAvg := 0.0
	bestStart, bestEnd := 0, 0

	consider := func(startK, endK int, sum float64, i0 int) {
		span := endK - startK
		if span < minLen || span > maxLen {
			return
		}
		avg := sum / float64(span)
		if avg < 0.84 {
			return
		}
		rank := avg * float64(span)
		if rank > bestRank {
			bestRank = rank
			bestAvg = avg
			bestStart = i0 + startK
			bestEnd = i0 + endK
		}
	}

	for lag := -maxLag; lag <= maxLag; lag++ {
		i0 := 0
		if lag < 0 {
			i0 = -lag
		}
		j0 := i0 + lag
		diagLen := min(na-i0, nb-j0)
		if diagLen < minLen {
			continue
		}

		// Scan contiguous matching spans along this diagonal.
		runStart := -1
		lastGood := -1
		goodSum := 0.0
		pendingSum := 0.0
		lowCount := 0
		for k := 0; k < diagLen; k++ {
			sim := dot6(a.frames[i0+k], b.frames[j0+k])
			if sim >= 0.84 {
				if runStart < 0 {
					runStart = k
					goodSum = 0
					pendingSum = 0
					lowCount = 0
				} else if lowCount > 0 {
					goodSum += pendingSum
					pendingSum = 0
					lowCount = 0
				}
				goodSum += sim
				lastGood = k
			} else if runStart >= 0 {
				lowCount++
				pendingSum += sim
				// Allow up to 1.5s of brief mismatch inside a long match.
				if lowCount > 6 {
					consider(runStart, lastGood+1, goodSum, i0)
					runStart = -1
					lastGood = -1
					goodSum = 0
					pendingSum = 0
					lowCount = 0
				}
			}
		}
		if runStart >= 0 && lastGood >= runStart {
			consider(runStart, lastGood+1, goodSum, i0)
		}
	}
	return bestStart, bestEnd, bestAvg
}

func dot6(a, b [6]float32) float64 {
	var s float64
	for i := 0; i < 6; i++ {
		s += float64(a[i]) * float64(b[i])
	}
	return s
}

var reBlackStart = regexp.MustCompile(`black_start:([0-9.]+)\s+black_end:([0-9.]+)`)

// DetectCreditsBlack checks the last 4 minutes of an episode for a clean fade-to-black credits transition.
func (e *Engine) DetectCreditsBlack(ctx context.Context, it store.NativeItem) bool {
	if e.ffmpegBin == "" || it.Path == "" || it.RunTimeTicks < 10*60*jellyfin.Ticks {
		return false
	}
	if e.store.HasNativeSegment(ctx, it.ID, "Outro") {
		return false
	}
	durSec := float64(it.RunTimeTicks) / float64(jellyfin.Ticks)
	windowSec := 240.0
	if durSec < 1200 {
		windowSec = 150.0
	}
	seekStart := durSec - windowSec
	if seekStart < durSec*0.65 {
		return false
	}
	tctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(tctx, e.ffmpegBin,
		"-hide_banner", "-loglevel", "info",
		"-skip_frame", "nokey",
		"-ss", strconv.FormatFloat(seekStart, 'f', 1, 64),
		"-i", it.Path,
		"-an", "-sn", "-dn",
		"-vf", "blackdetect=d=0.4:pix_th=0.10",
		"-f", "null", "-",
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	_ = cmd.Run()

	matches := reBlackStart.FindAllStringSubmatch(stderr.String(), -1)
	if len(matches) == 0 {
		return false
	}
	// Take the earliest clean black transition that leaves at least 20s of credits remaining.
	var starts []float64
	for _, m := range matches {
		if st, err := strconv.ParseFloat(m[1], 64); err == nil {
			abs := seekStart + st
			if abs < durSec-20 && abs > durSec-windowSec+5 {
				starts = append(starts, abs)
			}
		}
	}
	if len(starts) == 0 {
		return false
	}
	sort.Float64s(starts)
	outroStart := starts[0]
	return e.store.SaveNativeSegment(ctx, store.NativeSegment{
		ItemID:     it.ID,
		Type:       "Outro",
		StartTicks: int64(outroStart * float64(jellyfin.Ticks)),
		EndTicks:   it.RunTimeTicks,
		Source:     "black",
	}) == nil
}
