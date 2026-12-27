package livetv

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// oneStream is a limit of one stream in all, for channels and films alike.
type oneStream struct {
	*fakePlayback
	mu    sync.Mutex
	taken string
}

func (o *oneStream) BeginChannel(_ *core.User, _ core.ClientCaps, id string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.taken != "" && o.taken != id {
		return core.ErrStreamLimit
	}
	o.taken = id
	return nil
}

func (o *oneStream) EndChannel(id string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.taken == id {
		o.taken = ""
	}
}

// A paused player asks for its playlist and for nothing else. It keeps its channel
// for as long as nobody else needs the place, and is the first to give way then.
func TestAPausedChannelGivesWay(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "#EXTM3U\n#EXTINF:4,\npart.ts\n") }))
	defer up.Close()
	for _, limit := range []string{"one connection at the provider", "one stream on the server", "one stream for the viewer"} {
		t.Run(limit, func(t *testing.T) {
			var passed atomic.Int64
			start := time.Now()
			o := Options{HTTPClient: up.Client(), Now: func() time.Time { return start.Add(time.Duration(passed.Load())) }}
			connections, viewer := 0, &core.User{ID: 1}
			film := func() error { return nil } // somebody starts a film
			switch limit {
			case "one connection at the provider":
				connections = 1
			case "one stream for the viewer":
				viewer.StreamLimit = 1
				fallthrough // playback counts the viewer's streams as well as the server's
			case "one stream on the server":
				server := &oneStream{fakePlayback: &fakePlayback{}}
				o.Playback = server
				film = func() error { return server.BeginChannel(nil, core.ClientCaps{}, "film") }
			}
			s := testService(t, o)
			if _, err := s.ImportSource(t.Context(), Source{ID: "provider", Name: "Provider", MaxConnections: connections,
				Playlist: "#EXTM3U\n#EXTINF:-1,One\n" + up.URL + "/one.m3u8\n#EXTINF:-1,Two\n" + up.URL + "/two.m3u8\n"}); err != nil {
				t.Fatal(err)
			}
			channels, err := s.Channels(t.Context())
			if err != nil || len(channels) != 2 {
				t.Fatalf("%d channels, %v", len(channels), err)
			}
			tune := func(device string, channel int) (string, error) {
				info, err := s.Tune(t.Context(), viewer, channels[channel].ID, core.ClientCaps{ClientID: device})
				return info.ID, err
			}
			piece := func(id string) error {
				ss, err := s.getSession(t.Context(), id, viewer)
				if err != nil {
					return err
				}
				s.touchMedia(ss)
				_, err = s.getSession(t.Context(), id, viewer)
				return err
			}
			pause := func(id string, d time.Duration) {
				for at := time.Duration(0); at < d; at += 4 * time.Second {
					passed.Add(int64(4 * time.Second))
					s.ServePlaylist(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/index.m3u8", nil), id, viewer)
					s.expireSessions()
				}
			}
			watch := func(device string, channel int) string {
				t.Helper()
				id, err := tune(device, channel)
				if err != nil {
					t.Fatalf("%s: %v", device, err)
				}
				if err := piece(id); err != nil {
					t.Fatal(err)
				}
				return id
			}

			first := watch("first", 0)
			pause(first, 20*time.Second)
			if _, err := tune("second", 1); !errors.Is(err, core.ErrStreamLimit) {
				t.Fatalf("somebody took the place of a viewer who got a picture 20 seconds ago: %v", err)
			}
			pause(first, 5*time.Minute)
			if err := piece(first); err != nil {
				t.Fatalf("a pause of five minutes ended the channel: %v", err)
			}
			if _, err := tune("second", 1); !errors.Is(err, core.ErrStreamLimit) {
				t.Fatalf("somebody took the place of a viewer who plays on: %v", err)
			}

			pause(first, time.Minute)
			second := watch("second", 1)
			if err := piece(first); err == nil {
				t.Error("the paused channel took its place back from somebody who watches")
			}
			if err := piece(second); err != nil {
				t.Errorf("the second viewer lost the channel: %v", err)
			}

			pause(second, time.Minute)
			if err := film(); err != nil {
				t.Errorf("a paused channel kept a film from starting: %v", err)
			}
		})
	}
}
