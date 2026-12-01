package model

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// LocalTarget is the host target that designates the local Docker daemon.
const LocalTarget = "local"

// Host is one Docker daemon bosun talks to. Values are immutable once built
// by ParseHosts and safe to share between goroutines.
type Host struct {
	// Target is the normalised target: "local" or "ssh://[user@]addr[:port]".
	Target string
	// Local is true for the local daemon (honours DOCKER_HOST / default
	// socket). User, Addr and Port are empty for a local host.
	Local bool
	// User is the SSH user, empty to let ssh decide (ssh_config, $USER).
	User string
	// Addr is the SSH host name or IP address, without brackets or port.
	Addr string
	// Port is the SSH port, 0 for the ssh default.
	Port int
	// Name is the short display name ("local", "server1", ...). It is unique
	// among the hosts returned by one ParseHosts call.
	Name string
}

// Destination returns the ssh destination "user@addr" (or "addr" when no
// user is set). It is empty for a local host.
func (h Host) Destination() string {
	if h.Local {
		return ""
	}
	if h.User != "" {
		return h.User + "@" + h.Addr
	}
	return h.Addr
}

// String returns the normalised target.
func (h Host) String() string { return h.Target }

// ParseHost parses one host target. Accepted forms:
//
//	local
//	host            user@host
//	ssh://host      ssh://user@host      ssh://user@host:2222
//	ssh://user@[2001:db8::1]:2222
//
// Surrounding white space is ignored. The returned Host has Name set to its
// short form (see ParseHosts for disambiguation).
func ParseHost(target string) (Host, error) {
	t := strings.TrimSpace(target)
	if t == "" {
		return Host{}, errors.New("empty host target")
	}
	if strings.EqualFold(t, LocalTarget) {
		return Host{Target: LocalTarget, Local: true, Name: LocalTarget}, nil
	}
	var h Host
	if strings.Contains(t, "://") {
		u, err := url.Parse(t)
		if err != nil {
			return Host{}, fmt.Errorf("invalid host %q: %w", target, err)
		}
		if u.Scheme != "ssh" {
			return Host{}, fmt.Errorf("invalid host %q: unsupported scheme %q (only ssh:// is supported)", target, u.Scheme)
		}
		if u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" {
			return Host{}, fmt.Errorf("invalid host %q: unexpected path or query", target)
		}
		if u.User != nil {
			if _, hasPw := u.User.Password(); hasPw {
				return Host{}, fmt.Errorf("invalid host %q: passwords are not supported", target)
			}
			h.User = u.User.Username()
		}
		h.Addr = u.Hostname()
		if p := u.Port(); p != "" {
			n, err := strconv.Atoi(p)
			if err != nil || n <= 0 || n > 65535 {
				return Host{}, fmt.Errorf("invalid host %q: bad port %q", target, p)
			}
			h.Port = n
		}
	} else {
		rest := t
		if i := strings.LastIndex(rest, "@"); i >= 0 {
			h.User = rest[:i]
			rest = rest[i+1:]
		}
		if strings.ContainsAny(rest, "/ ") || strings.Count(rest, ":") == 1 {
			return Host{}, fmt.Errorf("invalid host %q: use ssh://user@host:port to give a port", target)
		}
		h.Addr = strings.TrimSuffix(strings.TrimPrefix(rest, "["), "]")
	}
	if h.Addr == "" {
		return Host{}, fmt.Errorf("invalid host %q: missing host name", target)
	}
	if strings.HasPrefix(h.User, "-") || strings.HasPrefix(h.Addr, "-") {
		return Host{}, fmt.Errorf("invalid host %q", target)
	}
	h.Target = "ssh://" + h.Destination()
	if strings.Contains(h.Addr, ":") {
		h.Target = "ssh://"
		if h.User != "" {
			h.Target += h.User + "@"
		}
		h.Target += "[" + h.Addr + "]"
	}
	if h.Port != 0 {
		h.Target += ":" + strconv.Itoa(h.Port)
	}
	h.Name = shortName(h.Addr)
	return h, nil
}

// shortName returns the first DNS label of a host name, or the whole address
// for IP literals.
func shortName(addr string) string {
	if net.ParseIP(addr) != nil {
		return addr
	}
	if i := strings.IndexByte(addr, '.'); i > 0 {
		return addr[:i]
	}
	return addr
}

// ParseHosts builds the host list from the repeated --host flag values and
// the BOSUN_HOSTS environment value (comma separated). Flag values win: env is
// only used when no flag is given. Each flag value may itself be a comma
// separated list. Empty items are ignored, duplicates (same Target) are
// removed keeping the first occurrence, and when nothing is given the result
// is a single local host.
//
// Names are made unique: when two hosts share a short name, the full address
// is used, then "addr:port" if still ambiguous.
func ParseHosts(flagValues []string, env string) ([]Host, error) {
	var raw []string
	for _, v := range flagValues {
		raw = append(raw, strings.Split(v, ",")...)
	}
	if len(raw) == 0 && strings.TrimSpace(env) != "" {
		raw = strings.Split(env, ",")
	}
	var hosts []Host
	seen := map[string]bool{}
	for _, r := range raw {
		if strings.TrimSpace(r) == "" {
			continue
		}
		h, err := ParseHost(r)
		if err != nil {
			return nil, err
		}
		if seen[h.Target] {
			continue
		}
		seen[h.Target] = true
		hosts = append(hosts, h)
	}
	if len(hosts) == 0 {
		hosts = []Host{{Target: LocalTarget, Local: true, Name: LocalTarget}}
	}
	disambiguate(hosts)
	return hosts, nil
}

func disambiguate(hosts []Host) {
	steps := []func(Host) string{
		func(h Host) string {
			if h.Local {
				return h.Name
			}
			return h.Addr
		},
		func(h Host) string {
			if h.Local || h.Port == 0 {
				return h.Name
			}
			return h.Name + ":" + strconv.Itoa(h.Port)
		},
		func(h Host) string {
			if h.Local {
				return h.Name
			}
			return strings.TrimPrefix(h.Target, "ssh://")
		},
	}
	for _, step := range steps {
		count := map[string]int{}
		for _, h := range hosts {
			count[h.Name]++
		}
		for i := range hosts {
			if count[hosts[i].Name] > 1 {
				hosts[i].Name = step(hosts[i])
			}
		}
	}
}
