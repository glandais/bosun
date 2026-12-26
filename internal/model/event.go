package model

import "fmt"

// EventKind is the type of an Event.
type EventKind uint8

// Event kinds, produced by source.Run and consumed by merge.Run.
const (
	// EventEntry carries one log line in Event.Entry.
	EventEntry EventKind = iota
	// EventBacklogDone is sent exactly once per host per source.Run, after
	// every backlog Entry of that host has been sent, including when the
	// host could not be reached at all (then after its EventHostDown).
	EventBacklogDone
	// EventHostUp is sent when a host connection is established, initially
	// and after each recovery. Err is nil.
	EventHostUp
	// EventHostDown is sent once per outage when a host becomes unreachable
	// (connection, ssh, permission or events stream failure). Err describes
	// the cause. The source keeps retrying with backoff while following.
	EventHostDown
	// EventContainerStart is sent before the first Entry of a container
	// instance is sent, i.e. when bosun starts reading its logs. Container
	// is set.
	EventContainerStart
	// EventContainerStop is sent when bosun stops following a container
	// (it stopped, died, was removed, or its logs cannot be read). At most
	// once per EventContainerStart. Container is set.
	EventContainerStop
	// EventWarning reports a non-fatal problem worth showing on stderr
	// (e.g. a container whose log driver does not support reading). Err is
	// set; Container may be set.
	EventWarning
)

// String returns a short lower-case name of the kind.
func (k EventKind) String() string {
	switch k {
	case EventEntry:
		return "entry"
	case EventBacklogDone:
		return "backlog-done"
	case EventHostUp:
		return "host-up"
	case EventHostDown:
		return "host-down"
	case EventContainerStart:
		return "container-start"
	case EventContainerStop:
		return "container-stop"
	case EventWarning:
		return "warning"
	default:
		return fmt.Sprintf("event(%d)", uint8(k))
	}
}

// Event is the single message type sent by the sources to the merger.
type Event struct {
	Kind EventKind
	// Host is the display name of the host the event is about (Host.Name).
	// Always set.
	Host string
	// Container is set for EventContainerStart, EventContainerStop and
	// EventEntry (equal to Entry.Container), optionally for EventWarning.
	Container *Container
	// Entry is set for EventEntry only.
	Entry Entry
	// Err is set for EventHostDown and EventWarning.
	Err error
}

// EntryEvent wraps e in an EventEntry event.
func EntryEvent(e Entry) Event {
	return Event{Kind: EventEntry, Host: e.Container.Host, Container: e.Container, Entry: e}
}
