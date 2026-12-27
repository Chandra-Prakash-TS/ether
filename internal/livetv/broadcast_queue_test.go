package livetv

import (
	"context"
	"encoding/binary"
	"runtime/debug"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestBroadcastFrameQueuePreservesPCMDuringDip(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newBroadcastFrameQueue(30)
		origin := time.Now()
		done := make(chan struct{})
		repeated := 0
		longest, held := 0, 0
		go func() {
			defer close(done)
			var previous byte
			for tick := 0; tick < 300; tick++ {
				if tick == 60 {
					time.Sleep(4 * time.Second)
				}
				frame, ok := q.pop(context.Background())
				if !ok || int(binary.LittleEndian.Uint32(frame.PCM)) != tick {
					t.Errorf("audio lost or reordered at tick %d", tick)
					return
				}
				if tick > 0 && frame.Video[0] == previous {
					repeated++
					held++
				} else {
					held = 1
				}
				longest = max(longest, held)
				if tick == 100 && frame.Video[0] != 100 {
					t.Error("element cut lost its exact picture during pressure")
				}
				previous = frame.Video[0]
			}
		}()
		for tick := 0; tick < 300; tick++ {
			pcm := make([]byte, 4)
			binary.LittleEndian.PutUint32(pcm, uint32(tick))
			q.push(transcode.RawFrame{Video: []byte{byte(tick)}, PCM: pcm}, tick == 100, false)
			time.Sleep(time.Until(origin.Add(time.Duration(tick+1) * time.Second / 30)))
		}
		<-done
		if longest > 3 {
			t.Fatalf("pressure froze the picture for %d ticks", longest)
		}
		if repeated == 0 {
			t.Fatal("slow encoder did not select repeated video")
		}
		q.mu.Lock()
		defer q.mu.Unlock()
		if len(q.frames)-q.head != 0 || q.repeating {
			t.Fatal("encoder did not catch up after the dip")
		}
	})
}

// Deep backlog does not retain each incoming raw picture. Audio and the exact
// picture on an element cut survive after regular picture retention stops.
func TestBroadcastDeepDipBoundsPictures(t *testing.T) {
	q := newBroadcastFrameQueue(30)
	for tick := 0; tick < 1800; tick++ {
		pcm := make([]byte, 4)
		binary.LittleEndian.PutUint32(pcm, uint32(tick))
		q.push(transcode.RawFrame{Video: append([]byte(nil), pcm...), PCM: pcm}, tick == 400, false)
	}
	pictures := map[*byte]bool{}
	for tick := 0; tick < 1800; tick++ {
		frame, ok := q.pop(context.Background())
		if !ok || int(binary.LittleEndian.Uint32(frame.PCM)) != tick {
			t.Fatal("audio lost in deep backlog", tick)
		}
		pictures[&frame.Video[0]] = true
		if tick == 400 && binary.LittleEndian.Uint32(frame.Video) != 400 {
			t.Fatal("element cut lost in deep backlog")
		}
	}
	if len(pictures) > 90 {
		t.Fatalf("deep backlog retained %d distinct pictures", len(pictures))
	}
}

// Below-realtime picture ingestion must adapt before accumulating enough lag
// to exhaust a cold viewer's first segment. Every PCM tick and cut survives.
func TestBroadcastSlowEncoderPreservesOpeningCushion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newBroadcastFrameQueue(30)
		origin := time.Now()
		done := make(chan struct{})
		repeated := 0
		go func() {
			defer close(done)
			for tick := 0; tick < 300; tick++ {
				frame, ok := q.pop(t.Context())
				if !ok || int(binary.LittleEndian.Uint32(frame.PCM)) != tick {
					t.Errorf("audio lost at tick%d", tick)
					return
				}
				if tick == 100 && frame.Video[0] != 100 {
					t.Error("cut picture lost")
				}
				cost := 40 * time.Millisecond
				if frame.RepeatVideo {
					repeated++
					cost = time.Millisecond
				}
				time.Sleep(cost)
			}
		}()
		for tick := 0; tick < 300; tick++ {
			pcm := make([]byte, 4)
			binary.LittleEndian.PutUint32(pcm, uint32(tick))
			_, _, pending := q.push(transcode.RawFrame{Video: []byte{byte(tick)}, PCM: pcm}, tick == 100, true)
			if pending >= 15 {
				t.Fatalf("slow picture ingress exhausted opening cushion: %d ticks", pending)
			}
			time.Sleep(time.Until(origin.Add(time.Duration(tick+1) * time.Second / 30)))
		}
		<-done
		if repeated == 0 {
			t.Fatal("slow encoder never adapted")
		}
	})
}

// An encoder that is late once does not cost a picture, however far the decoders work
// ahead. One that hangs takes no other channel's room, and all together stay under
// the limit.
func TestALateEncoderHasRoomForItsPictures(t *testing.T) {
	previous := debug.SetMemoryLimit(-1)
	defer debug.SetMemoryLimit(previous)
	const mb = 1 << 20
	for _, tc := range []struct {
		name     string
		fps      int
		channels int
		limit    int64 // of all waiting pictures
		late     time.Duration
		idle     bool // the decoders have nothing ahead
		hangs    bool // the first encoder takes nothing any more
	}{
		{"one channel, 50 a second, nothing decoded ahead", 50, 1, 270 * mb, 500 * time.Millisecond, true, false},
		{"one channel, 50 a second", 50, 1, 270 * mb, 500 * time.Millisecond, false, false},
		{"one channel, 60 a second", 60, 1, 270 * mb, 500 * time.Millisecond, false, false},
		{"one channel, enough memory", 60, 1, 1024 * mb, time.Second - time.Second/60, false, false},
		{"four channels, 50 a second", 50, 4, 512 * mb, 300 * time.Millisecond, false, false},
		{"four channels, 60 a second", 60, 4, 512 * mb, 300 * time.Millisecond, false, false},
		{"four channels, one hangs", 60, 4, 512 * mb, 300 * time.Millisecond, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			debug.SetMemoryLimit(8 * tc.limit)
			f := transcode.RawFormat{Width: 1920, Height: 1080, FPSNum: tc.fps, FPSDen: 1}
			size := rawPictureBytes(f)
			over, cancel := context.WithCancel(t.Context())
			cancel()
			var ahead []*transcode.RawElastic
			var queues []*broadcastFrameQueue
			held := make([]int, tc.channels)
			for i := range tc.channels {
				share := transcode.NewRawShare(f)
				defer share.Close()
				e := share.Elastic(size, broadcastInputFree, 3*tc.fps, func() int { return held[i] })
				defer e.Close()
				q := newBroadcastFrameQueue(tc.fps)
				q.guarantee(broadcastGuaranteedPictures, size)
				defer q.close()
				ahead, queues = append(ahead, e), append(queues, q)
			}
			decode := func() {
				for i := range held {
					for !tc.idle && held[i] < 3*tc.fps && ahead[i].Acquire(over) == nil {
						held[i]++
					}
				}
			}
			decode()
			for i, n := range held {
				if !tc.idle && n < tc.fps/4 {
					t.Errorf("the decoder of channel %d may hold only %d pictures", i, n)
				}
			}
			pictures := make([]byte, int(size)+64*tc.fps)
			push := func(q *broadcastFrameQueue, n int) (repeated int) {
				for i := range n {
					decode()
					q.push(transcode.RawFrame{Video: pictures[i : i+int(size)]}, false, false)
					sum := int64(0)
					for i, q := range queues {
						sum += int64(max(0, held[i]-broadcastInputFree)+broadcastGuaranteedPictures) * size
						for _, frame := range q.frames[q.head:] {
							sum += frame.charge
						}
					}
					if sum > tc.limit {
						t.Fatalf("%d MB wait, the limit is %d", sum/mb, tc.limit/mb)
					}
				}
				for _, frame := range q.frames[q.head:] {
					if frame.frame.RepeatVideo {
						repeated++
					}
				}
				return repeated
			}
			late := queues
			if tc.hangs {
				push(queues[0], 3*tc.fps)
				late = queues[1:]
			}
			for i, q := range late {
				n := int(tc.late * time.Duration(tc.fps) / time.Second)
				if repeated := push(q, n); repeated != 0 {
					t.Errorf("channel %d repeats %d of %d pictures", i, repeated, n)
				}
			}
		})
	}
}
