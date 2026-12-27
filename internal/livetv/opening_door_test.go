package livetv

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestInputWithoutPictureIsNotOpenedAgainAndAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var d openingDoor
		start := time.Now()
		var opened []time.Duration
		// Three readers ask again as soon as they are refused.
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		defer cancel()
		results := make(chan time.Duration)
		for range 3 {
			go func() {
				for ctx.Err() == nil {
					if d.enter(ctx, "c\x00one") == nil {
						results <- time.Since(start)
						d.failed("c\x00one", core.ErrNotAvailable)
					} else {
						sleepCtx(ctx, 10*time.Millisecond)
					}
				}
			}()
		}
		for ctx.Err() == nil {
			select {
			case at := <-results:
				opened = append(opened, at)
			case <-ctx.Done():
			}
		}
		minute := 0
		for i, at := range opened {
			if at < time.Minute {
				minute++
			}
			if i > 0 && at-opened[i-1] < openingGap || i >= openingBurst && at-opened[i-1] < openingRest {
				t.Errorf("opening %d came %s after the one before", i+1, at-opened[i-1])
			}
		}
		if minute > 8 || len(opened) > 25 {
			t.Fatalf("%d openings in a minute, %d in five", minute, len(opened))
		}
		if last := opened[len(opened)-1]; last < 5*time.Minute-2*openingRest {
			t.Fatalf("the input was given up after %s", last)
		}

		// Another input is not held up, and a picture or a quiet minute
		// makes this one as new.
		if err := d.enter(t.Context(), "c\x00two"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(openingGap)
		var early *earlyOpeningError
		var tune *TuneError
		if err := d.enter(t.Context(), "c\x00one"); !errors.As(err, &early) || !errors.As(err, &tune) || tune.RetryAfter <= 0 || tune.RetryAfter > openingRest {
			t.Fatalf("a resting input was opened: %v", err)
		}
		time.Sleep(openingForget + time.Second)
		for range openingBurst {
			if err := d.enter(t.Context(), "c\x00one"); err != nil {
				t.Fatalf("not as new after a quiet minute: %v", err)
			}
		}
		d.plays("c\x00one")
		if at := time.Now(); d.enter(t.Context(), "c\x00one") != nil || time.Since(at) != 0 {
			t.Fatal("an input that plays was held up")
		}
	})
}

// ffmpeg asks again as soon as an answer ends. A provider that says "too many
// connections" with status 200 was opened a thousand times a second.
func TestTextAnswerIsARefusal(t *testing.T) {
	for _, ctype := range []string{"text/plain", "video/mp2t", ""} {
		t.Run(ctype, func(t *testing.T) {
			t.Parallel()
			var opened atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				opened.Add(1)
				if ctype != "" {
					w.Header().Set("Content-Type", ctype)
				}
				_, _ = w.Write([]byte("Too many connections"))
			}))
			defer up.Close()
			s := testService(t, Options{HTTPClient: up.Client()})
			ss := &session{info: SessionInfo{ID: "s", Channel: Channel{ID: "c", Name: "News"}}}
			ss.ctx, ss.cancel = context.WithCancel(s.serviceContext())
			defer ss.cancel()
			if err := s.grantInput(ss, StreamSource{ID: "one", URL: up.URL + "/one", Enabled: true}, http.Header{}); err != nil {
				t.Fatal(err)
			}
			defer s.revokeInput(ss)
			input, err := s.relayInput(ss)
			if err != nil {
				t.Fatal(err)
			}
			began := time.Now()
			for range 4 {
				res, err := http.Get(input)
				if err != nil {
					t.Fatal(err)
				}
				body, _ := io.ReadAll(res.Body)
				_ = res.Body.Close()
				if res.StatusCode < 400 {
					t.Fatalf("the text went on as media: %d %q", res.StatusCode, body)
				}
			}
			if n := opened.Load(); int(n) > 1+int(time.Since(began)/openingGap) {
				t.Fatalf("%d openings in %s", n, time.Since(began))
			}
		})
	}
}
