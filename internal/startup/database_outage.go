package startup

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const databaseUnavailableMessage = "Ether can't reach its database. Ether will keep trying."

// DatabaseOutage tracks the current period of database connectivity. The
// monitor cancels requests still waiting for their first response on loss of
// connectivity. Already-started responses keep their original lifetime.
//
// What somebody saves is neither refused nor cancelled at once (see saves): it waits
// saveWait for the database to come back, for a short halt is no reason to lose it.
type DatabaseOutage struct {
	online atomic.Pointer[databaseOnline]
	back   atomic.Pointer[databaseBack] // the end of the present outage, or of the last one
	kept   atomic.Int64                 // the saves that wait
}

type databaseBack struct {
	ch   chan struct{}
	once sync.Once
}

// saveWait is how long a save waits for a database that is out of reach. Its app has
// not given up by then.
const saveWait = 15 * time.Second

// savesKept is how many saves wait at a time. One above it is refused at once.
const savesKept = 256

// saves reports whether a request stores something. Plex's apps do that with GET, too.
func saves(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet:
		return repeatable(r) || r.URL.Path == "/:/scrobble" || r.URL.Path == "/:/unscrobble" || r.URL.Path == "/:/rate"
	case http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

// repeatable reports a save that may be done twice: the position of a play.
func repeatable(r *http.Request) bool {
	return r.Method == http.MethodGet && (r.URL.Path == "/:/timeline" || r.URL.Path == "/:/progress")
}

// await keeps a save until the database is back, for saveWait at most, and reports
// whether it is.
func (d *DatabaseOutage) await(ctx context.Context, wait time.Duration) bool {
	if !d.Down() {
		return true
	}
	defer d.kept.Add(-1)
	if d.kept.Add(1) > savesKept {
		return false
	}
	limit := time.NewTimer(wait)
	defer limit.Stop()
	for d.Down() {
		back := d.back.Load()
		if back == nil {
			return false
		}
		select {
		case <-back.ch:
		case <-limit.C:
			return !d.Down()
		case <-ctx.Done():
			return false
		}
	}
	return true
}

type databaseOnline struct {
	context.Context
	cancel context.CancelFunc
}

func NewDatabaseOutage() *DatabaseOutage {
	d := &DatabaseOutage{}
	d.SetReachable(true)
	return d
}

// SetReachable is called by the single database monitor.
func (d *DatabaseOutage) SetReachable(reachable bool) {
	if reachable {
		if d.online.Load() == nil {
			ctx, cancel := context.WithCancel(context.Background())
			d.online.Store(&databaseOnline{Context: ctx, cancel: cancel})
			if back := d.back.Load(); back != nil {
				back.once.Do(func() { close(back.ch) })
			}
		}
	} else if d.online.Load() != nil {
		d.back.Store(&databaseBack{ch: make(chan struct{})}) // before anybody sees the outage
		d.online.Swap(nil).cancel()
	}
}

func (d *DatabaseOutage) Down() bool {
	return d != nil && d.online.Load() == nil
}

func (d *DatabaseOutage) Serve(next http.Handler, w http.ResponseWriter, r *http.Request) {
	if d == nil {
		next.ServeHTTP(w, r)
		return
	}
	consoleAPI := strings.HasPrefix(r.URL.Path, "/ether/api/")
	save := saves(r)
	if save {
		d.await(r.Context(), saveWait)
	}
	for again := repeatable(r); ; again = false {
		online := d.online.Load()
		if online == nil {
			writeDatabaseUnavailable(w, consoleAPI)
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		lost := cancel
		if save {
			lost = func() {
				if !d.await(ctx, saveWait) {
					cancel()
				}
			}
		}
		stop := context.AfterFunc(online, lost)
		response := &databaseResponse{ResponseWriter: w, online: online, stop: stop, consoleAPI: consoleAPI, save: save, again: again}
		next.ServeHTTP(response, r.WithContext(ctx))
		stop()
		cancel()
		if response.repeat && r.Context().Err() == nil {
			d.await(r.Context(), saveWait)
			continue
		}
		if !response.started && online.Err() != nil {
			response.WriteHeader(http.StatusServiceUnavailable)
		}
		return
	}
}

func writeDatabaseUnavailable(w http.ResponseWriter, consoleAPI bool) {
	w.Header().Set("Retry-After", "2")
	w.Header().Set("Cache-Control", "no-store")
	if consoleAPI {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{
			"code": "starting", "message": databaseUnavailableMessage, "phase": string(PhaseWaitingDatabase),
		}})
		return
	}
	http.Error(w, databaseUnavailableMessage, http.StatusServiceUnavailable)
}

type databaseResponse struct {
	http.ResponseWriter
	online     *databaseOnline
	stop       func() bool
	started    bool
	rejected   bool
	consoleAPI bool
	save       bool
	again      bool // the request may be done once more
	repeat     bool // and is to be: the outage made it fail
}

func (w *databaseResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *databaseResponse) WriteHeader(code int) {
	if w.started {
		return
	}
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols && w.online.Err() == nil {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.started = true
	w.stop()
	if w.online.Err() != nil && !(w.save && code < http.StatusBadRequest) {
		w.rejected = true
		clear(w.Header())
		if w.repeat = w.again; w.repeat {
			return
		}
		writeDatabaseUnavailable(w.ResponseWriter, w.consoleAPI)
		return
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *databaseResponse) Write(p []byte) (int, error) {
	if !w.started {
		w.WriteHeader(http.StatusOK)
	}
	if w.rejected {
		return 0, context.Canceled
	}
	return w.ResponseWriter.Write(p)
}

func (w *databaseResponse) Flush() {
	_ = w.FlushError()
}

func (w *databaseResponse) FlushError() error {
	if !w.started {
		w.WriteHeader(http.StatusOK)
	}
	if w.rejected {
		return context.Canceled
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *databaseResponse) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.stop()
	if w.online.Err() != nil {
		return nil, nil, context.Canceled
	}
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	w.started = err == nil
	return conn, rw, err
}
