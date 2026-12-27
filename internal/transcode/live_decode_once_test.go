package transcode

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// One slow moment moves the running channel to the CPU. Only a card that is too
// slow again, on its own both times, keeps other channels off it, for a day.
func TestOneSlowMomentKeepsTheCard(t *testing.T) {
	type slow struct {
		after time.Duration
		busy  bool // something else was being converted
		kept  bool // the card kept up here
	}
	for _, tc := range []struct {
		name  string
		seen  []slow
		until bool
	}{
		{name: "once", seen: []slow{{}}},
		{name: "again at once", seen: []slow{{}, {after: slowAgainAfter - time.Second}}},
		{name: "again later", seen: []slow{{}, {after: slowAgainAfter}}, until: true},
		{name: "often, and once more later", seen: []slow{{}, {after: time.Minute}, {after: slowAgainAfter + time.Second}}, until: true},
		{name: "busy the first time", seen: []slow{{busy: true}, {after: time.Hour}}},
		{name: "busy the second time", seen: []slow{{}, {after: time.Hour, busy: true}}},
		{name: "always busy", seen: []slow{{busy: true}, {after: time.Hour, busy: true}, {after: 2 * time.Hour, busy: true}}},
		{name: "it kept up in between", seen: []slow{{}, {after: time.Hour, kept: true}, {after: 2 * time.Hour}}},
		{name: "days apart", seen: []slow{{}, {after: 3 * slowLiveDecodeTTL}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var speeds liveDecodeSpeeds
			key := liveSpeedKey(&hardwareState{hw: core.HWAccel{Name: AccelQSV}}, DecoderRequest{InputVideo: &core.StreamInfo{Codec: "h264", Width: 1920, Height: 1080, FieldOrder: "tt"}})
			start := time.Now()
			for _, s := range tc.seen {
				if s.kept {
					speeds.keptUp(key)
				} else {
					speeds.tooSlow(key, start.Add(s.after), !s.busy)
				}
			}
			if got := speeds.wasSlow(key); got != tc.until {
				t.Fatalf("other channels start on the CPU: %v, want %v", got, tc.until)
			}
		})
	}
}

// The channel that was too slow starts on the CPU at once when it is opened
// again. Other channels of its format go on using the card.
func TestTooSlowChannelStartsOnTheProcessor(t *testing.T) {
	var speeds liveDecodeSpeeds
	hw := &hardwareState{hw: core.HWAccel{Name: AccelQSV}}
	key := func(input string) liveDecodeSpeedKey {
		return liveSpeedKey(hw, DecoderRequest{LiveInputKey: input, InputVideo: &core.StreamInfo{Codec: "h264", Width: 1920, Height: 1080, FieldOrder: "tt"}})
	}
	now := time.Now()
	for _, alone := range []bool{true, false} {
		speeds = liveDecodeSpeeds{}
		speeds.tooSlow(key("one"), now.Add(-time.Minute), alone)
		if !speeds.wasSlow(key("one")) {
			t.Errorf("alone %v: the channel starts on the card again after a minute", alone)
		}
		if speeds.wasSlow(key("two")) {
			t.Errorf("alone %v: another channel left the card", alone)
		}
	}
	// The card proved in a trial that it can do it.
	speeds.forget(key("one"), speeds.expiry(key("one")))
	if speeds.wasSlow(key("one")) {
		t.Error("the channel stays off a card that keeps up")
	}
	speeds.tooSlow(key("one"), now, true)
	speeds.keptUp(key("one"))
	if speeds.wasSlow(key("one")) {
		t.Error("a channel the card keeps up with stays off it")
	}
	speeds.tooSlow(key("one"), now.Add(-slowInputTTL), false)
	if speeds.wasSlow(key("one")) {
		t.Error("the channel stays off the card for more than an hour")
	}
	speeds.tooSlow(key("one"), now.Add(-slowAgainAfter-time.Minute), true)
	speeds.tooSlow(key("two"), now, true)
	if !speeds.wasSlow(key("three")) {
		t.Error("a second verdict on another channel did not count for the format")
	}
	speeds.forget(key("three"), speeds.expiry(key("three")))
	if speeds.wasSlow(key("three")) {
		t.Error("the format stays off a card that keeps up")
	}
}

func TestOneChannelIsAlone(t *testing.T) {
	now := time.Now()
	l := newChannelLedger()
	l.now = func() time.Time { return now }
	check := func(what string, want bool) {
		t.Helper()
		if got := l.alone(); got != want {
			t.Errorf("%s: alone = %v, want %v", what, got, want)
		}
	}
	f := RawFormat{Width: 1280, Height: 720, FPSNum: 25, FPSDen: 1}
	channel := l.addDecoder(f)
	check("one channel", true)
	backup := l.addDecoder(f)
	check("a second channel", false)
	now = now.Add(aloneFor)
	l.decoderTook(channel)
	check("a second input that only waits", true)
	l.removeDecoder(backup)
	check("the waiting input is closed", true)
	// Somebody switches: the channel that was left ends just after the next began.
	next := l.addDecoder(f)
	now = now.Add(switchOverlap)
	l.decoderTook(channel)
	l.removeDecoder(channel)
	now = now.Add(5 * time.Second)
	l.decoderTook(next)
	check("a channel right after another one", true)
	channel = next
	for name, start := range map[string]func() func(){
		"a film on the card":      l.addCard,
		"a film on the processor": func() func() { return l.addOnDemand(Command{}, 4) },
		"another channel": func() func() {
			other := l.addDecoder(f)
			now = now.Add(switchOverlap + time.Second)
			return func() { l.removeDecoder(other) }
		},
	} {
		end := start()
		check(name, false)
		end()
		check(name+", just over", false)
		now = now.Add(aloneFor)
		l.decoderTook(channel)
		check(name+", over", true)
	}
}

// Switching often, with the last channel still running for a while beside the
// next, must not keep a good card from a format.
func TestSwitchingOftenKeepsTheCard(t *testing.T) {
	var speeds liveDecodeSpeeds
	now := time.Now()
	l := newChannelLedger()
	l.now = func() time.Time { return now }
	key := liveSpeedKey(&hardwareState{hw: core.HWAccel{Name: AccelQSV}}, DecoderRequest{InputVideo: &core.StreamInfo{Codec: "h264", Width: 1920, Height: 1080, FieldOrder: "tt"}})
	f := RawFormat{Width: 1280, Height: 720, FPSNum: 25, FPSDen: 1}
	last := l.addDecoder(f)
	for range 10 {
		now = now.Add(80 * time.Second)
		l.decoderTook(last)
		next := l.addDecoder(f)
		now = now.Add(5 * time.Second)
		l.decoderTook(last)
		l.removeDecoder(last)
		now = now.Add(time.Second)
		l.decoderTook(next)
		speeds.tooSlow(key, now, l.alone())
		last = next
	}
	if speeds.wasSlow(key) {
		t.Fatal("ten busy starts were taken for a card that is too slow")
	}
}
