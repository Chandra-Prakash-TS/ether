package livetv

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// slowKeyProvider sends a channel with a full picture every five seconds, and
// counts the lines opened to it.
func slowKeyProvider(t *testing.T, codec string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	lines := new(atomic.Int32)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lines.Add(1)
		cmd := exec.CommandContext(r.Context(), ffmpeg, "-hide_banner", "-loglevel", "error", "-re",
			"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
			"-c:v", codec, "-pix_fmt", "yuv420p", "-b:v", "400k", "-bf", "0", "-g", "125", "-keyint_min", "125", "-sc_threshold", "0",
			"-c:a", "aac", "-b:a", "96k", "-ac", "2", "-f", "mpegts", "-flush_packets", "1", "pipe:1")
		cmd.Stdout = flushWriter{w}
		w.Header().Set("Content-Type", "video/mp2t")
		_ = cmd.Run()
	}))
	t.Cleanup(func() { up.CloseClientConnections(); up.Close() })
	return up, lines
}

type flushWriter struct{ w http.ResponseWriter }

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	f.w.(http.Flusher).Flush()
	return n, err
}

// oneEncoder is a server with room for a single conversion.
func oneEncoder(t *testing.T) *transcode.Manager {
	t.Helper()
	m, err := transcode.New(config.Transcode{TempDir: t.TempDir(), HWAccel: "none", MaxTranscodes: 1}, slog.New(slog.NewTextHandler(io.Discard, nil)), transcode.WithoutHWDetection())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	return m
}

// A channel whose history asks for conversion plays copied when no encoder is
// free, over one line. Only somebody who can't take its picture is told that the
// server is full, and only for them a recording gives way.
func TestAFullServerCopiesWhatNeedsNoEncoder(t *testing.T) {
	for _, tc := range []struct {
		name      string
		codec     string
		evidence  SourceEvidence
		convert   bool // the owner has the channel always converted
		recording bool // a recording holds the encoder
		plays     bool
		copied    bool
		lines     int32
	}{
		{name: "a full picture every 5 s", codec: "libx264", evidence: SourceEvidence{KeyframeGap: 5 * time.Second}, plays: true, copied: true, lines: 1},
		{name: "damage", codec: "libx264", evidence: SourceEvidence{DamageEvents: 30, Stalls: 1}, plays: true, copied: true, lines: 1},
		{name: "a recording goes on", codec: "libx264", evidence: SourceEvidence{KeyframeGap: 5 * time.Second}, recording: true, plays: true, copied: true, lines: 1},
		{name: "the viewer can't take the picture", codec: "mpeg2video", evidence: SourceEvidence{KeyframeGap: 5 * time.Second}, lines: 1},
		{name: "a recording gives way to that viewer", codec: "mpeg2video", evidence: SourceEvidence{KeyframeGap: 5 * time.Second}, recording: true, plays: true},
		{name: "always converted", codec: "libx264", convert: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			up, lines := slowKeyProvider(t, tc.codec)
			spy := &spyLiveTranscoder{Manager: oneEncoder(t)}
			owner := &core.User{ID: 1, IsOwner: true}
			s := testDVRViewerService(t, Options{Transcoder: spy, HTTPClient: up.Client(), InputUser: func(context.Context) (*core.User, error) { return owner, nil }})
			c, err := s.SaveChannel(t.Context(), Channel{Name: "One", Number: "1", Kind: "iptv", Enabled: true, Transcode: tc.convert, StreamURL: up.URL + "/one.ts"})
			if err != nil {
				t.Fatal(err)
			}
			if err := normalizeStreamSources(&c); err != nil {
				t.Fatal(err)
			}
			tc.evidence.Media = time.Minute
			s.noteSourceEvidence(c.ID, c.StreamSources[0], tc.evidence)
			if !s.preferSteadyAtTune(c, broadcastKey{channelID: c.ID}) {
				t.Fatal("the channel would be copied anyway")
			}
			busy, err := spy.ReserveChannelEncoder(t.Context(), transcode.ChannelWork{Codec: "h264", Height: 720, FPSNum: 25, FPSDen: 1}, "")
			if err != nil {
				t.Fatal(err)
			}
			defer busy.Release()
			var recording *session
			if tc.recording {
				recording = &session{info: SessionInfo{ID: "recording", UserID: 2}, ready: true, ctx: t.Context(), cancel: busy.Release,
					owned: &ownedLease{tl: newSyntheticRelayTimeline(time.Now, 2*time.Second), relay: &relayProducer{}, release: func() {}}}
				s.mu.Lock()
				s.sessions[recording.info.ID] = recording
				s.mu.Unlock()
				rec := &dvrRecorder{d: s.recorder, userID: 2}
				rec.session.Store(&recording.info.ID)
				s.recorder.mu.Lock()
				s.recorder.active["job"] = rec
				s.recorder.mu.Unlock()
				defer func() {
					s.recorder.mu.Lock()
					delete(s.recorder.active, "job")
					s.recorder.mu.Unlock()
					s.mu.Lock()
					delete(s.sessions, recording.info.ID)
					s.mu.Unlock()
				}()
			}

			info, err := s.Tune(t.Context(), owner, c.ID, core.ClientCaps{ClientID: "tv", VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, HLSContainers: []string{"mpegts"}})
			if tc.plays != (err == nil) {
				t.Fatalf("tuned with %v", err)
			}
			if err != nil && Diagnose("tune", err).Code != "playback_capacity" {
				t.Fatalf("the viewer is told %q: %v", Diagnose("tune", err).Code, err)
			}
			if err == nil {
				defer s.Stop(context.Background(), info.ID, owner)
				requests, encoders := spy.snapshot()
				if encoders != 0 || len(requests) == 0 || requests[len(requests)-1].Decision.VideoCopy != tc.copied {
					t.Fatalf("%d encoders of the shared output, then %+v", encoders, requests)
				}
			}
			if got := lines.Load(); tc.lines > 0 && got != tc.lines || !tc.plays && got > tc.lines {
				t.Fatalf("%d lines opened at the provider", got)
			}
			if recording != nil && recording.isClosed() == tc.copied {
				t.Fatalf("the recording ended: %v", recording.isClosed())
			}
		})
	}
}

// probedManager answers the probe itself.
type probedManager struct {
	*transcode.Manager
	info *core.MediaInfo
}

func (m probedManager) ProbeLive(context.Context, string) (*core.MediaInfo, error) {
	if m.info == nil {
		return nil, core.ErrNotAvailable
	}
	return m.info, nil
}

// The encoder is taken before the provider is asked, and given back however that
// opening ends: every one of the twenty finds the only encoder free.
func TestARefusedOpeningGivesItsEncoderBack(t *testing.T) {
	video := func(v core.StreamInfo) *core.MediaInfo {
		v.Type = "video"
		return &core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{v, {Type: "audio", Codec: "aac", Channels: 2, SampleRate: 48000}}}
	}
	for _, tc := range []struct {
		name string
		info *core.MediaInfo
		code string
		gone bool // the viewer leaves while the provider is asked
		http int
	}{
		{name: "the provider refuses", http: http.StatusForbidden},
		{name: "the viewer is gone", gone: true},
		{name: "4K", info: video(core.StreamInfo{Codec: "hevc", Width: 3840, Height: 2160}), code: steadyRefusedUHD},
		{name: "HDR", info: video(core.StreamInfo{Codec: "hevc", Width: 1920, Height: 1080, ColorTransfer: "smpte2084"}), code: steadyRefusedHDR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := oneEncoder(t)
			var leave atomic.Pointer[context.CancelFunc]
			var asked, held atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked.Add(1)
				held.Add(int32(m.EncodingCount()))
				if tc.gone {
					(*leave.Load())()
					<-r.Context().Done()
					return
				}
				if tc.http != 0 {
					w.WriteHeader(tc.http)
					return
				}
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nseg.ts\n")
			}))
			defer up.Close()
			s := testService(t, Options{Transcoder: probedManager{m, tc.info}, HTTPClient: up.Client()})
			c, err := s.SaveChannel(t.Context(), Channel{Name: "One", Number: "1", Kind: "iptv", Enabled: true, StreamURL: up.URL + "/one"})
			if err != nil {
				t.Fatal(err)
			}
			for i := range 20 {
				ctx, cancel := context.WithCancel(t.Context())
				leave.Store(&cancel)
				admitted, code, _, err := s.admitSteady(ctx, c)
				cancel()
				if admitted != nil || code != tc.code || code == "" && (err == nil || errors.Is(err, transcode.ErrTooManyTranscodes)) {
					t.Fatalf("opening %d: %+v %q %v", i, admitted, code, err)
				}
				if n := m.EncodingCount(); n != 0 {
					t.Fatalf("opening %d left %d encoders taken", i, n)
				}
			}
			if asked.Load() == 0 || held.Load() != asked.Load() {
				t.Fatalf("the provider was asked %d times, %d of them with an encoder", asked.Load(), held.Load())
			}
		})
	}
}
