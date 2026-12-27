package transcode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// cardsManager has two cards, as after a detection whose result is stored.
func cardsManager(t *testing.T, opts ...Option) (m *Manager, first, second core.HWAccel) {
	t.Helper()
	dir := t.TempDir()
	m = newDeferredManagerIn(t, newFakeRunner(), dir, append(opts, WithHardwareCapabilityCache(CapabilityCachePath(dir, "hardware.json")), testHardwareIdentity("GPU:driver1"))...)
	first = core.HWAccel{Name: AccelNVENC, Device: "0", Encoders: []string{"h264_nvenc"}}
	second = core.HWAccel{Name: AccelNVENC, Device: "1", Encoders: []string{"h264_nvenc"}}
	other := &hardwareState{ffmpeg: "ffmpeg", hw: second}
	st := &hardwareState{ffmpeg: "ffmpeg", hw: first, alternatives: []*hardwareState{other}}
	st.liveSpeedIdentity, other.liveSpeedIdentity = st, other
	m.state.Store(st)
	return m, first, second
}

// cardsInUse are the cards that a new stream may take.
func cardsInUse(m *Manager) (devices []string) {
	for _, st := range m.currentHardware().devices() {
		if st.hw.Name != AccelNone {
			devices = append(devices, st.hw.Device)
		}
	}
	return devices
}

// One stream that fails leaves its card to everybody else. Two different ones in a row,
// or a card that says it is gone, set aside this card and no other.
func TestOneFailureLeavesTheCardToEverybody(t *testing.T) {
	type step struct {
		after  time.Duration
		stream string // empty: a piece is finished on the card
		gone   bool
	}
	for name, tc := range map[string]struct {
		steps []step
		aside bool
	}{
		"one":                         {steps: []step{{stream: "a"}}},
		"the same one again":          {steps: []step{{stream: "a"}, {after: time.Minute, stream: "a"}, {after: time.Minute, stream: "a"}}},
		"two different ones":          {steps: []step{{stream: "a"}, {after: 2 * time.Minute, stream: "b"}}, aside: true},
		"a third one after the first": {steps: []step{{stream: "a"}, {after: 2 * time.Minute, stream: "a"}, {after: 2 * time.Minute, stream: "b"}}, aside: true},
		"one worked in between":       {steps: []step{{stream: "a"}, {after: time.Minute}, {after: time.Minute, stream: "b"}}},
		"long apart":                  {steps: []step{{stream: "a"}, {after: suspectWindow + time.Second, stream: "b"}}},
		"the card is gone":            {steps: []step{{stream: "a", gone: true}}, aside: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, first, second := cardsManager(t)
				for _, s := range tc.steps {
					time.Sleep(s.after)
					if s.stream == "" {
						m.cardWorks(first)
					} else {
						m.cardFailed(first, s.stream, s.gone)
					}
				}
				want := []string{first.Device, second.Device}
				if tc.aside {
					want = want[1:]
				}
				if got := cardsInUse(m); !slices.Equal(got, want) {
					t.Errorf("a new stream may take %v, want %v", got, want)
				}
				if !m.WorkingHardwareEncoder() {
					t.Error("the other card doesn't count")
				}
				m.cardFailed(second, "c", true)
				if got := cardsInUse(m); len(got) != len(want)-1 {
					t.Errorf("with the second card gone: %v", got)
				}
				// Each comes back alone, with the facts it had.
				time.Sleep(asideSettle)
				m.cardWorks(first)
				m.cardWorks(second)
				synctest.Wait()
				if got := cardsInUse(m); !slices.Equal(got, []string{first.Device, second.Device}) || m.hwWhole != nil || m.hwDoubt.Load() {
					t.Errorf("after pieces from both cards: %v", got)
				}
			})
		})
	}
}

// A card that somebody still converts on is tested in the room that is left. Without
// room there is no verdict, and the wait doesn't grow. A piece of the running stream is
// proof enough.
func TestTheWayBackNeedsNoEmptyCard(t *testing.T) {
	for name, tc := range map[string]struct {
		running hardwareLoad
		piece   bool
		tested  bool
	}{
		"beside a 1080p channel": {running: hardwareLoad{width: 1920, height: 1080}, tested: true},
		"on a full card":         {},
		"a piece on a full card": {piece: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, card, _ := cardsManager(t, WithHardwareProbeIdle(func() bool { return false })) // somebody watches all the time
				fr := m.runner.(hardwareRunner).Runner.(*fakeRunner)
				res, err := m.hwGate.acquire(t.Context(), Command{Args: []string{"-c:v", "h264_nvenc", "-gpu", card.Device}, hardwareLoad: tc.running}, m.log)
				if err != nil {
					t.Fatal(err)
				}
				defer res.release()
				m.setCardAside(card)
				time.Sleep(asideFirst + 500*time.Millisecond)
				if tc.piece {
					m.cardWorks(card)
				}
				synctest.Wait()
				if back := len(cardsInUse(m)) == 2; back != (tc.tested || tc.piece) || (fr.commands() > 0) != tc.tested {
					t.Fatalf("the card is back: %v, after %d tests", back, fr.commands())
				}
				if !tc.tested && !tc.piece {
					m.mu.Lock()
					wait := m.hwAside[routeFor(card)].ask.Sub(m.now())
					m.mu.Unlock()
					if wait <= 0 || wait > asideBusy {
						t.Errorf("without room the next test is in %v", wait)
					}
				}
			})
		})
	}
}

// What a channel's converter says when it ends decides whether the card is blamed. The
// channel itself goes on in each case; after a kill it stays on the card.
func TestOnlyAFaultOfTheCardIsBlamedOnIt(t *testing.T) {
	const refused = "[h264_videotoolbox @ 0x1] Error: cannot create compression session: -12902"
	killed := diedOf(t, "KILL", false)
	for name, tc := range map[string]struct {
		err            error
		stderr         string
		silent, checks bool
		stays, blamed  bool
	}{
		"the card refused":           {err: errors.New("exit status 1"), stderr: refused, blamed: true},
		"killed":                     {err: killed, stays: true},
		"killed on Windows":          {err: errors.New("exit status 1")},
		"no piece for ten seconds":   {err: killed, silent: true, stderr: refused},
		"it ended by itself":         {err: io.EOF},
		"the disk is full":           {err: errors.New("exit status 1"), stderr: "Error writing trailer: No space left on device"},
		"a check of Ether's own":     {err: errors.New("exit status 1"), stderr: refused, checks: true},
		"the source has broken data": {err: errors.New("exit status 1"), stderr: "[rawvideo @ 0x1] Invalid data found when processing input"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newTestManager(t, newFakeRunner(), config.Transcode{HWAccel: "auto"})
			ctx := t.Context()
			if tc.checks {
				ctx = context.WithValue(ctx, measuringKey{}, true)
			}
			e := &continuousEncoder{m: m, continuousProcess: &continuousProcess{ctx: ctx}, req: EncoderRequest{Decision: core.Decision{VideoCodec: "h264"}},
				gpuFailover: hardwareFailover{stream: "channel"}}
			stderr := newTailBuffer(4)
			if tc.stderr != "" {
				stderr.add(tc.stderr)
			}
			card := m.HWAccel()
			e.judgeHardware(&continuousChild{hardware: true, accel: card, proc: &continuousProcess{stderr: stderr}}, fmt.Errorf("continuous ffmpeg: %w", tc.err), tc.silent)
			if stays := !e.gpuFailover.failed[routeFor(card)]; stays != tc.stays {
				t.Errorf("the channel stays on the card: %v", stays)
			}
			if blamed := len(m.hwSuspect) > 0; blamed != tc.blamed || m.isAside(card) {
				t.Errorf("the card is blamed: %v, set aside: %v", blamed, m.isAside(card))
			}
		})
	}
}

// Ether tries what a card may not be able to do. That neither lets the card rest nor
// takes it from anybody.
func TestOwnTestsDoNotRestTheCard(t *testing.T) {
	for name, tc := range map[string]struct {
		cmd   Command
		rests bool
	}{
		"a test":        {cmd: Command{hardwareProbe: true}},
		"a measurement": {cmd: Command{measuring: true}},
		"in background": {cmd: Command{Background: true}},
		"a viewer":      {rests: true},
	} {
		t.Run(name, func(t *testing.T) {
			fr := newFakeRunner()
			m := newTestManager(t, fr, config.Transcode{HWAccel: "auto"}, WithoutHWDetection())
			fr.runFunc = func(context.Context, Command) error { return errors.New("exit status 1") }
			tc.cmd.Args = []string{"-c:v", "h264_nvenc"}
			if err := m.runner.Run(t.Context(), tc.cmd); err == nil {
				t.Fatal("the command passed")
			}
			if rests := m.hwGate.coolingDown(core.HWAccel{Name: AccelNVENC}); rests != tc.rests {
				t.Errorf("the card rests: %v", rests)
			}
		})
	}
}

func TestCardGone(t *testing.T) {
	for said, want := range map[string]bool{
		"[h264_qsv @ 0x1] Error during encoding: device lost (-13)":              true,
		"[h264_amf @ 0x1] DXGI_ERROR_DEVICE_REMOVED":                             true,
		"[AVHWDeviceContext @ 0x1] cu->cuInit(0) failed -> CUDA_ERROR_NO_DEVICE": true,
		"    service_name    : Device lost":                                      false,
		"[AVHWDeviceContext @ 0x1] Device creation failed: -12.":                 false,
		"vkQueueSubmit failed: VK_ERROR_DEVICE_LOST":                             false,
		"": false,
	} {
		if got := cardGone(said); got != want {
			t.Errorf("%q: %v", said, got)
		}
	}
}
