package livetv

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/transcode"
)

// playRates notes every playout rate the provider's input is told.
type playRates struct{ told []float64 }

func (*playRates) reserveTarget() (depth, target time.Duration, ok bool) { return 0, 0, false }
func (r *playRates) setInputPlayRate(rate float64)                       { r.told = append(r.told, rate) }

// A converted channel runs at its own speed however little is in reserve. Slowed
// down, a chord lost single notes several times a second.
func TestAChannelBelowItsReserveKeepsItsSpeedAndSound(t *testing.T) {
	const target = 12 * time.Second
	for _, rate := range []struct{ num, den int }{{25, 1}, {50, 1}, {60000, 1001}} {
		t.Run(fmt.Sprintf("%d_%d", rate.num, rate.den), func(t *testing.T) {
			format := transcode.RawFormat{Width: 64, Height: 36, FPSNum: rate.num, FPSDen: rate.den, SampleRate: 48000, Channels: 2}
			at := func(tick int) int { return tick * format.SampleRate * rate.den / rate.num }
			var sent []byte
			sentFrames := 0
			pull := func() (transcode.RawFrame, bool) {
				from, to := at(sentFrames), at(sentFrames+1)
				f := blackFrame(format, to-from)
				for i := from; i < to; i++ {
					v := 0.0
					for _, hz := range []float64{65.4, 130.8, 164.8, 196, 246.9, 392} {
						v += 4000 * math.Sin(2*math.Pi*hz*float64(i)/float64(format.SampleRate))
					}
					binary.LittleEndian.PutUint16(f.PCM[(i-from)*4:], uint16(int16(v)))
					binary.LittleEndian.PutUint16(f.PCM[(i-from)*4+2:], uint16(int16(-v)))
				}
				f.SourcePTS, f.SourcePTSValid = format.FrameTime(int64(sentFrames)), true
				sent = append(sent[:0], f.PCM...)
				sentFrames++
				return f, true
			}
			pacer, in, input := newReservePacer(format), &broadcastInput{}, &playRates{}
			for tick := range 60 * rate.num / rate.den {
				depth := time.Duration(0) // a provider that sends only at real time
				switch tick / (10 * rate.num / rate.den) {
				case 2: // a burst fills the reserve, a stall drains it again
					depth = target + time.Second
				case 3:
					depth = 5 * time.Second
				}
				tempo := pacer.desiredTempo(depth, target, true)
				pacer.syncRate(input, tempo)
				out, fresh, ok := pacer.next(in, at(tick+1)-at(tick), tempo, pull)
				if !ok || !fresh || sentFrames != tick+1 || out.SourcePTS != format.FrameTime(int64(tick)) {
					t.Fatalf("picture %d: %d taken from the input, the one on air is from %s", tick, sentFrames, out.SourcePTS)
				}
				if !bytes.Equal(out.PCM, sent) {
					t.Fatalf("the sound of picture %d was changed", tick)
				}
			}
			if len(input.told) != 0 {
				t.Fatalf("the input was told to run at %v", input.told)
			}
		})
	}
}
