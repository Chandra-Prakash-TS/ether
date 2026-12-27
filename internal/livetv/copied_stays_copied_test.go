package livetv

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// scriptedCopy lists each cut of a copy once its last picture has arrived: the
// lengths are those of the cuts, in seconds, and nothing comes after the last.
type scriptedCopy struct {
	core.HLSSession
	mu    sync.Mutex
	start time.Time
	cuts  []float64
	ext   string
}

func (c *scriptedCopy) Close() error { return nil }
func (c *scriptedCopy) ServeSegment(w http.ResponseWriter, _ *http.Request, n int) {
	fmt.Fprintf(w, "cut-%d", n)
}
func (c *scriptedCopy) ServePlaylist(w http.ResponseWriter, _ *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n")
	if c.ext == "m4s" {
		fmt.Fprint(w, "#EXT-X-MAP:URI=\"init.mp4\"\n")
	}
	var end time.Duration
	for i, d := range c.cuts {
		// The first three come at once, from the input's backlog.
		if i >= 3 {
			end += time.Duration(d * float64(time.Second))
		}
		if time.Since(c.start) >= end {
			fmt.Fprintf(w, "#EXTINF:%.3f,\n%05d.%s\n", d, i, c.ext)
		}
	}
}

// brokenEncoder starts producers that never bring a picture.
type brokenEncoder struct{ decisionTranscoder }

func (*brokenEncoder) StartHLS(context.Context, core.HLSRequest) (core.HLSSession, error) {
	return &scriptedCopy{ext: "ts"}, nil
}

// Once a copied channel has shown its first picture it stays copied while the
// provider sends. A change of the picture's format under a running player stood
// still for four seconds on a tablet, and for good on a TV box.
func TestARunningCopyStaysCopied(t *testing.T) {
	steady := []float64{2, 2, 2, 2, 2}
	with := func(cuts ...float64) []float64 { return append(append([]float64(nil), steady...), cuts...) }
	for _, tc := range []struct {
		name      string
		container string
		cuts      []float64
		silent    bool // the provider has stopped sending
		copyFirst bool
		restarts  bool // Ether's own producer, once it has brought nothing for producerHangs
		aired     int
		cards     int // how often the reconnect screen came
	}{
		{name: "TS, a cut after 3.9 s", cuts: with(3.9, 2, 2), aired: 8},
		{name: "MP4, a cut of 2.56 s", container: transcode.ContainerFMP4, cuts: with(2.56, 2, 2), aired: 8},
		{name: "MP4, a cut of 4 s", container: transcode.ContainerFMP4, cuts: with(4, 2, 2), aired: 8},
		{name: "a gap of 5 s between keyframes, three times", cuts: with(5, 2, 5, 2, 5, 2), aired: 11},
		{name: "a keyframe every 10 s", cuts: with(10, 10, 10, 2), aired: 9, cards: 1},
		{name: "a keyframe every 10.4 s", cuts: with(10.4, 10.4, 10.4, 2), aired: 9, cards: 1},
		{name: "a keyframe every 12 s", cuts: with(12, 12, 12, 2), aired: 9, cards: 1},
		{name: "no keyframe any more", cuts: steady, restarts: true, aired: 5},
		{name: "no keyframe any more, Copy first", cuts: steady, copyFirst: true, aired: 5},
		{name: "the provider is silent", cuts: steady, silent: true, aired: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				s := &Service{ctx: ctx, o: Options{Logger: slog.New(slog.DiscardHandler), Now: time.Now}}
				s.setTranscoder(&brokenEncoder{})
				ss := &session{ctx: ctx, ready: true, copyFirst: tc.copyFirst, info: SessionInfo{ID: "copied", Channel: Channel{ID: directChannelPrefix + "1", Kind: "iptv"}}}
				h := UpstreamHealth{Kind: "ts", Connected: true, LiveSocket: true}
				g := &inputGrant{ctx: ctx, cancel: func() {}}
				g.snap.Store(&healthSnap{h: h})
				s.inputRelay.health.Store(ss, g)
				g.resources = map[string]*relayResource{"0": {name: "input.ts"}}
				s.inputRelay.bySess = map[*session]*inputGrant{ss: g}
				info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}
				dec := core.Decision{Container: transcode.ContainerMPEGTS, VideoCopy: true, AudioCopy: true}
				relay := &scriptedCopy{start: time.Now(), cuts: tc.cuts, ext: "ts"}
				if tc.container != "" {
					dec.Container, relay.ext = tc.container, "m4s"
				}
				p := s.newRelayProducer(ss, info, ss.caps, dec, 2*time.Second)
				p.tl.slates = func(slateProfile) *slateClip {
					return &slateClip{ext: "ts", dur: 2 * time.Second, data: slateTS(0)}
				}
				if err := p.adopt("copied", relay, func() {}, info, dec, 2*time.Second, true); err != nil {
					t.Fatal(err)
				}
				lease := s.runRelay(ss, p)
				defer lease.release()

				var last time.Duration
				for _, d := range tc.cuts[3:] {
					last += time.Duration(d * float64(time.Second))
				}
				time.Sleep(last + 300*time.Millisecond)
				if tc.silent {
					h.Connected, h.LiveSocket, h.Stalled, h.DataAge = false, false, true, 3*time.Second
					g.snap.Store(&healthSnap{h: h})
				}
				state := func() (escalated, askedSteady bool) {
					p.mu.Lock()
					defer p.mu.Unlock()
					return p.escalated, p.steadyBusy || p.steady != nil || !p.steadyRetryAt.IsZero()
				}
				if escalated, _ := state(); escalated {
					t.Fatal("a running copy was converted")
				}
				p.tl.mu.Lock()
				aired := len(p.tl.pending)
				for _, seg := range slices.Concat(p.tl.history, p.tl.window) {
					if !seg.slate {
						aired++
					}
				}
				target, cards := p.tl.target, p.tl.slateRuns
				p.tl.mu.Unlock()
				if cards != tc.cards {
					t.Errorf("the reconnect screen came %d times, want %d", cards, tc.cards)
				}
				if aired != tc.aired || target != 2*time.Second {
					t.Errorf("%d cuts aired at a target of %s, want %d at 2s", aired, target, tc.aired)
				}
				producer := func() int {
					p.mu.Lock()
					defer p.mu.Unlock()
					return p.gen
				}
				if tc.restarts {
					time.Sleep(producerHangs - time.Second)
					if producer() != 0 {
						t.Fatalf("another producer before %s without a cut", producerHangs)
					}
					time.Sleep(1200 * time.Millisecond)
					if escalated, _ := state(); escalated || producer() != 1 {
						t.Errorf("%d producers started, converted %t, want the copy started anew", producer(), escalated)
					}
				}
				if tc.restarts || tc.silent || tc.copyFirst {
					// The channel stays for silentChannelEnd, and its producer is
					// started anew at most once in producerHangs.
					time.Sleep(time.Until(relay.start.Add(last + silentChannelEnd - time.Second)))
					if p.tl.relayFailure() != nil {
						t.Error("the channel ended early")
					}
					if n := producer(); n > int(silentChannelEnd/producerHangs) {
						t.Errorf("%d producers in %s", n, silentChannelEnd)
					}
					if escalated, _ := state(); escalated != tc.restarts {
						t.Errorf("converted %t", escalated)
					}
					time.Sleep(5 * time.Second)
					if p.tl.relayFailure() == nil {
						t.Errorf("the channel goes on without a picture after %s", silentChannelEnd)
					}
				}
				if _, asked := state(); asked && !tc.restarts {
					t.Error("asked for another encoder")
				}
			})
		})
	}
}

// decoderAt is a transcoder whose decode check runs path.
type decoderAt struct {
	decisionTranscoder
	path string
}

func (d *decoderAt) FFmpegPath() string { return d.path }

// Damage in one segment changes nothing. Only a picture that stays broken for
// three in a row, and as long as three targets, ends the copy.
func TestOnlyAPictureThatStaysBrokenEndsACopy(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nif grep -q bad; then echo 'error while decoding MB 1 1' >&2; echo 'error while decoding MB 2 2' >&2; fi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := testService(t, Options{Transcoder: &decoderAt{path: bin}})
	ss := &session{ctx: t.Context(), info: SessionInfo{ID: "damage", Channel: Channel{ID: "c"}}, inputSource: StreamSource{ID: "src"}}
	info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}
	p := s.newRelayProducer(ss, info, core.ClientCaps{}, core.Decision{Container: "mpegts", VideoCopy: true}, 2*time.Second)
	length := 2 * time.Second
	air := func(data string) bool {
		seg := &ownedSegment{ext: "ts", dur: length, data: []byte(data), format: mediaFormat{known: true, video: "h264", width: 1280, height: 720}}
		ok := p.accept(seg)
		if ok {
			p.tl.ingest(seg)
		}
		return ok
	}
	for i := range 3 {
		if !air("good") {
			t.Fatalf("good segment %d was held back", i)
		}
	}
	for i, data := range strings.Fields("bad good bad bad good bad bad") {
		if !air(data) || p.damaged.Load() {
			t.Fatalf("segment %d (%s) ended the copy", i, data)
		}
	}
	// Segments of one second: three of them are gone sooner than two before.
	air("good")
	length = time.Second
	for i := range 5 {
		if !air("bad") || p.damaged.Load() {
			t.Fatalf("%d seconds of damage ended the copy", i+1)
		}
	}
	if air("bad") || !p.damaged.Load() {
		t.Error("a picture broken for three targets in a row went on as a copy")
	}
	if l := s.learnedHealth("c", ss.inputSource); l != nil {
		t.Errorf("the channel is marked for its next start: %+v", l)
	}
}

// A provider's segment that is longer than it promised is passed on as it is.
func TestAPassedOnSegmentMayBeLonger(t *testing.T) {
	tl := newOwnedTimeline("long", slog.New(slog.DiscardHandler), nil, 0, nil)
	in := newHLSIngest(tl, nil, slog.New(slog.DiscardHandler), 0, 3)
	in.passthrough = true
	dir := t.TempDir()
	list := "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n"
	for i, d := range []string{"2", "2", "2"} {
		list += fmt.Sprintf("#EXTINF:%s,\n%d.ts\n", d, i)
	}
	for i := range 5 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.ts", i)), []byte("picture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	origin := &fileRelayOrigin{dir: dir, playlist: []byte(list)}
	in.origin = origin
	if ok, err := in.step(t.Context()); !ok || err != nil {
		t.Fatalf("opening: %v %v", ok, err)
	}
	origin.playlist = []byte(list + "#EXTINF:4,\n3.ts\n#EXTINF:2,\n4.ts\n")
	if ok, err := in.step(t.Context()); !ok || err != nil || in.lastMSN != 4 || in.skipped != 0 || in.gapNext {
		t.Fatalf("the longer segment did not go out: %v %v, at %d", ok, err, in.lastMSN)
	}
}
