package livetv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// An input is opened at its provider at most once in openingGap, and once
// openingBurst openings in a row have brought no picture at most once in
// openingRest. A provider that answered "too many connections" with status 200
// was opened a thousand times a second: ffmpeg asks again as soon as an answer
// ends. Accounts are locked for that. So this counts every opening, whoever
// asks for it and whatever comes back, at the one place they all pass. It
// holds over the end of a channel: players open it again by themselves.
const (
	openingGap   = 2 * time.Second
	openingRest  = 15 * time.Second
	openingBurst = 5
	// openingWait is how long an early request is held; one that would wait
	// longer is refused here and the provider does not hear of it.
	openingWait = openingGap
	// openingPlays is how long a stream delivers before its openings count
	// from the start again.
	openingPlays = 4 * time.Second
	// openingForget is how long without an opening makes an input as new.
	openingForget = time.Minute
)

// openingDoor counts the openings of each input that brought no picture.
type openingDoor struct {
	mu     sync.Mutex
	inputs map[string]*openings
}

type openings struct {
	failed int // openings in a row that have not brought a picture
	last   time.Time
	why    error // what the provider answered last
}

// earlyOpeningError refuses an opening that would come too soon.
type earlyOpeningError struct {
	until time.Time
	why   error
}

func (e *earlyOpeningError) Error() string {
	return "live input opened too often without a picture: " + e.why.Error()
}

// Unwrap is what the provider answered last, with the time left to wait.
func (e *earlyOpeningError) Unwrap() error {
	last := *Diagnose("upstream_headers", e.why)
	last.RetryAfter, last.early = max(time.Until(e.until), time.Second), true
	return &last
}

// enter waits until key may be opened and counts the opening.
func (d *openingDoor) enter(ctx context.Context, key string) error {
	now := time.Now()
	d.mu.Lock()
	for k, o := range d.inputs {
		if now.Sub(o.last) > openingForget {
			delete(d.inputs, k)
		}
	}
	o := d.inputs[key]
	if o == nil {
		o = &openings{why: core.ErrNotAvailable}
		if d.inputs == nil {
			d.inputs = map[string]*openings{}
		}
		d.inputs[key] = o
	}
	at := now
	switch {
	case o.failed == 0:
	case o.failed < openingBurst:
		at = o.last.Add(openingGap)
	default:
		at = o.last.Add(openingRest)
	}
	wait := at.Sub(now)
	if deadline, ok := ctx.Deadline(); wait > openingWait || wait > 0 && ok && at.After(deadline) {
		err := &earlyOpeningError{until: at, why: o.why}
		d.mu.Unlock()
		return err
	}
	previous := o.last
	o.failed++
	o.last = now.Add(max(wait, 0))
	mine := o.last
	d.mu.Unlock()
	if wait > 0 && !sleepCtx(ctx, wait) {
		d.mu.Lock()
		if o.failed--; o.last.Equal(mine) {
			o.last = previous
		}
		d.mu.Unlock()
		return ctx.Err()
	}
	return nil
}

// failed notes what the provider answered instead of a picture.
func (d *openingDoor) failed(key string, why error) {
	d.mu.Lock()
	if o := d.inputs[key]; o != nil && why != nil {
		o.why = why
	}
	d.mu.Unlock()
}

// again takes the last opening back: it went to a remembered address that no
// longer holds, and the provider itself is asked now.
func (d *openingDoor) again(key string) {
	d.mu.Lock()
	if o := d.inputs[key]; o != nil && o.failed > 0 {
		o.failed--
		o.last = time.Time{}
	}
	d.mu.Unlock()
}

// plays lets the next opening of key come at once.
func (d *openingDoor) plays(key string) {
	d.mu.Lock()
	delete(d.inputs, key)
	d.mu.Unlock()
}

// opens reports whether raw is the input itself. The playlists, keys and
// pieces an input names are read again and again and are no openings.
func (g *inputGrant) opens(raw string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	root := g.resources["0"]
	return !g.finite && (len(g.resources) < 2 || root != nil && root.url == raw)
}

// openingKey names the input a request opens: the channel's input on one
// login, or one playlist of it.
func (g *inputGrant) openingKey(raw string) string {
	key := g.histChannel + "\x00" + g.histSrc.ID
	if g.login != nil {
		key += "\x00" + g.login.accountID
	}
	if h := g.hlsIfAny(); h != nil || g.histSrc.ID == "" {
		key += "\x00" + raw
	}
	return key
}

// openingBody watches what an opening brings.
type openingBody struct {
	io.ReadCloser
	door   *openingDoor
	key    string
	opened time.Time
	data   time.Time // when media last came, or the answer
	begun  bool
	done   bool // it plays, or it is no stream that is opened again and again
	ended  bool // by the provider, or it sent text
}

func (b *openingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if b.done {
		return n, err
	}
	now := time.Now()
	if n > 0 && !b.begun {
		b.begun = true
		head := trimManifestHead(p[:n])
		if len(head) == 0 || head[0] == '#' || head[0] == '<' || n > 1 && p[0] == 0x1f && p[1] == 0x8b {
			// A playlist is read again all the time. An error page is no
			// playlist and is refused where it is read (textAnswer).
			b.done = textAnswer(p[:n]) == nil
		} else if why := textAnswer(p[:n]); why != nil {
			b.door.failed(b.key, why)
			b.ended = true
			return n, err
		}
	}
	if n > 0 {
		b.data = now
	}
	b.ended = b.ended || err != nil
	if n > 0 && !b.ended && now.Sub(b.opened) >= openingPlays {
		b.done = true
	}
	if b.done {
		b.door.plays(b.key)
	}
	return n, err
}

// Close by a reader that has had enough says nothing against an input that has
// not been silent.
func (b *openingBody) Close() error {
	if !b.done && !b.ended && time.Since(b.data) < time.Second {
		b.door.plays(b.key)
	}
	return b.ReadCloser.Close()
}

// textAnswer is the refusal in an answer of plain text or a web page where a
// stream or a playlist was asked for; nil for anything else. The first bytes
// of a stream may look like text, so a very short head proves nothing, nor
// does one that begins like a transport stream.
func textAnswer(head []byte) error {
	trimmed := trimManifestHead(head)
	if len(head) < 8 || head[0] == 0x47 && len(head) <= tsPacket || bytes.HasPrefix(trimmed, []byte("#EXTM3U")) || bytes.HasPrefix(trimmed, []byte("<?xml")) || bytes.HasPrefix(trimmed, []byte("<MPD")) ||
		len(trimmed) < 7 && len(trimmed) > 0 && (trimmed[0] == '#' || trimmed[0] == '<') ||
		!strings.HasPrefix(http.DetectContentType(head), "text/") || len(trimmed) == 0 {
		return nil
	}
	words := strings.Join(strings.Fields(string(head[:min(len(head), 160)])), " ")
	return &TuneError{Code: "provider_rate_limited", Stage: "upstream_headers", UpstreamStatus: http.StatusOK, cause: core.ErrNotAvailable,
		ownerCause: fmt.Errorf("the provider answered with text instead of a stream: %q", words)}
}

// refusedInText reports whether a start failed on such an answer.
func refusedInText(err error) bool {
	var tune *TuneError
	return errors.As(err, &tune) && tune.Code == "provider_rate_limited" && tune.UpstreamStatus == http.StatusOK && !tune.early
}

// waitForOpening holds a caller until its input may be opened again.
func waitForOpening(ctx context.Context, err error) bool {
	var early *earlyOpeningError
	return errors.As(err, &early) && sleepCtx(ctx, time.Until(early.until))
}
