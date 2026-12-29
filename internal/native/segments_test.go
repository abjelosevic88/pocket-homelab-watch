package native

import (
	"encoding/binary"
	"math"
	"testing"
)

func TestMatchIntroSpan(t *testing.T) {
	makeTone := func(durSec, themeStart int) []byte {
		sr := fpSampleRate
		buf := make([]byte, durSec*sr*2)
		for i := 0; i < durSec*sr; i++ {
			sec := float64(i) / float64(sr)
			var sample float64
			if sec >= float64(themeStart) && sec < float64(themeStart+22) {
				lt := sec - float64(themeStart)
				freq := 220.0 + float64(int(lt/2)%5)*260.0
				sample = 0.45*math.Sin(2*math.Pi*freq*lt) + 0.35*math.Sin(2*math.Pi*(freq*1.6)*lt)
			} else {
				base := 180.0
				if themeStart > 10 {
					base = 2800.0
				}
				sample = 0.35 * math.Sin(2*math.Pi*base*sec)
			}
			v := int16(sample * 28000)
			binary.LittleEndian.PutUint16(buf[i*2:i*2+2], uint16(v))
		}
		return buf
	}
	fpA := ComputeAudioFP(makeTone(50, 6))
	fpB := ComputeAudioFP(makeTone(50, 14))
	startA, endA, score := matchIntroSpan(fpA, fpB)
	startSec := float64(startA) / float64(fpFrameRate)
	endSec := float64(endA) / float64(fpFrameRate)
	if score < 0.85 || startSec < 4 || startSec > 8 || endSec < 26 || endSec > 30 {
		t.Fatalf("expected intro ~6s..28s with score>=0.85, got %.1fs..%.1fs (score=%.3f)", startSec, endSec, score)
	}
}
