package livetv

import (
	"context"
	"io"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// dryStream sends what frame returns, one after the other, 40 ms apart.
type dryStream struct {
	frame func(i int) []byte
	i     int
	rest  []byte
}

func (d *dryStream) Read(b []byte) (int, error) {
	for len(d.rest) == 0 {
		time.Sleep(40 * time.Millisecond)
		if d.rest = d.frame(d.i); d.rest == nil {
			return 0, io.EOF
		}
		d.i++
	}
	n := copy(b, d.rest)
	d.rest = d.rest[n:]
	return n, nil
}

func (g *tsGen) sound(size int) (out []byte) {
	out = g.pkt(0x101, true, nil, append(pesHeader(0xc0, g.dts, g.dts), 0xff, 0xf1))
	for range size {
		out = append(out, g.pkt(0x101, false, nil, make([]byte, 184))...)
	}
	g.dts += 3600
	return out
}

func (g *tsGen) stuffing() (out []byte) {
	for range 40 {
		out = append(out, g.pkt(0x1fff, false, nil, make([]byte, 184))...)
	}
	return out
}

func without(b []byte, id int) (out []byte) {
	for ; len(b) > 0; b = b[tsPacket:] {
		if pid(b) != id {
			out = append(out, b[:tsPacket]...)
		}
	}
	return out
}

// The provider's bytes go on, but not as usual. What is sound or picture reaches
// the reader within a second, whatever is missing beside it; and only where
// neither comes has the provider stalled.
func TestAChannelWithoutPicturesKeepsItsSound(t *testing.T) {
	noise := make([]byte, 40*tsPacket)
	for _, tc := range []struct {
		name    string
		after   func(g *tsGen, i int) []byte // after four seconds as usual
		dry     bool                         // nothing more to store
		stalled bool
	}{
		{name: "as usual", after: func(g *tsGen, _ int) []byte { return g.next() }},
		{name: "the picture stops on a thin channel", after: func(g *tsGen, _ int) []byte { return g.sound(1) }},
		{name: "the picture stops on a thick channel", after: func(g *tsGen, _ int) []byte { return append(g.sound(200), g.stuffing()...) }},
		{name: "a picture every ten seconds", after: func(g *tsGen, i int) []byte {
			if i%250 == 0 {
				return g.next()
			}
			return g.sound(1)
		}},
		{name: "the program names a picture that never comes", after: func(g *tsGen, i int) []byte {
			old := g.next()
			g.videoPID = 0x120
			psi := g.psi()
			g.videoPID = 0
			return append(psi, without(without(old, 0), 0x1000)...)
		}},
		{name: "only stuffing", after: func(g *tsGen, _ int) []byte { return g.stuffing() }, stalled: true},
		{name: "no packets to be found", after: func(*tsGen, int) []byte { return noise }, dry: true, stalled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				g := &tsGen{cc: map[int]byte{}, dts: 90000, gop: 25}
				tap := &upstreamTap{ctx: ctx, cancel: cancel, ts: newTSSplicer(), lastData: time.Now()}
				tap.cond = sync.NewCond(&tap.mu)
				tap.allocRingLocked(tapRing)
				const usual, all = 100, 850 // frames: 4 s and 30 s more
				done := make(chan error, 1)
				go func() {
					done <- tap.fillTS(&dryStream{frame: func(i int) []byte {
						switch {
						case i < usual:
							return g.next()
						case i < all:
							return tc.after(g, i-usual)
						}
						return nil
					}})
				}()
				time.Sleep(usual * 40 * time.Millisecond)
				synctest.Wait()
				var waits, longest time.Duration
				written, stalled := int64(0), false
				for range (all - usual) * 40 / 200 {
					time.Sleep(200 * time.Millisecond)
					synctest.Wait()
					tap.mu.Lock()
					if waits += 200 * time.Millisecond; tap.written != written {
						written, waits = tap.written, 0
					}
					longest = max(longest, waits)
					d := tap.stallDecisionLocked(time.Now())
					stalled = stalled || d.silence >= d.threshold
					tap.mu.Unlock()
				}
				if dry := longest > time.Second; dry != tc.dry {
					t.Errorf("the reader waited %v for something new", longest)
				}
				if stalled != tc.stalled {
					t.Errorf("stalled: %v, want %v", stalled, tc.stalled)
				}
				if err := <-done; err != io.EOF {
					t.Fatal(err)
				}
			})
		})
	}
}

// A picture that a dying connection cuts short never reaches the reader, not
// even if the provider pauses in the middle of it.
func TestAPauseInsideAPictureLeavesItWhole(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	g := &tsGen{cc: map[int]byte{}, dts: 90000, gop: 25}
	s := newTSSplicer()
	feed := func(b []byte, after time.Duration) []byte {
		now = now.Add(after)
		s.arrive(now)
		out, _ := s.feed(b, nil, 0)
		return out
	}
	for range 25 {
		feed(g.next(), 40*time.Millisecond)
	}
	frame := without(g.next(), 0x101)
	frame = frame[len(frame)-2*tsPacket:] // the picture's two packets
	if out := scanOut(t, feed(frame[:tsPacket], 40*time.Millisecond)); len(out) == 0 || out[len(out)-1].pusi && out[len(out)-1].pid == 0x100 {
		t.Fatalf("the picture before is not there, or the new one is there too early: %+v", out)
	}
	if out := feed(frame[tsPacket:], 8*time.Second); len(out) != 0 {
		t.Fatalf("%d packets of a picture that isn't known to be whole", len(out)/tsPacket)
	}
	s.reconnect(false)
	if len(s.held) != 0 {
		t.Fatal("the torn picture is kept for the next connection")
	}
}
