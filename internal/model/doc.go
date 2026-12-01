// Package model holds the plain data types shared by every other bosun
// package: hosts, containers, log entries, the events that flow from the
// per-host sources to the merger, and a few pure helpers (stack/service
// derivation, display naming, log cursor).
//
// The package has no I/O and no third-party dependency. Every other internal
// package may import it; it imports none of them.
//
// # Time model
//
// All ordering in bosun uses the Docker daemon timestamp of a log line
// (requested with timestamps=true, RFC3339Nano, UTC). The application's own
// timestamp, if any, is never used for ordering. Entry.Time is always that
// daemon timestamp, in UTC.
//
// # Backlog / follow boundary
//
// The Docker logs API (verified against the daemon's log reader) treats both
// bounds as inclusive and with nanosecond precision:
//
//   - since: lines whose timestamp is Before(since) are skipped, but only until
//     the first line >= since is seen; after that the daemon stops checking
//     (timestamps are not guaranteed to be monotonic).
//   - until: reading stops at the first line whose timestamp is After(until).
//
// Both are sent as a fractional unix timestamp "<seconds>.<nanoseconds>"
// (see APITime), which the client library passes through unchanged and the
// daemon parses with full nanosecond precision. A duration string (e.g. "2m")
// would be rounded to whole seconds by the client library, so it is never
// used.
//
// bosun captures T0 = time.Now() once at startup and, for every container
// present at startup:
//
//  1. backlog: logs(since=T0-window, until=T0, follow=false). Every line is
//     passed through the container's Cursor (all admitted) and tagged
//     Entry.Backlog = true.
//  2. follow: logs(since=S, follow=true) where S is Cursor.Begin(): the
//     timestamp of the last backlog line if there was one, else T0-window.
//     The Cursor drops the lines at or before S that were already delivered
//     (lines strictly before S, and lines exactly at S that are in the
//     multiset recorded for S). Everything else is new.
//
// Because S is a timestamp produced by the daemon itself, this is exact even
// when the remote clock is skewed relative to the local one: no gap and no
// duplicate. The same Cursor is reused for every later re-follow of the same
// container (restart, reconnect after a host outage), so resuming is also
// gapless and duplicate-free.
package model
