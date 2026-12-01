package merge

import (
	"container/heap"
	"time"

	"github.com/glandais/bosun/internal/model"
)

// Reorderer is the pure, clock-free core of the live reorder window. It is
// a k-way merge over one FIFO queue per container (keyed by
// Container.Key()): it only ever emits the head of a queue, choosing the
// head with the smallest Time (ties: earliest Push), so per-container order
// is preserved by construction.
//
// Release rule: an entry is due once now >= arrived+window. Pop(now) emits
// queue heads in merge order while at least one pending entry is due; it may
// therefore emit a not-yet-due entry when its timestamp is older than a due
// one, which is the point of the window. The window is measured on the
// local arrival clock, never compared with Entry.Time, so clock skew
// between hosts does not delay or speed up output.
//
// A Reorderer is not safe for concurrent use; Run owns it.
type Reorderer struct {
	window time.Duration
	seq    uint64
	n      int
	queues map[string]*queue
	heads  queueHeap
	// arrivals lists items in Push order (non-decreasing arrival); emitted
	// items are skipped lazily from the front.
	arrivals []*item
	ah       int
}

type item struct {
	e       model.Entry
	arrived time.Time
	seq     uint64
	done    bool
}

type queue struct {
	key   string
	items []*item
	idx   int
}

type queueHeap []*queue

func (h queueHeap) Len() int { return len(h) }
func (h queueHeap) Less(i, j int) bool {
	a, b := h[i].items[0], h[j].items[0]
	if !a.e.Time.Equal(b.e.Time) {
		return a.e.Time.Before(b.e.Time)
	}
	return a.seq < b.seq
}
func (h queueHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].idx = i
	h[j].idx = j
}
func (h *queueHeap) Push(x any) {
	q := x.(*queue)
	q.idx = len(*h)
	*h = append(*h, q)
}
func (h *queueHeap) Pop() any {
	old := *h
	q := old[len(old)-1]
	old[len(old)-1] = nil
	*h = old[:len(old)-1]
	return q
}

// NewReorderer returns an empty Reorderer. window <= 0 makes every entry due
// immediately (Pop then returns everything in merge order).
func NewReorderer(window time.Duration) *Reorderer {
	if window < 0 {
		window = 0
	}
	return &Reorderer{window: window, queues: make(map[string]*queue)}
}

// Push adds an entry that arrived at the given local time. arrived values
// must be non-decreasing across calls.
func (r *Reorderer) Push(e model.Entry, arrived time.Time) {
	it := &item{e: e, arrived: arrived, seq: r.seq}
	r.seq++
	r.n++
	r.arrivals = append(r.arrivals, it)
	key := ""
	if e.Container != nil {
		key = e.Container.Key()
	}
	q, ok := r.queues[key]
	if !ok {
		q = &queue{key: key, items: []*item{it}}
		r.queues[key] = q
		heap.Push(&r.heads, q)
		return
	}
	q.items = append(q.items, it)
}

// oldest returns the pending item that arrived first, or nil.
func (r *Reorderer) oldest() *item {
	for r.ah < len(r.arrivals) && r.arrivals[r.ah].done {
		r.arrivals[r.ah] = nil
		r.ah++
	}
	if r.ah > 1024 && r.ah*2 > len(r.arrivals) {
		r.arrivals = append([]*item(nil), r.arrivals[r.ah:]...)
		r.ah = 0
	}
	if r.ah == len(r.arrivals) {
		return nil
	}
	return r.arrivals[r.ah]
}

// popMin removes and returns the merge-order minimum. r.n must be > 0.
func (r *Reorderer) popMin() model.Entry {
	q := r.heads[0]
	it := q.items[0]
	q.items[0] = nil
	q.items = q.items[1:]
	if len(q.items) == 0 {
		heap.Pop(&r.heads)
		delete(r.queues, q.key)
	} else {
		heap.Fix(&r.heads, 0)
	}
	it.done = true
	r.n--
	return it.e
}

// Pop removes and returns, in output order, the entries that must be
// emitted at time now (see the release rule). It returns nil when nothing is
// due. The returned slice is owned by the caller.
func (r *Reorderer) Pop(now time.Time) []model.Entry {
	var out []model.Entry
	for {
		it := r.oldest()
		if it == nil || now.Before(it.arrived.Add(r.window)) {
			return out
		}
		out = append(out, r.popMin())
	}
}

// Flush removes and returns every pending entry in merge order.
func (r *Reorderer) Flush() []model.Entry {
	out := make([]model.Entry, 0, r.n)
	for r.n > 0 {
		out = append(out, r.popMin())
	}
	r.arrivals, r.ah = nil, 0
	return out
}

// Trim releases entries in merge order until at most max remain pending. It
// bounds memory: when producers outrun the consumer, the oldest entries in
// merge order are released early rather than blocking producers.
func (r *Reorderer) Trim(max int) []model.Entry {
	var out []model.Entry
	for r.n > max && r.n > 0 {
		out = append(out, r.popMin())
	}
	return out
}

// Next returns the earliest local time at which Pop will return something,
// and false when the Reorderer is empty. Run uses it to arm its timer.
func (r *Reorderer) Next() (time.Time, bool) {
	it := r.oldest()
	if it == nil {
		return time.Time{}, false
	}
	return it.arrived.Add(r.window), true
}

// Len returns the number of pending entries.
func (r *Reorderer) Len() int { return r.n }

// SortBacklog orders the collected backlog oldest first. It is a k-way merge
// of the per-container subsequences of entries (each taken in input order):
// at each step the container head with the smallest Time is taken, ties
// going to the head that comes first in the input. Consequently:
//   - when every container's timestamps are monotonic, the result is exactly
//     a stable sort by Time;
//   - the relative order of one container's entries is never changed, even
//     when its timestamps are not monotonic.
//
// The result is a new slice; entries is left unmodified.
func SortBacklog(entries []model.Entry) []model.Entry {
	r := NewReorderer(0)
	var t time.Time
	for _, e := range entries {
		r.Push(e, t)
	}
	return r.Flush()
}
