package livetv

import (
	"context"
	"testing"
	"time"
)

// Where a copy meets a gap that Apple's player can't take, the encoder goes on with the
// first picture that was not handed out: nothing is missing and nothing comes twice,
// however far the copy has read and however young the channel is.
func TestTheEncoderBeginsWithThePieceTheCopyCouldNotList(t *testing.T) {
	const second = 25 // pictures
	for _, tc := range []struct {
		name  string
		keys  []int // seconds
		until int   // how much the provider has sent
		taken time.Duration
		begin int // the full picture the encoder begins with; -1 none is found
		gap   time.Duration
	}{
		{"the gap has only begun", []int{0, 2, 4, 6}, 9, 6 * time.Second, 6, 3 * time.Second},
		{"the long piece has been read", []int{0, 2, 4, 10, 12}, 13, 4 * time.Second, 4, 6 * time.Second},
		{"the gap lies ahead", []int{0, 2, 4, 6, 8, 18}, 19, 4 * time.Second, 4, 10 * time.Second},
		{"every piece keeps to the target", []int{0, 2, 4, 6, 8, 10}, 11, 6 * time.Second, 6, 2 * time.Second},
		{"the count is a little off", []int{0, 2, 4, 6}, 9, 6*time.Second - 300*time.Millisecond, 6, 3 * time.Second},
		{"the count leads nowhere", []int{0, 2, 4, 14}, 15, 9 * time.Second, -1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gen := &tsGen{cc: map[int]byte{}, gop: 1 << 30, dts: 900000}
			tap, feed := keyStartTap()
			entry := map[int]int64{}
			for f, k := 0, 0; f < tc.until*second; f++ {
				gen.frame = 1
				if k < len(tc.keys) && f == tc.keys[k]*second {
					gen.frame, k = 0, k+1
				}
				feed(gen.next())
			}
			n := 0
			for _, m := range tap.marks {
				if m.key {
					entry[tc.keys[n]], n = m.entry, n+1
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ss := &session{ctx: ctx}
			g := &inputGrant{ctx: ctx, cancel: func() {}, reserve: 12 * time.Second, tap: tap}
			s := &Service{ctx: ctx}
			s.inputRelay.bySess = map[*session]*inputGrant{ss: g}
			p := &relayProducer{s: s, startedAt: time.Now(), ingest: &hlsIngest{taken: tc.taken}}
			p.sess.Store(ss)
			tap.mu.Lock()
			copied := tap.addReaderLocked(g, entry[0])
			copied.pace.anchored, copied.pace.wall = true, time.Now().Add(-time.Hour)
			copied.off = tap.written
			tap.mu.Unlock()

			next := p.nextPiece()
			if tc.begin < 0 {
				if next != nil {
					t.Fatalf("found one at %d", next.entry)
				}
				return
			}
			if next == nil || next.entry != entry[tc.begin] {
				t.Fatalf("found %+v, want the full picture of second %d", next, tc.begin)
			}
			if d := next.gap - tc.gap; d < -100*time.Millisecond || d > 100*time.Millisecond {
				t.Fatalf("the longest gap is %s, want %s", next.gap, tc.gap)
			}
			if got, want := next.tooLong(2*time.Second), tc.gap > 2500*time.Millisecond; got != want {
				t.Errorf("too long for a target of 2 s: %t", got)
			}
			join := func() int64 {
				tap.mu.Lock()
				defer tap.mu.Unlock()
				return tap.joinLocked(g, "")
			}
			usual := join()
			next.join()
			if at := join(); at != entry[tc.begin] {
				t.Errorf("the encoder begins at %d, want %d", at, entry[tc.begin])
			}
			if copied.pace.anchored {
				t.Error("the encoder goes on with what the copy may read ahead")
			}
			if at := join(); at != usual {
				t.Errorf("whoever comes after it begins at %d, want %d", at, usual)
			}
			next.join()
			next.leave()
			if at := join(); at != usual {
				t.Errorf("an encoder that did not start left its place at %d", at)
			}
		})
	}
}
