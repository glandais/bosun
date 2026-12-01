package model

import (
	"fmt"
	"time"
)

// Stream identifies the output stream a log line was written to.
type Stream uint8

// Stream values. They match the stdcopy stream identifiers.
const (
	Stdout Stream = 1
	Stderr Stream = 2
)

// String returns "stdout" or "stderr".
func (s Stream) String() string {
	switch s {
	case Stdout:
		return "stdout"
	case Stderr:
		return "stderr"
	default:
		return fmt.Sprintf("stream(%d)", uint8(s))
	}
}

// Entry is one log line of one container.
//
// Entries are passed by value. The Container pointer is shared and must not
// be modified.
type Entry struct {
	// Time is the Docker daemon timestamp of the line, in UTC. It is the only
	// sort key used by bosun.
	Time time.Time
	// Container is the container that produced the line. Never nil.
	Container *Container
	// Stream is Stdout or Stderr (always Stdout for TTY containers).
	Stream Stream
	// Line is the line content, without the Docker timestamp prefix and
	// without the trailing "\n" / "\r\n". It may contain ANSI escapes and
	// invalid UTF-8; it may be empty. It is never split further: one Docker
	// log line is one Entry.
	Line string
	// Backlog is true for lines read by the startup backlog request
	// (since=T0-window, until=T0), false for lines read by any follow
	// request.
	Backlog bool
}

// APITime formats t as the fractional unix timestamp
// "<seconds>.<nanoseconds 9 digits>" understood by the Docker API "since" and
// "until" parameters with full nanosecond precision. The zero time returns
// "" (no bound).
func APITime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return fmt.Sprintf("%d.%09d", t.Unix(), t.Nanosecond())
}

// ParseDockerTime parses the timestamp prefix Docker puts in front of each
// log line when timestamps=true (RFC3339Nano, normally UTC with a trailing
// "Z", trailing zeros of the fraction trimmed). The result is in UTC.
func ParseDockerTime(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}
