package transcode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"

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

// No stream takes a card from another, however many fail and whatever they say.
func TestFailuresLeaveTheCardToEverybody(t *testing.T) {
	m, first, second := cardsManager(t)
	for _, stream := range []string{"a", "a", "b", "c"} {
		m.cardFailed(first, stream, true)
	}
	m.RecordHardwareFailure(first)
	if got := cardsInUse(m); !slices.Equal(got, []string{first.Device, second.Device}) || !m.WorkingHardwareEncoder() {
		t.Fatalf("after five failures a new stream may take %v", got)
	}
}

// What a channel's converter says when it ends decides where this channel goes on. The
// channel itself goes on in each case; after a kill it stays on the card. Nobody
// else's channel leaves the card for it.
func TestOnlyAFaultOfTheCardIsBlamedOnIt(t *testing.T) {
	const refused = "[h264_videotoolbox @ 0x1] Error: cannot create compression session: -12902"
	killed := diedOf(t, "KILL", false)
	for name, tc := range map[string]struct {
		err            error
		stderr         string
		silent, checks bool
		stays          bool
	}{
		"the card refused":           {err: errors.New("exit status 1"), stderr: refused},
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
			if blamed := len(m.hwSuspect) > 0; blamed || m.isAside(card) {
				t.Errorf("the card is blamed: %v, set aside: %v", blamed, m.isAside(card))
			}
		})
	}
}

// A command that failed takes the card from nobody, whether it was a test or a film.
func TestNoFailureRestsTheCard(t *testing.T) {
	for name, cmd := range map[string]Command{
		"a test":        {hardwareProbe: true},
		"a measurement": {measuring: true},
		"in background": {Background: true},
		"a viewer":      {},
	} {
		t.Run(name, func(t *testing.T) {
			fr := newFakeRunner()
			m := newTestManager(t, fr, config.Transcode{HWAccel: "auto"}, WithoutHWDetection())
			fr.runFunc = func(context.Context, Command) error { return errors.New("exit status 1") }
			cmd.Args = []string{"-c:v", "h264_nvenc"}
			if err := m.runner.Run(t.Context(), cmd); err == nil {
				t.Fatal("the command passed")
			}
			if m.hwGate.coolingDown(core.HWAccel{Name: AccelNVENC}) {
				t.Error("the card rests")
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
