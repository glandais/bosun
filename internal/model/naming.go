package model

import "sync"

// Namer computes the displayed source of a container:
//
//	[<host>:]<stack>/<service>[.<slot>]
//
// Rules:
//   - "<stack>/" is omitted for containers without stack (NoStack), which
//     then show their service, i.e. their container name.
//   - ".<slot>" is shown for swarm tasks with a numeric slot, and for any
//     container whose service has more than one known container on the same
//     host; the suffix is then the slot (compose container number) if
//     known, else the first 6 characters of the container ID.
//   - "<host>:" is shown only when the Namer was built for several hosts.
//
// The set of known containers is maintained with Add / Remove, so a name may
// change when replicas appear or disappear. Namer is safe for concurrent use.
type Namer struct {
	multiHost bool

	mu      sync.Mutex
	members map[string]map[string]struct{} // ServiceKey -> set of Key
}

// NewNamer returns a Namer. multiHost is true when more than one host is in
// use (adds the host prefix).
func NewNamer(multiHost bool) *Namer {
	return &Namer{multiHost: multiHost, members: map[string]map[string]struct{}{}}
}

// Add registers c as a known container. Adding twice is a no-op.
func (n *Namer) Add(c *Container) {
	n.mu.Lock()
	defer n.mu.Unlock()
	sk := c.ServiceKey()
	set := n.members[sk]
	if set == nil {
		set = map[string]struct{}{}
		n.members[sk] = set
	}
	set[c.Key()] = struct{}{}
}

// Remove forgets c. Removing an unknown container is a no-op.
func (n *Namer) Remove(c *Container) {
	n.mu.Lock()
	defer n.mu.Unlock()
	sk := c.ServiceKey()
	if set := n.members[sk]; set != nil {
		delete(set, c.Key())
		if len(set) == 0 {
			delete(n.members, sk)
		}
	}
}

// Name returns the displayed source of c. c does not need to be registered;
// an unregistered container counts as one more member of its service.
func (n *Namer) Name(c *Container) string {
	n.mu.Lock()
	set := n.members[c.ServiceKey()]
	count := len(set)
	if _, ok := set[c.Key()]; !ok {
		count++
	}
	n.mu.Unlock()

	name := c.Service
	if c.Stack != NoStack {
		name = c.Stack + "/" + c.Service
	}
	switch {
	case c.SwarmSlot && c.Slot != "":
		name += "." + c.Slot
	case count > 1 && c.Slot != "":
		name += "." + c.Slot
	case count > 1:
		id := c.ID
		if len(id) > 6 {
			id = id[:6]
		}
		name += "." + id
	}
	if n.multiHost {
		name = c.Host + ":" + name
	}
	return name
}
