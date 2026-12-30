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
// 2. Audio-fingerprint intro detection (v2): extracts the first 8 minutes of mono 8 kHz audio
//    via FFmpeg, computes zero-mean normalized 10-band spectral energy frames (4 frames/sec),
//    and either:
//      a) slides an exact chapter-marked intro template from a sibling episode in the same
//         season across episodes lacking chapters (highest accuracy), or
//      b) cross-correlates episode pairs using Pearson correlation across 10 bands to find
//         the shared opening theme (15s–150s contiguous high-correlation match).
// 3. End-credits fallback: checks black-frame transitions in the last 4 minutes via FFmpeg
//    blackdetect when no chapter Outro exists.

const (
	fpSampleRate = 8000
	fpFrameRate  = 4 // 250ms per frame
	fpFrameSize  = fpSampleRate / fpFrameRate
	fpMaxSec     = 480 // analyze first 8 minutes for TV intros
	fpMinIntroS  = 15
	fpMaxIntroS  = 150
	fpNumBands   = 10
)

// Ten logarithmically spaced center frequencies (Hz) spanning bass, speech & theme music.
var fpBands = [fpNumBands]float64{120, 210, 340, 520, 780, 1150, 1650, 2250, 2950, 3600}

type audioFP struct {
	frames [][fpNumBands]float32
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
// Upgrades any legacy v1 ("audio") rows to v2 ("audio2") using chapter templates when present.
func (e *Engine) DetectSeasonIntros(ctx context.Context, eps []store.NativeItem) int {
	if e.ffmpegBin == "" || len(eps) < 2 {
		return 0
	}
	// Check if any episode needs an intro (missing or legacy v1 "audio" source).
	needIdx := map[int]bool{}
	chapterTemplates := map[int]store.NativeSegment{}
	for i, ep := range eps {
		if seg, ok := e.store.GetNativeSegment(ctx, ep.ID, "Intro"); ok {
			if seg.Source == "chapter" {
				dur := (seg.EndTicks - seg.StartTicks) / jellyfin.Ticks
				if dur >= fpMinIntroS && dur <= fpMaxIntroS && seg.EndTicks/jellyfin.Ticks <= fpMaxSec {
					chapterTemplates[i] = *seg
				}
				continue
			}
			if seg.Source == "audio2" || seg.Source == "manual" {
				continue
			}
		}
		needIdx[i] = true
	}
	if len(needIdx) == 0 {
		return 0
	}

	if len(eps) > 30 {
		eps = eps[:30]
	}

	// If chapter-marked intros exist in this season, fingerprint up to 2 template episodes
	// plus only the episodes that need detection (much faster and far more accurate!).
	fps := make([]*audioFP, len(eps))
	if len(chapterTemplates) > 0 {
		tmplIdxs := make([]int, 0, 2)
		for idx := range chapterTemplates {
			if idx >= len(eps) || eps[idx].Path == "" {
				continue
			}
			fp, err := e.extractAudioFP(ctx, eps[idx].Path)
			if err == nil && len(fp.frames) >= fpMinIntroS*fpFrameRate {
				fps[idx] = fp
				tmplIdxs = append(tmplIdxs, idx)
				if len(tmplIdxs) >= 2 {
					break
				}
			}
		}
		if len(tmplIdxs) > 0 {
			detected := 0
			for i, ep := range eps {
				if ctx.Err() != nil {
					break
				}
				if !needIdx[i] || ep.Path == "" {
					continue
				}
				fp, err := e.extractAudioFP(ctx, ep.Path)
				if err != nil || len(fp.frames) < fpMinIntroS*fpFrameRate {
					continue
				}
				bestStart, bestEnd, bestScore := 0, 0, 0.0
				for _, tidx := range tmplIdxs {
					seg := chapterTemplates[tidx]
					tStart := int(seg.StartTicks * fpFrameRate / jellyfin.Ticks)
					tEnd := int(seg.EndTicks * fpFrameRate / jellyfin.Ticks)
					if tStart < 0 || tEnd > len(fps[tidx].frames) || tEnd-tStart < fpMinIntroS*fpFrameRate {
						continue
					}
					st, en, sc := matchIntroTemplate(fp, fps[tidx].frames[tStart:tEnd])
					if sc > bestScore {
						bestStart, bestEnd, bestScore = st, en, sc
					}
				}
				if bestEnd > bestStart && bestScore >= 0.45 {
					startTicks := int64(bestStart) * jellyfin.Ticks / fpFrameRate
					endTicks := int64(bestEnd) * jellyfin.Ticks / fpFrameRate
					if err := e.store.SaveNativeSegment(ctx, store.NativeSegment{
						ItemID:     ep.ID,
						Type:       "Intro",
						StartTicks: startTicks,
						EndTicks:   endTicks,
						Source:     "audio2",
					}); err == nil {
						detected++
					}
				} else if seg, ok := e.store.GetNativeSegment(ctx, ep.ID, "Intro"); ok && seg.Source == "audio" {
					e.store.DeleteNativeSegment(ctx, ep.ID, "Intro")
				}
			}
			return detected
		}
	}

	// No chapter templates in this season: extract fingerprints and run zero-mean pair matching.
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
		if !needIdx[i] || fps[i] == nil {
			continue
		}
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
		if bestEnd > bestStart && bestScore >= 0.62 {
			startTicks := int64(bestStart) * jellyfin.Ticks / fpFrameRate
			endTicks := int64(bestEnd) * jellyfin.Ticks / fpFrameRate
			if err := e.store.SaveNativeSegment(ctx, store.NativeSegment{
				ItemID:     ep.ID,
				Type:       "Intro",
				StartTicks: startTicks,
				EndTicks:   endTicks,
				Source:     "audio2",
			}); err == nil {
				detected++
			}
		} else if seg, ok := e.store.GetNativeSegment(ctx, ep.ID, "Intro"); ok && seg.Source == "audio" {
			// Clear stale v1 false positive when v2 finds no true theme match.
			e.store.DeleteNativeSegment(ctx, ep.ID, "Intro")
		}
	}
	return detected
}

func (e *Engine) extractAudioFP(ctx context.Context, path string) (*audioFP, error) {
	tctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(tctx, e.ffmpegBin,
		"-hide_banner", "-loglevel", "error",
		"-threads", "2",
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

// ComputeAudioFP turns raw 8 kHz mono s16le PCM bytes into zero-mean unit-normalized
// 10-band spectral frames so dot products equal true Pearson correlation (random audio ~0.0).
func ComputeAudioFP(pcm []byte) *audioFP {
	nSamples := len(pcm) / 2
	nFrames := nSamples / fpFrameSize
	if nFrames <= 0 {
		return &audioFP{}
	}
	var coeffs [fpNumBands]float64
	for b, freq := range fpBands {
		w := 2 * math.Pi * freq / float64(fpSampleRate)
		coeffs[b] = 2 * math.Cos(w)
	}

	frames := make([][fpNumBands]float32, nFrames)
	samples := make([]float64, fpFrameSize)
	for f := 0; f < nFrames; f++ {
		off := f * fpFrameSize * 2
		var energy float64
		for s := 0; s < fpFrameSize; s++ {
			v := float64(int16(binary.LittleEndian.Uint16(pcm[off+s*2:off+s*2+2]))) / 32768.0
			samples[s] = v
			energy += v * v
		}
		// Leave near-silent frames as zero vector so silence never correlates with silence.
		if energy/float64(fpFrameSize) < 1e-6 {
			continue
		}
		var vec [fpNumBands]float64
		var mean float64
		for b := 0; b < fpNumBands; b++ {
			c := coeffs[b]
			var s1, s2 float64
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
			mean += lv
		}
		mean /= float64(fpNumBands)
		var normSq float64
		for b := 0; b < fpNumBands; b++ {
			vec[b] -= mean
			normSq += vec[b] * vec[b]
		}
		if normSq > 1e-6 {
			inv := 1.0 / math.Sqrt(normSq)
			for b := 0; b < fpNumBands; b++ {
				frames[f][b] = float32(vec[b] * inv)
			}
		}
	}
	return &audioFP{frames: frames}
}

// matchIntroTemplate slides a known chapter-marked intro fingerprint across target to locate
// the exact opening theme even when the target episode has a different audio mix or no chapters.
func matchIntroTemplate(target *audioFP, tmpl [][fpNumBands]float32) (start, end int, score float64) {
	nt, ntpl := len(target.frames), len(tmpl)
	if nt < ntpl || ntpl < fpMinIntroS*fpFrameRate {
		return 0, 0, 0
	}
	bestPos := -1
	bestAvg := 0.0
	for pos := 0; pos <= nt-ntpl; pos++ {
		sum := 0.0
		active := 0
		for k := 0; k < ntpl; k++ {
			sim := dotBands(target.frames[pos+k], tmpl[k])
			if sim != 0 {
				active++
			}
			sum += sim
		}
		if active < ntpl/3 {
			continue
		}
		avg := sum / float64(ntpl)
		if avg > bestAvg {
			bestAvg = avg
			bestPos = pos
		}
	}
	if bestPos < 0 {
		return 0, 0, 0
	}
	return bestPos, bestPos + ntpl, bestAvg
}

// matchIntroSpan finds the longest contiguous high-correlation matching diagonal between two episode fingerprints.
func matchIntroSpan(a, b *audioFP) (startA, endA int, meanSim float64) {
	na, nb := len(a.frames), len(b.frames)
	minLen := fpMinIntroS * fpFrameRate
	maxLen := fpMaxIntroS * fpFrameRate
	if na < minLen || nb < minLen {
		return 0, 0, 0
	}
	maxLag := 240 * fpFrameRate

	bestRank := 0.0
	bestAvg := 0.0
	bestStart, bestEnd := 0, 0

	consider := func(startK, endK int, sum float64, i0 int) {
		span := endK - startK
		if span < minLen || span > maxLen {
			return
		}
		avg := sum / float64(span)
		if avg < 0.62 {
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

		runStart := -1
		lastGood := -1
		goodSum := 0.0
		pendingSum := 0.0
		lowCount := 0
		for k := 0; k < diagLen; k++ {
			sim := dotBands(a.frames[i0+k], b.frames[j0+k])
			if sim >= 0.58 {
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
				// Allow up to 2s of brief mismatch (e.g. announcer/silence) inside a theme song.
				if lowCount > 8 {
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

func dotBands(a, b [fpNumBands]float32) float64 {
	var s float64
	for i := 0; i < fpNumBands; i++ {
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
		"-threads", "2",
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
