package model

import (
	"strconv"
	"strings"
)

// Docker labels used to derive the stack / service / slot of a container.
const (
	LabelStackNamespace = "com.docker.stack.namespace"
	LabelSwarmService   = "com.docker.swarm.service.name"
	LabelSwarmTaskName  = "com.docker.swarm.task.name"
	LabelComposeProject = "com.docker.compose.project"
	LabelComposeService = "com.docker.compose.service"
	LabelComposeNumber  = "com.docker.compose.container-number"
)

// NoStack is the stack name of a container that belongs to no swarm stack
// and no compose project.
const NoStack = "-"

// Container describes one container instance on one host.
//
// A *Container is built once (NewContainer) and then treated as immutable:
// it is shared by pointer between goroutines and referenced by every Entry
// of that container. Nobody may modify it, including its Labels map.
type Container struct {
	// Host is the display name of the host (Host.Name).
	Host string
	// ID is the full container ID.
	ID string
	// Name is the container name without the leading "/".
	Name string
	// Image is the image reference as reported by the daemon.
	Image string
	// Stack is the swarm stack, else the compose project, else NoStack.
	Stack string
	// Service is the swarm service without the "<stack>_" prefix, else the
	// compose service, else the container name.
	Service string
	// Slot is the swarm task slot (e.g. "2") when the task name carries a
	// numeric one, else the compose container number, else "".
	Slot string
	// SwarmSlot is true when Slot comes from a swarm task name. Swarm slots
	// are always displayed; compose numbers only when several containers
	// share a service (see Namer).
	SwarmSlot bool
	// TTY is true when the container was created with a TTY: its log stream
	// is raw (not multiplexed) and everything is reported as Stdout.
	TTY bool
	// Labels are the container labels. Read only.
	Labels map[string]string
}

// NewContainer builds a Container and derives Stack, Service and Slot from
// the labels. name may carry the leading "/" returned by the API; it is
// stripped. labels may be nil.
func NewContainer(host, id, name, image string, labels map[string]string, tty bool) *Container {
	name = strings.TrimPrefix(name, "/")
	if labels == nil {
		labels = map[string]string{}
	}
	stack := DeriveStack(labels)
	service := DeriveService(labels, stack, name)
	slot, swarm := DeriveSlot(labels)
	return &Container{
		Host:      host,
		ID:        id,
		Name:      name,
		Image:     image,
		Stack:     stack,
		Service:   service,
		Slot:      slot,
		SwarmSlot: swarm,
		TTY:       tty,
		Labels:    labels,
	}
}

// DeriveStack returns the stack of a container: the swarm stack namespace
// label, else the compose project label, else NoStack. Blank label values
// are treated as absent.
func DeriveStack(labels map[string]string) string {
	if v := strings.TrimSpace(labels[LabelStackNamespace]); v != "" {
		return v
	}
	if v := strings.TrimSpace(labels[LabelComposeProject]); v != "" {
		return v
	}
	return NoStack
}

// DeriveService returns the service of a container: the swarm service name
// with the "<stack>_" prefix removed, else the compose service label, else
// the container name (without leading "/"). Some containers carry a compose
// project label but no service label; they fall back to the name.
func DeriveService(labels map[string]string, stack, name string) string {
	if v := strings.TrimSpace(labels[LabelSwarmService]); v != "" {
		if stack != NoStack {
			if s := strings.TrimPrefix(v, stack+"_"); s != "" {
				return s
			}
		}
		return v
	}
	if v := strings.TrimSpace(labels[LabelComposeService]); v != "" {
		return v
	}
	return strings.TrimPrefix(name, "/")
}

// DeriveSlot returns the slot of a container and whether it comes from
// swarm. Swarm task names look like "<service>.<slot>.<taskid>" for
// replicated services and "<service>.<nodeid>.<taskid>" for global ones; only
// a numeric slot is returned. Otherwise the compose container number is
// returned (swarm=false), or "".
func DeriveSlot(labels map[string]string) (slot string, swarm bool) {
	if task := labels[LabelSwarmTaskName]; task != "" {
		svc := labels[LabelSwarmService]
		rest := task
		if svc != "" && strings.HasPrefix(task, svc+".") {
			rest = task[len(svc)+1:]
		} else if i := strings.IndexByte(task, '.'); i >= 0 {
			rest = task[i+1:]
		} else {
			rest = ""
		}
		if i := strings.IndexByte(rest, '.'); i >= 0 {
			rest = rest[:i]
		}
		if isDigits(rest) {
			return rest, true
		}
	}
	if n := strings.TrimSpace(labels[LabelComposeNumber]); isDigits(n) {
		return n, false
	}
	return "", false
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	_, err := strconv.ParseUint(s, 10, 32)
	return err == nil
}

// Key uniquely identifies the container across all hosts: "<host>/<id>".
func (c *Container) Key() string { return c.Host + "/" + c.ID }

// ShortID returns the first 12 characters of the ID.
func (c *Container) ShortID() string {
	if len(c.ID) > 12 {
		return c.ID[:12]
	}
	return c.ID
}

// ServiceKey identifies the service of the container on its host:
// "<host>/<stack>/<service>". Containers with the same ServiceKey are
// replicas of each other.
func (c *Container) ServiceKey() string { return c.Host + "/" + c.Stack + "/" + c.Service }
