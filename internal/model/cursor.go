package model

import "time"

// Cursor remembers how far the logs of one container have been delivered, so
// that a new log request (follow after backlog, re-follow after a restart or
// a host outage) neither loses nor repeats lines. See the package
// documentation for the overall boundary scheme.
//
// Usage, for every log request on the container:
//
//	since, ok := cur.Begin()   // ok=false: nothing delivered yet, use your default since
//	... request logs with since ...
//	for each line: if cur.Admit(t, stream, line) { deliver }
//
// A Cursor is not safe for concurrent use: a container must have at most one
// active log request at a time, and that request's goroutine owns the Cursor
// while it runs. The zero value is ready to use.
type Cursor struct {
	last   time.Time      // timestamp of the most recent admitted line
	atLast map[string]int // lines admitted at exactly last (multiset)

	// state of the current request
	resume   time.Time      // value of last when Begin was called
	seen     map[string]int // copy of atLast when Begin was called, consumed
	boundary bool           // true while still at or before the resume point
}

func cursorKey(stream Stream, line string) string {
	return string(rune('0'+stream)) + line
}

// Begin starts a new log request and returns the since value to use: the
// timestamp of the last admitted line, with ok=true, or ok=false when no line
// has been admitted yet (the caller then uses its own lower bound and every
// line will be admitted).
func (c *Cursor) Begin() (since time.Time, ok bool) {
	c.resume = c.last
	c.seen = make(map[string]int, len(c.atLast))
	for k, v := range c.atLast {
		c.seen[k] = v
	}
	c.boundary = !c.last.IsZero()
	return c.last, !c.last.IsZero()
}

// Admit reports whether a line read by the current request is new and must
// be delivered, and records it if so.
//
// While the request is still at the resume point, lines strictly before it
// are dropped, and lines exactly at it are dropped when an identical line
// (same stream and content) was admitted at that timestamp before Begin,
// each recorded occurrence cancelling one; other lines exactly at it are new
// and admitted. The first line strictly after the resume point ends the
// boundary: from then on every line is admitted, even with a non-monotonic
// timestamp, mirroring the Docker daemon's own "since" behaviour.
func (c *Cursor) Admit(t time.Time, stream Stream, line string) bool {
	k := cursorKey(stream, line)
	if c.boundary {
		if t.Before(c.resume) {
			return false
		}
		if t.Equal(c.resume) {
			if c.seen[k] > 0 {
				c.seen[k]--
				return false
			}
		} else {
			c.boundary = false
			c.seen = nil
		}
	}
	switch {
	case c.last.IsZero() || t.After(c.last):
		c.last = t
		c.atLast = map[string]int{k: 1}
	case t.Equal(c.last):
		c.atLast[k]++
	}
	return true
}

// Last returns the timestamp of the most recent admitted line, or the zero
// time.
func (c *Cursor) Last() time.Time { return c.last }
