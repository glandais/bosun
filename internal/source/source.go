// Package source talks to one Docker daemon per host (local socket or SSH)
// and turns its containers' logs into model.Event values.
//
// Owner: A.
//
// Docker access is strictly READ-ONLY: ping, version, container list and
// inspect, logs and events. Nothing in this package may create, start, stop,
// remove, exec into or prune anything.
//
// Layers:
//   - forward.go: the main SSH transport, one "ssh -N -L" process per host
//     forwarding the remote Docker socket to a private local unix socket,
//     so that every HTTP connection of a host shares one SSH connection.
//   - ssh.go: the fallback SSH transport, an in-repo dialer that runs
//     "ssh [-p port] -- [user@]host docker system dial-stdio" per HTTP
//     connection and exposes the process pipes as a net.Conn.
//     (github.com/docker/cli/cli/connhelper is deliberately not used: it
//     drags the whole docker/cli module tree.)
//   - daemon.go: Daemon, a thin wrapper around the moby client for one host
//     (connect + API version negotiation, list, logs, events).
//   - source.go: Run, the long-running per-host loop (backlog, follow,
//     events, reconnect with backoff) built on Daemon and model.Cursor, and
//     List for "bosun ls". The owner may move Run's internals to more files.
//   - backoff.go: retry delays.
package source

import (
	"context"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moby/moby/api/types/events"

	"github.com/glandais/bosun/internal/model"
)

// Default values used when the corresponding Options field is zero.
const (
	DefaultConnectTimeout = 15 * time.Second
	DefaultMinBackoff     = 1 * time.Second
	DefaultMaxBackoff     = 30 * time.Second
)

// MatchFunc selects the containers to follow. It must be safe for concurrent
// use (filter.Matcher.Match is). A nil MatchFunc selects every container.
type MatchFunc func(*model.Container) bool

// Options configures Run.
type Options struct {
	// Match selects the containers to follow. nil = all.
	Match MatchFunc
	// Since is the start of the startup backlog window (T0 - --since).
	Since time.Time
	// Until is T0, the end of the startup backlog window, captured once by
	// the caller and identical for every host.
	Until time.Time
	// Follow keeps following after the backlog (false for --no-follow).
	Follow bool
	// ConnectTimeout bounds connecting + the first ping/negotiation of a
	// host. 0 = DefaultConnectTimeout.
	ConnectTimeout time.Duration
	// MinBackoff / MaxBackoff bound the reconnect delay (doubling, with
	// jitter, reset after a successful connection). 0 = defaults.
	MinBackoff, MaxBackoff time.Duration
}

// Run reads the logs of every matching container of host and sends them, as
// model.Event values, to out. It is meant to run in its own goroutine, one
// per host, all hosts sharing the same out channel.
//
// Channel ownership: out belongs to the caller. Run never closes it. Every
// send on out is done in a select with <-ctx.Done(), so Run cannot block
// forever once ctx is cancelled. The caller closes out after every Run has
// returned.
//
// Event contract (all events carry Host = host.Name):
//   - EventHostUp after each successful connection (initial and recovery).
//   - EventHostDown once per outage, with the error (ssh failure,
//     permission denied on the socket, API error, broken events stream...).
//   - EventContainerStart before the first EventEntry of a container, and
//     again after an EventContainerStop if the same container is followed
//     again (restart). The *model.Container pointer is created once per
//     container ID and reused for all its events and entries during Run.
//   - EventEntry for each log line. The entries of one container are sent
//     in the order the daemon returned them, from a single goroutine at a
//     time (one active log request per container).
//   - EventContainerStop when the container's follow stream ends because the
//     container stopped / died / was removed (not on host outage: then the
//     container stays "started" and resumes after reconnection), or because
//     its logs cannot be read (after the EventWarning).
//   - EventWarning for per-container problems that do not affect the host
//     (e.g. log driver without read support); such a container is not
//     retried until its next start event.
//   - EventBacklogDone exactly once, after every Backlog entry of this host:
//     after the backlog requests of all initially matching containers have
//     completed (successfully or not), or right after the initial
//     EventHostDown when the host is unreachable at startup.
//
// Log requests (always stdout=1, stderr=1, timestamps=1; since/until sent
// with model.APITime for nanosecond precision):
//   - containers running at startup: backlog (since=opts.Since,
//     until=opts.Until, follow=0), entries tagged Backlog=true; then, if
//     opts.Follow, follow (since=Cursor.Begin() if ok else opts.Since,
//     follow=1), entries tagged Backlog=false.
//   - containers started later (events "start"), or found when re-listing
//     after a reconnect: follow only, since=Cursor.Begin() if the
//     container was seen before, else the daemon time of the start event,
//     else (re-list) the most recent daemon timestamp observed on this host
//     before the outage, else opts.Until.
//   - every line goes through the container's model.Cursor (one per
//     container ID, kept for the whole Run) before being sent; a line
//     rejected by Cursor.Admit is not sent.
//
// Discovery while following: subscribe to the events stream (type=container,
// events start/die/destroy) BEFORE listing containers so that nothing
// starting in between is missed; a start for an already followed container
// is ignored. Only running containers are followed; Match is applied to
// every candidate.
//
// Return value: with opts.Follow=false, Run returns after EventBacklogDone:
// nil when the host was reached (even if some containers failed, reported as
// warnings), else the connection error. With opts.Follow=true, Run only
// returns when ctx is done, with nil; host failures are retried forever with
// backoff and reported as events, never returned.
func Run(ctx context.Context, host model.Host, opts Options, out chan<- model.Event) error {
	r := &runner{
		host:  host,
		opts:  opts,
		out:   out,
		cont:  map[string]*cstate{},
		skip:  map[string]bool{},
		first: true,
	}
	if r.opts.ConnectTimeout <= 0 {
		r.opts.ConnectTimeout = DefaultConnectTimeout
	}
	bo := Backoff{Min: opts.MinBackoff, Max: opts.MaxBackoff}
	for {
		began := time.Now()
		err := r.session(ctx)
		if ctx.Err() != nil {
			if opts.Follow {
				return nil
			}
			return ctx.Err()
		}
		if err != nil {
			r.hostDown(ctx, err)
		}
		if !opts.Follow {
			return err
		}
		if time.Since(began) > stableAfter(opts) {
			bo.Reset()
		}
		t := time.NewTimer(bo.Next())
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return nil
		}
	}
}

// stableAfter is how long a connection must have lasted before the backoff
// restarts from its minimum.
func stableAfter(o Options) time.Duration {
	if o.MaxBackoff > 0 {
		return o.MaxBackoff
	}
	return DefaultMaxBackoff
}

// cstate is the per-container state kept for the whole Run.
type cstate struct {
	c   *model.Container
	cur model.Cursor // owned by the goroutine holding active

	// guarded by runner.mu
	active    bool // a goroutine is reading its logs
	started   bool // ContainerStart sent, no ContainerStop since
	noRetry   bool // unreadable: wait for the next start event
	restart   bool // a start event arrived while active
	destroyed bool
}

type runner struct {
	host model.Host
	opts Options
	out  chan<- model.Event

	mu    sync.Mutex
	cont  map[string]*cstate
	skip  map[string]bool // IDs rejected by Match
	first bool            // no successful startup listing yet
	down  bool            // HostDown sent, no HostUp since

	lastSeen    atomic.Int64 // latest daemon timestamp (UnixNano) seen on this host
	backlogOnce sync.Once
}

// send delivers ev unless ctx is done.
func (r *runner) send(ctx context.Context, ev model.Event) bool {
	ev.Host = r.host.Name
	select {
	case r.out <- ev:
		return true
	case <-ctx.Done():
		return false
	}
}

func (r *runner) backlogDone(ctx context.Context) {
	r.backlogOnce.Do(func() { r.send(ctx, model.Event{Kind: model.EventBacklogDone}) })
}

// hostDown reports an outage once, and ends the startup phase if needed.
func (r *runner) hostDown(ctx context.Context, err error) {
	r.mu.Lock()
	already := r.down
	r.down = true
	r.first = false
	r.mu.Unlock()
	if !already {
		r.send(ctx, model.Event{Kind: model.EventHostDown, Err: err})
	}
	r.backlogDone(ctx)
}

func (r *runner) bump(t time.Time) {
	n := t.UnixNano()
	for {
		old := r.lastSeen.Load()
		if n <= old || r.lastSeen.CompareAndSwap(old, n) {
			return
		}
	}
}

func (r *runner) lastSeenTime() time.Time {
	n := r.lastSeen.Load()
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

// state returns the state of c, creating it on first sight. The returned
// state's container pointer is the one used for every later event.
func (r *runner) state(c *model.Container) *cstate {
	r.mu.Lock()
	defer r.mu.Unlock()
	cs := r.cont[c.ID]
	if cs == nil {
		cs = &cstate{c: c}
		r.cont[c.ID] = cs
	}
	return cs
}

// session runs one connection: connect, subscribe to events, list, follow.
// It returns nil when ctx is done or (no follow) the backlog is complete, and
// otherwise the error that ended the connection.
func (r *runner) session(ctx context.Context) error {
	d, err := Connect(ctx, r.host, r.opts.ConnectTimeout)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()

	sctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	defer wg.Wait()
	fail := func(err error) { cancel(err) }

	var msgs <-chan ContainerEvent
	var errs <-chan error
	if r.opts.Follow {
		// Subscribe before listing so that no start is missed.
		msgs, errs = d.Events(sctx, time.Time{})
	}
	list, err := d.Containers(sctx, r.opts.Match)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}

	r.mu.Lock()
	startup := r.first
	r.first = false
	r.down = false
	r.mu.Unlock()
	if !r.send(ctx, model.Event{Kind: model.EventHostUp}) {
		return nil
	}

	// Containers that were followed but are gone after an outage.
	if !startup {
		alive := map[string]bool{}
		for _, c := range list {
			alive[c.ID] = true
		}
		r.mu.Lock()
		var gone []*cstate
		for id, cs := range r.cont {
			if !alive[id] && cs.started && !cs.active {
				cs.started = false
				cs.active = true // this goroutine owns the cursor meanwhile
				gone = append(gone, cs)
			}
		}
		r.mu.Unlock()
		for _, cs := range gone {
			wg.Add(1)
			go func() {
				defer wg.Done()
				j := &job{r: r, d: d, cs: cs, fail: fail}
				j.drainStopped(sctx)
				r.mu.Lock()
				cs.active = false
				if cs.destroyed {
					delete(r.cont, cs.c.ID)
				}
				r.mu.Unlock()
			}()
		}
	}

	var backlogWG sync.WaitGroup
	for _, c := range list {
		cs := r.state(c)
		r.mu.Lock()
		if cs.active || (cs.noRetry && !startup) {
			r.mu.Unlock()
			continue
		}
		cs.active = true
		cs.noRetry = false
		cs.restart = false
		r.mu.Unlock()
		job := &job{r: r, d: d, cs: cs, fail: fail}
		if startup {
			backlogWG.Add(1)
			job.backlog = &backlogWG
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			job.run(sctx, startup)
		}()
	}

	if startup {
		// Release the backlog barrier once every backlog request is over.
		wg.Add(1)
		go func() {
			defer wg.Done()
			backlogWG.Wait()
			r.backlogDone(ctx)
		}()
	}

	if !r.opts.Follow {
		wg.Wait()
		return nil
	}

	for {
		select {
		case ev := <-msgs:
			r.handleEvent(sctx, d, ev, &wg, fail)
		case err := <-errs:
			if ctx.Err() != nil {
				return nil
			}
			return r.eventsEnded(sctx, cancel, err)
		case <-sctx.Done():
			if ctx.Err() != nil {
				return nil
			}
			if cause := context.Cause(sctx); cause != nil {
				return cause
			}
			return io.EOF
		}
	}
}

// eventsEnded builds the session error when the events stream ended. When
// the session was already cancelled by a failing job, the events stream only
// ended because of that cancellation (its error is context.Canceled): the
// job's error is the real cause and is returned instead.
func (r *runner) eventsEnded(sctx context.Context, cancel context.CancelCauseFunc, err error) error {
	if sctx.Err() != nil {
		if cause := context.Cause(sctx); cause != nil {
			return cause
		}
	}
	if err == nil {
		err = io.EOF
	}
	cancel(nil)
	return fmt.Errorf("%s: events stream: %w", r.host.Target, err)
}

// handleEvent reacts to a container event from the daemon.
func (r *runner) handleEvent(ctx context.Context, d *Daemon, ev ContainerEvent, wg *sync.WaitGroup, fail func(error)) {
	switch ev.Action {
	case events.ActionDestroy:
		r.mu.Lock()
		if cs := r.cont[ev.ID]; cs != nil {
			if cs.active {
				cs.destroyed = true
			} else {
				delete(r.cont, ev.ID)
			}
		}
		delete(r.skip, ev.ID)
		r.mu.Unlock()
	case events.ActionStart:
		r.mu.Lock()
		if r.skip[ev.ID] {
			r.mu.Unlock()
			return
		}
		cs := r.cont[ev.ID]
		if cs != nil && cs.active {
			cs.restart = true // follow again once the current stream ends
			r.mu.Unlock()
			return
		}
		r.mu.Unlock()
		if cs == nil {
			c, err := d.Inspect(ctx, ev.ID)
			if err != nil {
				if !IsNotFound(err) && ctx.Err() == nil {
					fail(err)
				}
				return
			}
			if r.opts.Match != nil && !r.opts.Match(c) {
				r.mu.Lock()
				r.skip[ev.ID] = true
				r.mu.Unlock()
				return
			}
			cs = r.state(c)
		}
		r.mu.Lock()
		if cs.active {
			cs.restart = true
			r.mu.Unlock()
			return
		}
		cs.active = true
		cs.noRetry = false
		cs.restart = false
		r.mu.Unlock()
		j := &job{r: r, d: d, cs: cs, fail: fail, startTime: ev.Time}
		wg.Add(1)
		go func() {
			defer wg.Done()
			j.run(ctx, false)
		}()
	}
}

// job reads the logs of one container. At most one job per container is
// active at a time (cstate.active).
type job struct {
	r         *runner
	d         *Daemon
	cs        *cstate
	fail      func(error)
	backlog   *sync.WaitGroup // non-nil for startup jobs, Done after the backlog request
	startTime time.Time       // daemon time of the start event, if any
}

func (j *job) run(ctx context.Context, startup bool) {
	r, cs := j.r, j.cs
	// releaseLocked clears cs.active (and drops a destroyed container). It
	// takes effect once, either at the decision point after the inspect or
	// in the deferred cleanup, so that a start event cannot be lost between
	// the last read of cs.restart and the end of the job.
	released := false
	releaseLocked := func() {
		if released {
			return
		}
		released = true
		cs.active = false
		if cs.destroyed {
			delete(r.cont, cs.c.ID)
		}
	}
	defer func() {
		r.mu.Lock()
		releaseLocked()
		r.mu.Unlock()
	}()

	first := true
	for {
		// ContainerStart before the first entry of each followed instance.
		r.mu.Lock()
		needStart := !cs.started
		cs.started = true
		r.mu.Unlock()
		if needStart && !r.send(ctx, model.Event{Kind: model.EventContainerStart, Container: cs.c}) {
			j.backlogOver()
			return
		}

		if startup && first {
			j.doBacklog(ctx)
			r.mu.Lock()
			unreadable := cs.noRetry
			r.mu.Unlock()
			if !r.opts.Follow || unreadable || ctx.Err() != nil {
				return
			}
		}
		began := time.Now()
		err := j.doFollow(ctx, startup && first)
		first = false
		if ctx.Err() != nil {
			return
		}
		switch {
		case err == nil:
			// Clean end of stream: the container stopped (or restarted).
			r.mu.Lock()
			cs.started = false
			restart := cs.restart
			cs.restart = false
			r.mu.Unlock()
			if !r.send(ctx, model.Event{Kind: model.EventContainerStop, Container: cs.c}) {
				return
			}
			if !restart {
				_, running, ierr := j.d.inspect(ctx, cs.c.ID)
				switch {
				case ierr == nil:
					restart = running
				case IsNotFound(ierr):
				case ctx.Err() == nil:
					j.fail(ierr)
					return
				}
			}
			// A start event may have arrived while inspecting: read the
			// flag again and, if there is none, release the container in
			// the same critical section so that later start events take
			// the "not active" path.
			r.mu.Lock()
			if cs.restart {
				restart = true
				cs.restart = false
			}
			if !restart {
				releaseLocked()
				r.mu.Unlock()
				return
			}
			r.mu.Unlock()
			if time.Since(began) < time.Second {
				// Guard against a tight loop on a stream that ends at once.
				if !sleep(ctx, 250*time.Millisecond) {
					return
				}
			}
		case IsNotFound(err):
			j.gone(ctx)
			return
		case isAPIError(err):
			j.unreadable(ctx, err)
			return
		default:
			j.fail(err)
			return
		}
	}
}

// drainStopped reads what a container wrote between the last line seen and
// its exit while the connection was down (one non-follow request from the
// cursor; the container may already be removed), then reports its stop.
func (j *job) drainStopped(ctx context.Context) {
	since, ok := j.cs.cur.Begin()
	if !ok {
		since = j.r.lastSeenTime()
		ok = !since.IsZero()
	}
	if ok {
		_ = j.d.Logs(ctx, j.cs.c, LogRequest{Since: since}, j.emitFunc(ctx))
	}
	if ctx.Err() == nil {
		j.r.send(ctx, model.Event{Kind: model.EventContainerStop, Container: j.cs.c})
	}
}

// gone reports the end of a container that no longer exists.
func (j *job) gone(ctx context.Context) {
	j.r.mu.Lock()
	was := j.cs.started
	j.cs.started = false
	j.cs.destroyed = true
	j.r.mu.Unlock()
	if was {
		j.r.send(ctx, model.Event{Kind: model.EventContainerStop, Container: j.cs.c})
	}
}

// unreadable gives up on a container whose logs the daemon refuses to serve,
// until its next start event (which then sends a new ContainerStart).
func (j *job) unreadable(ctx context.Context, err error) {
	r, cs := j.r, j.cs
	r.mu.Lock()
	cs.noRetry = true
	cs.started = false
	r.mu.Unlock()
	if r.send(ctx, model.Event{Kind: model.EventWarning, Container: cs.c,
		Err: fmt.Errorf("%s: cannot read logs of %s: %w", r.host.Target, cs.c.Name, err)}) {
		r.send(ctx, model.Event{Kind: model.EventContainerStop, Container: cs.c})
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func (j *job) backlogOver() {
	if j.backlog != nil {
		j.backlog.Done()
		j.backlog = nil
	}
}

func (j *job) emitFunc(ctx context.Context) func(model.Entry) error {
	r, cs := j.r, j.cs
	return func(e model.Entry) error {
		if !cs.cur.Admit(e.Time, e.Stream, e.Line) {
			return nil
		}
		r.bump(e.Time)
		if !r.send(ctx, model.EntryEvent(e)) {
			return ctx.Err()
		}
		return nil
	}
}

// doBacklog performs the startup backlog request. Failures are reported
// as warnings (or end the connection when it broke); the barrier is always
// released.
func (j *job) doBacklog(ctx context.Context) {
	defer j.backlogOver()
	r, cs := j.r, j.cs
	cs.cur.Begin()
	err := j.d.Logs(ctx, cs.c, LogRequest{Since: r.opts.Since, Until: r.opts.Until, Backlog: true}, j.emitFunc(ctx))
	switch {
	case err == nil, ctx.Err() != nil:
	case IsNotFound(err):
	case isAPIError(err):
		j.unreadable(ctx, err)
	case r.opts.Follow:
		j.fail(err)
	default:
		r.send(ctx, model.Event{Kind: model.EventWarning, Container: cs.c,
			Err: fmt.Errorf("%s: backlog of %s: %w", r.host.Target, cs.c.Name, err)})
	}
}

// doFollow performs one follow request, resuming from the cursor.
func (j *job) doFollow(ctx context.Context, startup bool) error {
	r, cs := j.r, j.cs
	since, ok := cs.cur.Begin()
	if !ok {
		switch {
		case startup:
			since = r.opts.Since
		case !j.startTime.IsZero():
			since = j.startTime
		case !r.lastSeenTime().IsZero():
			since = r.lastSeenTime()
		default:
			since = r.opts.Until
		}
	}
	return j.d.Logs(ctx, cs.c, LogRequest{Since: since, Follow: true}, j.emitFunc(ctx))
}

// List connects to host and returns the running containers selected by
// match, sorted by Stack, then Service, then Name. It is used by "bosun ls"
// and makes no log request. The connection is closed before returning.
func List(ctx context.Context, host model.Host, match MatchFunc, connectTimeout time.Duration) ([]*model.Container, error) {
	d, err := Connect(ctx, host, connectTimeout)
	if err != nil {
		return nil, err
	}
	defer func() { _ = d.Close() }()
	return d.Containers(ctx, match)
}
