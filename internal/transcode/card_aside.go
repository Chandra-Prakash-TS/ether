package transcode

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A conversion that fails on a graphics card leaves the card, and the card rests for a
// moment (hardwareCooldown). It is taken from everybody only when it says that it is gone,
// or when a second, different stream fails on it too and nothing has worked in between.
const (
	suspectWindow = 3 * time.Minute
	// A card that was set aside gets one small test after asideFirst, and again
	// every hardwareHealthCooldown. One that was back for less than asideSoon
	// waits the longer time at once.
	asideFirst = time.Minute
	asideSoon  = time.Hour
	// asideBusy is the next try when the card had no room for the test.
	asideBusy = 15 * time.Second
	// asideSettle leaves out pieces that a card had finished before it failed.
	asideSettle = 10 * time.Second
)

// cardsAreNeverSetAside is the rule of card_rule.go: a card that fails one stream
// is there for the next one. What is below no longer runs.
const cardsAreNeverSetAside = true

type cardFault struct {
	stream string
	at     time.Time
}

type cardAside struct {
	since, ask time.Time
}

// cardGone reports that the card itself says it is no longer there.
func cardGone(stderr string) bool {
	if vaapiVulkanDeviceLost(stderr) {
		return false // the filter's own device
	}
	for line := range strings.Lines(strings.ToLower(stderr)) {
		if !sourceMetadata.MatchString(line) && slices.ContainsFunc([]string{"device lost", "device removed", "device_removed", "device_lost",
			"cuda_error_no_device", "no cuda-capable device", "gpu is lost"}, func(said string) bool { return strings.Contains(line, said) }) {
			return true
		}
	}
	return false
}

// cardFailed notes that stream failed on hw. It reports whether the hardware that
// the owner and other nodes see has changed.
func (m *Manager) cardFailed(hw core.HWAccel, stream string, gone bool) bool {
	if cardsAreNeverSetAside || m == nil || hw.Name == "" || hw.Name == AccelNone {
		return false
	}
	if owner := m.opts.hardwareSource; owner != nil {
		// Both use the same card. The owner of the facts judges it.
		if owner.cardFailed(hw, stream, gone) {
			go owner.notifyChange()
		}
		if owner.isAside(hw) {
			return m.setCardAside(hw)
		}
		_, changed := m.refreshHardwareHealth()
		return changed
	}
	route, now := routeFor(hw), m.now()
	m.mu.Lock()
	first, before := m.hwSuspect[route]
	second := before && first.stream != stream && now.Sub(first.at) <= suspectWindow
	if !gone && !second {
		if m.hwSuspect == nil {
			m.hwSuspect = make(map[hardwareRoute]cardFault)
		}
		m.hwSuspect[route] = cardFault{stream, now}
		m.hwDoubt.Store(true)
		m.mu.Unlock()
		_, changed := m.refreshHardwareHealth()
		return changed
	}
	m.mu.Unlock()
	return m.setCardAside(hw)
}

func (m *Manager) isAside(hw core.HWAccel) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, aside := m.hwAside[routeFor(hw)]
	return aside
}

// setCardAside takes hw from everybody until it works again.
func (m *Manager) setCardAside(hw core.HWAccel) bool {
	if cardsAreNeverSetAside || m == nil || hw.Name == "" || hw.Name == AccelNone {
		return false
	}
	prev := m.workingHardwareEncoder()
	route, now := routeFor(hw), m.now()
	m.mu.Lock()
	delete(m.hwSuspect, route)
	if m.hwFailed == nil {
		m.hwFailed = make(map[hardwareRoute]time.Time)
	}
	m.hwFailed[route] = now.Add(hardwareHealthCooldown)
	if _, already := m.hwAside[route]; !already && !m.closed {
		wait := asideFirst
		if last, before := m.hwLastAside[route]; before && now.Sub(last) < asideSoon {
			wait = hardwareHealthCooldown
		}
		if m.hwAside == nil {
			m.hwAside, m.hwLastAside = make(map[hardwareRoute]cardAside), make(map[hardwareRoute]time.Time)
		}
		m.hwAside[route], m.hwLastAside[route] = cardAside{since: now, ask: now.Add(wait)}, now
		if m.opts.hardwareCachePath != "" && slices.ContainsFunc(m.currentHardware().devices(), func(st *hardwareState) bool { return routeFor(st.hw) == route }) {
			if m.hwWhole == nil {
				m.hwWhole, m.hwWholeKeys = m.currentHardware(), m.hardwareKeys.Load()
			}
			m.hardwareKeys.Store(nil)
			m.state.Store(m.hwWhole.without(m.hwAside))
		}
		if m.log != nil {
			m.log.Warn("Graphics processor set aside for everyone; it is tested again soon", "hwaccel", hw.Name, "device", hw.Device, "testIn", wait)
		}
	}
	m.hwDoubt.Store(true)
	m.mu.Unlock()
	next, tracked := m.refreshHardwareHealth()
	return prev != next || tracked
}

// RecordHardwareFailure sets hw aside for everybody and tells the callbacks of
// OnChange if no working hardware encoder is left.
func (m *Manager) RecordHardwareFailure(hw core.HWAccel) {
	if m.setCardAside(hw) {
		m.notifyChange()
	}
}

// cardWorks notes a finished piece from hw. It clears a suspicion, and a card that was
// set aside is back: a stream that still runs on it is the best test.
func (m *Manager) cardWorks(hw core.HWAccel) {
	if m == nil || hw.Name == "" || hw.Name == AccelNone {
		return
	}
	if owner := m.opts.hardwareSource; owner != nil {
		owner.cardWorks(hw)
	}
	if !m.hwDoubt.Load() {
		return
	}
	m.mu.Lock()
	delete(m.hwSuspect, routeFor(hw))
	aside, out := m.hwAside[routeFor(hw)]
	m.hwDoubt.Store(len(m.hwSuspect)+len(m.hwAside) > 0)
	m.mu.Unlock()
	if out && m.now().Sub(aside.since) >= asideSettle {
		go m.cardBack(hw)
	}
}

// cardBack gives everybody a card again, with all that was known about it.
func (m *Manager) cardBack(hw core.HWAccel) {
	prev, route := m.workingHardwareEncoder(), routeFor(hw)
	m.mu.Lock()
	_, out := m.hwAside[route]
	delete(m.hwAside, route)
	delete(m.hwFailed, route)
	delete(m.hwSuspect, route)
	m.hwDoubt.Store(len(m.hwSuspect)+len(m.hwAside) > 0)
	if whole := m.hwWhole; whole != nil && out && !m.closed {
		if len(m.hwAside) > 0 {
			m.state.Store(whole.without(m.hwAside))
		} else {
			m.state.Store(whole)
			m.hardwareKeys.Store(m.hwWholeKeys)
			m.hwWhole, m.hwWholeKeys = nil, nil
		}
	}
	m.mu.Unlock()
	if out && m.log != nil {
		m.log.Info("Graphics processor works again", "hwaccel", hw.Name, "device", hw.Device)
	}
	if next, tracked := m.refreshHardwareHealth(); out || prev != next || tracked {
		m.notifyChange()
	}
}

// forgetAsideLocked ends every set-aside, because new facts replace the old ones.
// It returns the state with all cards, which nobody can get back to.
func (m *Manager) forgetAsideLocked() *hardwareState {
	whole := m.hwWhole
	m.hwWhole, m.hwWholeKeys = nil, nil
	clear(m.hwAside)
	clear(m.hwSuspect)
	m.hwDoubt.Store(false)
	return whole
}

func (m *Manager) asideMissingLocked(next *hardwareState) bool {
	if m.hwWhole == nil {
		return false
	}
	for route := range m.hwAside {
		if !slices.ContainsFunc(next.devices(), func(st *hardwareState) bool { return routeFor(st.hw) == route }) {
			return true
		}
	}
	return false
}

// storeHardwareKeysLocked publishes keys, or keeps them for the return of a card.
func (m *Manager) storeHardwareKeysLocked(keys *hardwareInputKeys) {
	if m.hwWhole != nil {
		m.hwWholeKeys = keys
		return
	}
	m.hardwareKeys.Store(keys)
}

// without is st as long as cards are set aside. The others keep all that is known.
func (st *hardwareState) without(aside map[hardwareRoute]cardAside) *hardwareState {
	var left []*hardwareState
	reason := ""
	for _, card := range st.devices() {
		if _, out := aside[routeFor(card.hw)]; out {
			if reason == "" {
				reason = cardUnavailable(card.hw.Name)
			}
		} else if card.hw.Name != "" && card.hw.Name != AccelNone {
			left = append(left, card)
		}
	}
	if len(left) == 0 {
		return st.processorOnly(reason)
	}
	next := *left[0]
	next.configuredEncoderFamily, next.reason, next.detectErr = st.configuredEncoderFamily, st.reason, st.detectErr
	next.videoEncoderUnavailable, next.unsettled = st.videoEncoderUnavailable, st.unsettled
	next.alternatives = left[1:]
	return &next
}

// processorOnly is st without any card. reason tells the owner why, when a card
// is to blame.
func (st *hardwareState) processorOnly(reason string) *hardwareState {
	return &hardwareState{ffmpeg: st.ffmpeg, ffprobe: st.ffprobe, doviTool: st.doviTool, version: st.version,
		hw: core.HWAccel{Name: AccelNone, Encoders: st.feat.processorEncoders()}, reason: reason, feat: st.feat.withoutHardwareFilters(), pending: true}
}

// askCardAside tests one card that has waited long enough. It runs beside viewers and
// takes only the room of its small picture.
func (m *Manager) askCardAside(w *hwDetectWorker) {
	m.mu.Lock()
	whole, now := m.hwWhole, m.now()
	due := maps.Clone(m.hwAside)
	m.mu.Unlock()
	if aside := whole != nil; aside != w.cardAside {
		// The stored result doesn't count for a start in the meantime. Once the
		// card is back it is written again.
		w.cardAside = aside
		if aside && w.savedKey != "" {
			m.invalidateHardwareCache(w.savedKey)
		} else {
			w.savedKey = ""
		}
	}
	if whole == nil {
		return
	}
	for _, card := range whole.devices() {
		route := routeFor(card.hw)
		aside, out := due[route]
		if !out || now.Before(aside.ask) {
			continue
		}
		err := m.testCard(w.ctx, card)
		if w.ctx.Err() != nil {
			return
		}
		if err == nil {
			m.cardBack(card.hw)
			return
		}
		wait := hardwareHealthCooldown
		if errors.Is(err, errHardwareCapacity) {
			wait = asideBusy
		} else {
			m.log.Info("Graphics processor still fails its test", "hwaccel", card.hw.Name, "device", card.hw.Device, "err", err)
		}
		m.mu.Lock()
		if aside, out := m.hwAside[route]; out {
			aside.ask = m.now().Add(wait)
			m.hwAside[route] = aside
			m.hwFailed[route] = aside.ask
		}
		m.mu.Unlock()
		return
	}
}

func (m *Manager) testCard(ctx context.Context, card *hardwareState) error {
	hw := card.hw
	if len(hw.Encoders) == 0 {
		return errors.New("transcode: the card has no encoder")
	}
	encoder, room := hw.Encoders[0], hardwareLoad{width: 320, height: 240}
	var args []string
	switch hw.Name {
	case AccelVAAPI:
		rate := hw.VAAPIBitrateRC[encoder]
		if rate == "" {
			rate = "VBR"
		}
		args = vaapiRCProbeArgs(encoder, vaapiDevice(hw), rate, false, false)
	case AccelQSV:
		mode := qsvVBR
		if modes := hw.QSVBitrateModes[encoder]; len(modes) > 0 {
			mode = modes[0]
		}
		args, room = qsvProbeArgs(hw.Device, encoder, mode), hardwareLoad{width: 1280, height: 720}
	default:
		args = testEncodeArgs(hw.Name, encoder)
		if hw.Device != "" {
			args = slices.Insert(args, len(args)-3, "-gpu", hw.Device)
		}
	}
	detector := hwDetector{runner: m.runner, ffmpeg: card.ffmpeg, goos: card.feat.goos, log: m.log, background: true, room: room}
	return detector.testRun(context.WithValue(ctx, besideViewersKey{}, true), args)
}
