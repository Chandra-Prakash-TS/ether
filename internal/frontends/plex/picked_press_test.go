package plex

import (
	"cmp"
	"context"
	"encoding/xml"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// quietListener takes no connections. One on a real socket stops the clock of a bubble.
type quietListener struct{ closed chan struct{} }

func (l quietListener) Accept() (net.Conn, error) { <-l.closed; return nil, net.ErrClosed }
func (l quietListener) Addr() net.Addr            { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1} }
func (l quietListener) Close() error              { close(l.closed); return nil }

// readyCopies says of the named copies that they are at hand.
type readyCopies struct {
	listedCopies
	ready map[string]bool
}

func (v readyCopies) VersionSlots(ctx context.Context, req core.ResolveRequest, max int, labels bool) ([]core.ReleaseVariant, error) {
	rows, err := v.listedCopies.VersionSlots(ctx, req, max, labels)
	return v.mark(rows), err
}

func (v readyCopies) ReleaseChoices(ctx context.Context, req core.ResolveRequest, live bool) ([]core.ReleaseVariant, error) {
	rows, err := v.listedCopies.ReleaseChoices(ctx, req, live)
	return v.mark(rows), err
}

func (v readyCopies) mark(rows []core.ReleaseVariant) []core.ReleaseVariant {
	for i := range rows {
		rows[i].Availability = core.VersionFetch
		if v.ready[rows[i].Release.ID] {
			rows[i].Availability = core.VersionCached
		}
	}
	return rows
}

// slowEngine opens some copies never and others in many small pieces.
type slowEngine struct {
	issue94Engine
	hangs, slow map[string]bool
	asleep      map[string]bool // own files on a disk that has to wake up first
	links       map[string]bool // a debrid service takes its time to name the address
}

func (e slowEngine) Open(ctx context.Context, id string, nzb []byte) (core.MediaSource, error) {
	if e.hangs[id] {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if e.asleep[id] {
		return core.RunLocalStartupIO(ctx, nil, nil, func() (core.MediaSource, error) {
			time.Sleep(12 * time.Second)
			return e.issue94Engine.Open(ctx, id, nzb)
		})
	}
	if e.links[id] {
		time.Sleep(2500 * time.Millisecond)
	}
	for range 12 {
		if !e.slow[id] {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
			if p := core.SourceProgressFrom(ctx); p != nil {
				p.Received(1000)
			}
		}
	}
	return e.issue94Engine.Open(ctx, id, nzb)
}

// No press ends in an error, or takes longer than an ordinary first play may (5 s from
// the press, the queue included), while a good copy lies ready. A picked copy that
// delivers keeps its time, and with nothing ready it has all of it.
func TestAPressIsNeverSlowerThanAFirstPlayWhileACopyLiesReady(t *testing.T) {
	const firstPlay = 5 * time.Second
	auto := mobileSlotRelease("uhd-auto", "Fjord.Harbor.1999.2160p.UHD.BluRay.REMUX.DV.HEVC.DTS-HD.MA.5.1-AAA", 57)
	cut := mobileSlotRelease("uhd-cut", "Fjord.Harbor.1999.Directors.Cut.2160p.UHD.BluRay.REMUX.DV.HEVC.TrueHD.7.1-BBB", 66)
	cut2 := mobileSlotRelease("uhd-cut2", "Fjord.Harbor.1999.Directors.Cut.2160p.UHD.BluRay.REMUX.DV.HEVC.TrueHD.7.1-CCC", 65)
	theatrical := mobileSlotRelease("uhd-theatrical", "Fjord.Harbor.1999.Theatrical.Cut.PROPER.2160p.UHD.BluRay.REMUX.DV.HEVC.DTS-HD.MA.5.1-DDD", 67)
	hd := mobileSlotRelease("hd", "Fjord.Harbor.1999.1080p.BluRay.H.264.DDP5.1-EEE", 12)
	broken := map[string]error{"uhd-cut": core.ErrArticleMissing, "uhd-cut2": core.ErrArticleMissing, "uhd-theatrical": core.ErrArticleMissing}
	cuts := map[string]bool{"uhd-cut": true, "uhd-cut2": true, "uhd-theatrical": true}
	isAuto := map[string]bool{"uhd-auto": true}
	for _, tc := range []struct {
		name               string
		dead               map[string]error
		hangs, slow, ready map[string]bool
		asleep, links      map[string]bool
		mute               map[string]bool // they open and then send nothing
		plays              string          // "": what was picked
		atLeast, notAfter  time.Duration
	}{
		{"healthy", nil, nil, nil, isAuto, nil, nil, nil, "", 0, firstPlay},
		{"all the cuts are broken", broken, nil, nil, isAuto, nil, nil, nil, "uhd-auto", 0, firstPlay},
		{"all the cuts hang", nil, cuts, nil, isAuto, nil, nil, nil, "uhd-auto", 0, firstPlay},
		{"one is broken and the next ones hang", map[string]error{"uhd-cut": core.ErrArticleMissing}, cuts, nil, isAuto, nil, nil, nil, "uhd-auto", 0, firstPlay},
		{"only a smaller picture is ready", map[string]error{"uhd-auto": core.ErrArticleMissing}, cuts, nil, map[string]bool{"hd": true}, nil, nil, nil, "hd", 0, firstPlay},
		{"it delivers slowly", nil, nil, cuts, isAuto, nil, nil, nil, "", firstPlay, pickedVersionWait},
		{"nothing is known to be ready", nil, cuts, nil, nil, nil, nil, nil, "uhd-auto", 0, 20 * time.Second},
		{"its disk sleeps", nil, nil, nil, isAuto, cuts, nil, nil, "", 12 * time.Second, 15 * time.Second},
		{"its disk sleeps and nothing is known to be ready", nil, nil, nil, nil, cuts, nil, nil, "", 12 * time.Second, 15 * time.Second},
		{"a debrid service is slow with the link", nil, nil, nil, isAuto, nil, cuts, nil, "", 2 * time.Second, 7 * time.Second},
		{"all the cuts open and send nothing", nil, nil, nil, isAuto, nil, nil, cuts, "uhd-auto", 0, firstPlay},
	} {
		for row, picked := range map[string]string{"version": "uhd-cut2", "file": "uhd-cut"} {
			for _, queue := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/queue %t", tc.name, row, queue), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						cfg := config.Defaults(t.TempDir())
						cfg.Cache.DisableSpeculation = true
						cfg.Cache.DetailWarmup = "off"
						rs := resolver.New(&deadIndexer{&issue94Indexer{[]core.Release{auto, cut, cut2, theatrical, hd}}, tc.dead, nil}, nil, nil, cfg, resolver.Options{})
						f := newFixture(func(d *testServerDeps) {
							setDepsConfig(d, func() config.Config { return cfg })
							d.DisableEnrichment = true
						})
						tr := &issue94Transcoder{newFakeTranscoder(core.Decision{})}
						mgr, err := playback.New(playback.Deps{State: f.state, Catalog: f.catalog, Resolver: rs, Engine: slowEngine{hangs: tc.hangs, slow: tc.slow, asleep: tc.asleep, links: tc.links}, Transcoder: tr,
							SelectProfile: func(c core.ClientCaps, u *core.User, _ string) core.QualityProfile { return rs.ProfileFor(c, u) },
							NativeProbe: func(ctx context.Context, source core.MediaSource) (*core.MediaInfo, error) {
								if tc.mute[source.ReleaseID()] {
									<-ctx.Done()
									return nil, ctx.Err()
								}
								if tc.links[source.ReleaseID()] {
									select {
									case <-ctx.Done():
										return nil, ctx.Err()
									case <-time.After(2 * time.Second):
									}
								}
								return mobileSlotProbe(source.ReleaseID()), nil
							},
						}, cfg, playback.Options{DataDir: t.TempDir(), SessionSurface: func(string) string { return "" },
							Listen: func(string, string) (net.Listener, error) { return quietListener{make(chan struct{})}, nil }})
						if err != nil {
							t.Fatal(err)
						}
						defer func() {
							f.broker.Close(context.Background())
							f.srv.Close()
							mgr.Close()
							rs.Close()
							time.Sleep(time.Minute) // for what ends with its next tick
						}()
						f.srv.setPlayback(mgr)
						f.srv.setTranscoder(tr)
						f.srv.setVariants(readyCopies{listedCopies{testEditions{src: plezySlotVariants{rs, mgr}}, rs}, tc.ready})
						f.srv.setTestPolicy(testReleaseChoicePolicy{})
						key := fightClub.Key
						title, err := f.catalog.Get(t.Context(), key)
						if err != nil {
							t.Fatal(err)
						}
						if done := rs.RefillSearchCache(title); done != nil {
							<-done
						}
						path := "/library/metadata/" + key.String()
						headers := []string{"X-Plex-Product", "Plex for Apple TV", "X-Plex-Client-Identifier", "viewer-app", "X-Plex-Platform", "tvOS"}
						rec := f.get(t, path+"?checkFiles=1&includeStreams=1", headers...)
						var body struct {
							Media []mobileSlotMedia `xml:"Video>Media"`
						}
						if err := xml.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
							t.Fatalf("detail HTTP %d: %v", rec.Code, err)
						}
						rows := f.srv.playIDs.pinned(playIdentityKey{userID: ownerUser.ID, clientID: "viewer-app", key: key}, false, f.srv.now()).variants
						index := -1
						for i, r := range rows {
							if r.Release.ID == picked && isReleaseChoice(r.ID) == (row == "file") {
								index = i
							}
						}
						if index < 1 {
							for i, r := range rows {
								t.Logf("row %d: %s, file %s, %s", i, r.ID, r.Release.ID, r.Availability)
							}
							t.Fatal("no such row")
						}

						for press := range 2 {
							pressed := time.Now()
							if queue {
								uri := url.QueryEscape("server://" + f.srv.identity().MachineIdentifier + "/com.plexapp.plugins.library" + path)
								f.request(t, http.MethodPost, "/playQueues?type=video&mediaIndex="+strconv.Itoa(index)+"&uri="+uri, headerMap(headers...))
							}
							rec = f.get(t, "/video/:/transcode/universal/decision?"+url.Values{"path": {path}, "mediaIndex": {strconv.Itoa(index)}, "partIndex": {"0"},
								"session": {fmt.Sprintf("press-%d", press)}, "protocol": {"hls"}, "directPlay": {"1"}, "directStream": {"1"}}.Encode(), headers...)
							took := time.Since(pressed)
							ps, ok := mgr.SessionFor(ownerUser.ID, "viewer-app", key)
							if !ok || rec.Code >= 400 || strings.Contains(rec.Body.String(), fmt.Sprintf(`generalDecisionCode="%d"`, codeGeneralError)) {
								t.Fatalf("press %d: nothing plays after %s: HTTP %d %.300s", press, took, rec.Code, rec.Body.String())
							}
							want := cmp.Or(tc.plays, picked)
							if got := ps.Resolution.Release.ID; got != want || took < tc.atLeast || took > tc.notAfter {
								t.Errorf("press %d: plays %s after %s, want %s after %s to %s", press, got, took, want, tc.atLeast, tc.notAfter)
							}
							mgr.Stop(ps.ID)
							time.Sleep(30 * time.Second)
						}
					})
				})
			}
		}
	}
}
