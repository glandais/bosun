// Package merge turns the events of all hosts into one ordered stream of log
// entries: a globally sorted startup backlog, then live lines passed through
// a short reorder window.
//
// Owner: C (with package filter).
//
// Ordering contract:
//   - The sort key is Entry.Time (Docker daemon timestamp), never anything
//     parsed from the line.
//   - The relative order of the entries of one container (same
//     Container.Key()) is NEVER changed, even when their timestamps are not
//     monotonic: entries are merged across containers, not sorted within
//     one. Ties on equal timestamps between containers are broken by arrival
//     order.
//   - No entry is ever dropped: an entry that arrives too late to be placed
//     in order (older than what was already emitted) is emitted as soon as
//     possible anyway.
//
// De-duplication across the backlog/follow boundary is NOT done here: the
// sources guarantee it with model.Cursor (see package model).
package merge

import (
	"context"
	"time"

	"github.com/glandais/bosun/internal/model"
)

// DefaultWindow is the default live reorder window.
const DefaultWindow = 250 * time.Millisecond

// DefaultBacklogWait is the default maximum time Run waits for every host's
// EventBacklogDone before printing the backlog it has.
const DefaultBacklogWait = 30 * time.Second

// MaxPending bounds the number of entries held by the live reorder buffer.
// When producers outrun the consumer and the buffer exceeds it, the entries
// that come first in merge order are released early instead of blocking
// producers: ordering degrades slightly, nothing is dropped.
const MaxPending = 100000

// Options configures Run.
type Options struct {
	// Hosts is the number of distinct hosts feeding the input channel. Run
	// waits for one EventBacklogDone per host (counted by distinct
	// Event.Host) before it emits the backlog. Must be >= 1.
	Hosts int
	// Window is the live reorder window; 0 means DefaultWindow. A negative
	// value disables reordering (live entries are emitted on arrival).
	Window time.Duration
	// BacklogWait bounds the backlog phase; 0 means DefaultBacklogWait. When
	// it expires, the backlog collected so far is sorted and emitted, Run
	// switches to live mode, and backlog entries arriving later are treated
	// as live entries.
	BacklogWait time.Duration
}

// Sink receives Run's output. Run calls its methods sequentially from a
// single goroutine (never concurrently), so implementations need no locking
// for state only touched by these calls.
type Sink interface {
	// Entry is called for each log entry, in output order. A non-nil error
	// (typically EPIPE on stdout) makes Run stop and return that error.
	Entry(e model.Entry) error
	// Notice is called for every non-entry event (host up/down, container
	// start/stop, warning, backlog done), in arrival order and as soon as it
	// is received, i.e. NOT delayed by the backlog phase or the reorder
	// window. As the sources send EventContainerStart before the first entry
	// of a container, Notice(start) always precedes Entry for it.
	Notice(ev model.Event)
	// Live is called once, when the backlog has been emitted and Run
	// switches to live mode, whether every host completed its backlog or
	// BacklogWait expired. It is not called when Run ends before that.
	Live()
}

// Run consumes in until it is closed or ctx is done, and writes ordered
// entries to sink.
//
// Phases:
//  1. Backlog: entries with Entry.Backlog=true are collected. Live entries
//     (Backlog=false) received during this phase are queued, not emitted.
//     The phase ends when EventBacklogDone has been received for
//     opts.Hosts distinct hosts, when in is closed, or after
//     opts.BacklogWait. The collected backlog is then ordered with
//     SortBacklog and emitted in full.
//  2. Live: queued entries (pushed with their original arrival time) and new
//     entries go through a Reorderer with opts.Window. Run wakes up on its own (timer) to emit entries whose
//     window expired; it does not need new input to make progress.
//
// Termination:
//   - in closed: everything still buffered is flushed in order, then Run
//     returns nil. This is how --no-follow ends.
//   - ctx done: Run returns ctx.Err() promptly without flushing.
//   - sink.Entry error: Run returns it immediately.
//
// Run never closes in. Once Run has returned, nobody reads in any more, so
// producers must stop by watching the context that the caller cancels after
// Run returns (every send must select on ctx.Done()).
func Run(ctx context.Context, in <-chan model.Event, opts Options, sink Sink) error {
	hosts := opts.Hosts
	if hosts < 1 {
		hosts = 1
	}
	window := opts.Window
	if window == 0 {
		window = DefaultWindow
	}
	wait := opts.BacklogWait
	if wait <= 0 {
		wait = DefaultBacklogWait
	}
	noReorder := window < 0
	ro := NewReorderer(window)

	emit := func(es []model.Entry) error {
		for _, e := range es {
			if err := sink.Entry(e); err != nil {
				return err
			}
		}
		return nil
	}
	// live handles one live entry arriving at now.
	live := func(e model.Entry, now time.Time) error {
		if noReorder {
			return sink.Entry(e)
		}
		ro.Push(e, now)
		return emit(ro.Trim(MaxPending))
	}

	// Phase 1: backlog.
	var (
		backlog []model.Entry
		queued  []model.Entry
		queuedT []time.Time
		done    = make(map[string]struct{})
		closed  bool
	)
	bt := time.NewTimer(wait)
	defer bt.Stop()
backlog:
	for len(done) < hosts {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-bt.C:
			break backlog
		case ev, ok := <-in:
			if !ok {
				closed = true
				break backlog
			}
			switch {
			case ev.Kind != model.EventEntry:
				sink.Notice(ev)
				if ev.Kind == model.EventBacklogDone {
					done[ev.Host] = struct{}{}
				}
			case ev.Entry.Backlog:
				backlog = append(backlog, ev.Entry)
			default:
				queued = append(queued, ev.Entry)
				queuedT = append(queuedT, time.Now())
			}
		}
	}
	if err := emit(SortBacklog(backlog)); err != nil {
		return err
	}
	if !closed {
		if err := ctx.Err(); err != nil {
			return err
		}
		sink.Live()
	}
	for i, e := range queued {
		if err := live(e, queuedT[i]); err != nil {
			return err
		}
	}
	if closed {
		return emit(ro.Flush())
	}

	// Phase 2: live.
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := emit(ro.Pop(time.Now())); err != nil {
			return err
		}
		// Re-arm the timer for the next due entry.
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		if at, ok := ro.Next(); ok {
			timer.Reset(max(time.Until(at), 0))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		case ev, ok := <-in:
			if !ok {
				if err := ctx.Err(); err != nil {
					return err
				}
				return emit(ro.Flush())
			}
			if ev.Kind != model.EventEntry {
				sink.Notice(ev)
				continue
			}
			if err := live(ev.Entry, time.Now()); err != nil {
				return err
			}
		}
	}
}
