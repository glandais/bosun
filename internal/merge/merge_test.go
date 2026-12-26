package merge

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/glandais/bosun/internal/model"
)

var base = time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)

func mk(host, name string) *model.Container {
	return model.NewContainer(host, name, name, "img", nil, false)
}

func entry(c *model.Container, ms int, line string) model.Entry {
	return model.Entry{Time: base.Add(time.Duration(ms) * time.Millisecond), Container: c, Stream: model.Stdout, Line: line}
}

func lines(es []model.Entry) []string {
	var out []string
	for _, e := range es {
		out = append(out, e.Line)
	}
	return out
}

func eq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// perContainer checks that each container's lines keep their input order.
func perContainer(t *testing.T, in, out []model.Entry) {
	t.Helper()
	want := map[string][]string{}
	for _, e := range in {
		want[e.Container.Key()] = append(want[e.Container.Key()], e.Line)
	}
	got := map[string][]string{}
	for _, e := range out {
		got[e.Container.Key()] = append(got[e.Container.Key()], e.Line)
	}
	if len(in) != len(out) {
		t.Fatalf("entries lost: in=%d out=%d", len(in), len(out))
	}
	for k, w := range want {
		if !eq(w, got[k]) {
			t.Fatalf("container %s order changed:\nwant %v\n got %v", k, w, got[k])
		}
	}
}

func TestSortBacklogStable(t *testing.T) {
	a, b := mk("h", "a"), mk("h", "b")
	in := []model.Entry{
		entry(a, 5, "a1"), entry(b, 1, "b1"), entry(a, 5, "a2"),
		entry(b, 5, "b2"), entry(a, 9, "a3"), entry(b, 3, "b3"),
	}
	// b is non-monotonic (b2@5 then b3@3): b3 must stay after b2.
	got := lines(SortBacklog(in))
	want := []string{"b1", "a1", "a2", "b2", "b3", "a3"}
	if !eq(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
	if in[0].Line != "a1" || in[1].Line != "b1" {
		t.Error("input modified")
	}
}

func TestSortBacklogMatchesStableSort(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	cs := []*model.Container{mk("h1", "a"), mk("h1", "b"), mk("h2", "c"), mk("h2", "d")}
	for iter := 0; iter < 50; iter++ {
		last := map[*model.Container]int{}
		var in []model.Entry
		for i := 0; i < 200; i++ {
			c := cs[rng.Intn(len(cs))]
			last[c] += rng.Intn(4) // monotonic per container, many ties
			in = append(in, entry(c, last[c], fmt.Sprint(i)))
		}
		want := append([]model.Entry(nil), in...)
		sort.SliceStable(want, func(i, j int) bool { return want[i].Time.Before(want[j].Time) })
		got := SortBacklog(in)
		if !eq(lines(got), lines(want)) {
			t.Fatalf("iter %d differs from stable sort", iter)
		}
	}
}

func TestSortBacklogRandomNonMonotonic(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	cs := []*model.Container{mk("h", "a"), mk("h", "b"), mk("h", "c")}
	for iter := 0; iter < 100; iter++ {
		var in []model.Entry
		for i := 0; i < 100; i++ {
			in = append(in, entry(cs[rng.Intn(3)], rng.Intn(50), fmt.Sprint(i)))
		}
		perContainer(t, in, SortBacklog(in))
	}
}

func TestReordererWindow(t *testing.T) {
	a, b := mk("h", "a"), mk("h", "b")
	r := NewReorderer(100 * time.Millisecond)
	t0 := time.Unix(1000, 0)
	r.Push(entry(a, 10, "a1"), t0)
	r.Push(entry(b, 5, "b1"), t0.Add(50*time.Millisecond))
	if got := r.Pop(t0.Add(99 * time.Millisecond)); got != nil {
		t.Fatalf("nothing should be due: %v", lines(got))
	}
	next, ok := r.Next()
	if !ok || !next.Equal(t0.Add(100*time.Millisecond)) {
		t.Fatalf("Next = %v %v", next, ok)
	}
	// a1 is due; b1 is older by docker time so goes first, even though not due.
	got := lines(r.Pop(t0.Add(100 * time.Millisecond)))
	if !eq(got, []string{"b1", "a1"}) {
		t.Fatalf("got %v", got)
	}
	if r.Len() != 0 {
		t.Fatal("not empty")
	}
	if _, ok := r.Next(); ok {
		t.Fatal("Next on empty")
	}
}

func TestReordererZeroWindowAndFlush(t *testing.T) {
	a := mk("h", "a")
	r := NewReorderer(0)
	t0 := time.Unix(1, 0)
	r.Push(entry(a, 2, "x"), t0)
	r.Push(entry(a, 1, "y"), t0) // decreasing: must stay after x
	if got := lines(r.Pop(t0)); !eq(got, []string{"x", "y"}) {
		t.Fatalf("got %v", got)
	}
	r.Push(entry(a, 3, "z"), t0)
	if got := lines(r.Flush()); !eq(got, []string{"z"}) {
		t.Fatalf("flush %v", got)
	}
}

func TestReordererTrim(t *testing.T) {
	a, b := mk("h", "a"), mk("h", "b")
	r := NewReorderer(time.Hour)
	t0 := time.Unix(1, 0)
	r.Push(entry(a, 3, "a"), t0)
	r.Push(entry(b, 1, "b"), t0)
	r.Push(entry(a, 4, "a2"), t0)
	if got := lines(r.Trim(1)); !eq(got, []string{"b", "a"}) || r.Len() != 1 {
		t.Fatalf("got %v len %d", got, r.Len())
	}
}

// With an injected clock, random interleavings: nothing lost, per-container
// order preserved, and output sorted whenever skew is below the window.
func TestReordererRandomised(t *testing.T) {
	rng := rand.New(rand.NewSource(1234))
	const window = 100 * time.Millisecond
	cs := []*model.Container{mk("h1", "a"), mk("h1", "b"), mk("h2", "c"), mk("h3", "d")}
	for iter := 0; iter < 100; iter++ {
		r := NewReorderer(window)
		now := time.Unix(5000, 0)
		var in, out []model.Entry
		for i := 0; i < 300; i++ {
			now = now.Add(time.Duration(rng.Intn(20)) * time.Millisecond)
			c := cs[rng.Intn(len(cs))]
			// docker time = arrival minus a per-line delay < window, so
			// ordering is recoverable; per-container may go backwards.
			dt := now.Add(-time.Duration(rng.Intn(60)) * time.Millisecond)
			e := model.Entry{Time: base.Add(dt.Sub(time.Unix(5000, 0))), Container: c, Line: fmt.Sprint(i)}
			in = append(in, e)
			r.Push(e, now)
			out = append(out, r.Pop(now)...)
		}
		out = append(out, r.Flush()...)
		perContainer(t, in, out)
	}
}

func TestReordererSortedWhenSkewWithinWindow(t *testing.T) {
	rng := rand.New(rand.NewSource(99))
	a, b := mk("h1", "a"), mk("h2", "b")
	r := NewReorderer(100 * time.Millisecond)
	now := time.Unix(5000, 0)
	var out []model.Entry
	for i := 0; i < 500; i++ {
		now = now.Add(time.Duration(1+rng.Intn(10)) * time.Millisecond)
		c := a
		if rng.Intn(2) == 0 {
			c = b
		}
		// docker time equals arrival time: globally monotonic.
		e := model.Entry{Time: base.Add(now.Sub(time.Unix(5000, 0))), Container: c, Line: fmt.Sprint(i)}
		r.Push(e, now)
		out = append(out, r.Pop(now)...)
	}
	out = append(out, r.Flush()...)
	for i := 1; i < len(out); i++ {
		if out[i].Time.Before(out[i-1].Time) {
			t.Fatalf("unsorted at %d", i)
		}
	}
}

type recSink struct {
	liveAt  []int // number of entries received at each Live call
	mu      sync.Mutex
	entries []model.Entry
	notices []model.Event
	failAt  int
}

func (s *recSink) Entry(e model.Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failAt > 0 && len(s.entries) >= s.failAt {
		return errors.New("epipe")
	}
	s.entries = append(s.entries, e)
	return nil
}
func (s *recSink) Live() {
	s.mu.Lock()
	s.liveAt = append(s.liveAt, len(s.entries))
	s.mu.Unlock()
}
func (s *recSink) Notice(ev model.Event) {
	s.mu.Lock()
	s.notices = append(s.notices, ev)
	s.mu.Unlock()
}

func send(evs ...model.Event) <-chan model.Event {
	ch := make(chan model.Event, len(evs))
	for _, e := range evs {
		ch <- e
	}
	close(ch)
	return ch
}

func bl(e model.Entry) model.Event { e.Backlog = true; return model.EntryEvent(e) }

func TestRunBacklogThenLiveClosed(t *testing.T) {
	a, b := mk("h1", "a"), mk("h2", "b")
	live := entry(a, 100, "live-a")
	live2 := entry(b, 50, "live-b")
	in := send(
		model.Event{Kind: model.EventHostUp, Host: "h1"},
		bl(entry(a, 5, "a1")),
		model.EntryEvent(live),
		bl(entry(b, 10, "b1")),
		model.Event{Kind: model.EventBacklogDone, Host: "h1"},
		bl(entry(a, 20, "a2")),
		model.Event{Kind: model.EventBacklogDone, Host: "h2"},
		model.EntryEvent(live2),
	)
	s := &recSink{}
	if err := Run(context.Background(), in, Options{Hosts: 2}, s); err != nil {
		t.Fatal(err)
	}
	want := []string{"a1", "b1", "a2", "live-b", "live-a"}
	if got := lines(s.entries); !eq(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
	if len(s.notices) != 3 {
		t.Errorf("notices = %d", len(s.notices))
	}
}

func TestRunBacklogClosedEarly(t *testing.T) {
	a := mk("h", "a")
	s := &recSink{}
	in := send(bl(entry(a, 2, "2")), bl(entry(a, 1, "1")), model.EntryEvent(entry(a, 3, "3")))
	if err := Run(context.Background(), in, Options{Hosts: 3, Window: -1}, s); err != nil {
		t.Fatal(err)
	}
	// Same container: arrival order kept even if timestamps decrease.
	if got := lines(s.entries); !eq(got, []string{"2", "1", "3"}) {
		t.Errorf("got %v", got)
	}
}

func TestRunBacklogWaitExpires(t *testing.T) {
	a := mk("h", "a")
	ch := make(chan model.Event, 10)
	s := &recSink{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch <- bl(entry(a, 2, "b2"))
	ch <- bl(entry(a, 3, "b3"))
	errc := make(chan error, 1)
	go func() {
		errc <- Run(ctx, ch, Options{Hosts: 2, Window: 5 * time.Millisecond, BacklogWait: 20 * time.Millisecond}, s)
	}()
	waitFor(t, func() bool { s.mu.Lock(); defer s.mu.Unlock(); return len(s.entries) == 2 })
	// A late backlog entry is treated as live and released by the timer.
	ch <- bl(entry(a, 1, "late"))
	waitFor(t, func() bool { s.mu.Lock(); defer s.mu.Unlock(); return len(s.entries) == 3 })
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if got := lines(s.entries); !eq(got, []string{"b2", "b3", "late"}) {
		t.Errorf("got %v", got)
	}
	// Live is signalled once, after the backlog, although no host is done.
	if len(s.liveAt) != 1 || s.liveAt[0] != 2 {
		t.Errorf("Live called after %v entries, want [2]", s.liveAt)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timeout")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRunSinkError(t *testing.T) {
	a := mk("h", "a")
	s := &recSink{failAt: 1}
	in := send(bl(entry(a, 1, "1")), bl(entry(a, 2, "2")), model.Event{Kind: model.EventBacklogDone, Host: "h"})
	if err := Run(context.Background(), in, Options{Hosts: 1}, s); err == nil || err.Error() != "epipe" {
		t.Fatalf("err = %v", err)
	}
}

func TestRunContextCancelNoFlush(t *testing.T) {
	a := mk("h", "a")
	ch := make(chan model.Event, 4)
	ch <- model.Event{Kind: model.EventBacklogDone, Host: "h"}
	ch <- model.EntryEvent(entry(a, 1, "x"))
	s := &recSink{}
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- Run(ctx, ch, Options{Hosts: 1, Window: time.Hour}, s) }()
	waitFor(t, func() bool { s.mu.Lock(); defer s.mu.Unlock(); return len(s.notices) == 1 })
	time.Sleep(10 * time.Millisecond)
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if len(s.entries) != 0 {
		t.Errorf("flushed on cancel: %v", lines(s.entries))
	}
}

func TestRunNoticeNotDelayed(t *testing.T) {
	ch := make(chan model.Event, 1)
	s := &recSink{}
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- Run(ctx, ch, Options{Hosts: 1}, s) }()
	ch <- model.Event{Kind: model.EventHostDown, Host: "h", Err: errors.New("down")}
	waitFor(t, func() bool { s.mu.Lock(); defer s.mu.Unlock(); return len(s.notices) == 1 })
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v, want context.Canceled", err)
	}
}
