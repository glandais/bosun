package model

import (
	"testing"
	"time"
)

func TestParseHost(t *testing.T) {
	tests := []struct {
		in      string
		want    Host
		wantErr bool
	}{
		{in: "local", want: Host{Target: "local", Local: true, Name: "local"}},
		{in: " LOCAL ", want: Host{Target: "local", Local: true, Name: "local"}},
		{in: "user@server1", want: Host{Target: "ssh://user@server1", User: "user", Addr: "server1", Name: "server1"}},
		{in: "server1.example.com", want: Host{Target: "ssh://server1.example.com", Addr: "server1.example.com", Name: "server1"}},
		{in: "ssh://user@server2.example.com:2222", want: Host{Target: "ssh://user@server2.example.com:2222", User: "user", Addr: "server2.example.com", Port: 2222, Name: "server2"}},
		{in: "ssh://server3", want: Host{Target: "ssh://server3", Addr: "server3", Name: "server3"}},
		{in: "ssh://user@192.0.2.10", want: Host{Target: "ssh://user@192.0.2.10", User: "user", Addr: "192.0.2.10", Name: "192.0.2.10"}},
		{in: "ssh://user@[2001:db8::1]:22", want: Host{Target: "ssh://user@[2001:db8::1]:22", User: "user", Addr: "2001:db8::1", Port: 22, Name: "2001:db8::1"}},
		{in: "", wantErr: true},
		{in: "tcp://server1:2375", wantErr: true},
		{in: "user@server1:2222", wantErr: true},
		{in: "ssh://user:pw@server1", wantErr: true},
		{in: "ssh://server1:0", wantErr: true},
		{in: "ssh://server1/path", wantErr: true},
		{in: "-oProxyCommand=x", wantErr: true},
		{in: "user@", wantErr: true},
	}
	for _, tt := range tests {
		got, err := ParseHost(tt.in)
		if tt.wantErr {
			if err == nil {
				t.Errorf("ParseHost(%q) = %+v, want error", tt.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseHost(%q) error: %v", tt.in, err)
			continue
		}
		if got != tt.want {
			t.Errorf("ParseHost(%q) = %+v, want %+v", tt.in, got, tt.want)
		}
	}
}

func TestParseHosts(t *testing.T) {
	hosts, err := ParseHosts(nil, "")
	if err != nil || len(hosts) != 1 || !hosts[0].Local {
		t.Fatalf("default = %+v, %v", hosts, err)
	}

	hosts, err = ParseHosts(nil, "user@server1, user@server2,,")
	if err != nil || len(hosts) != 2 || hosts[1].Name != "server2" {
		t.Fatalf("env = %+v, %v", hosts, err)
	}

	hosts, err = ParseHosts([]string{"local,user@server1", "user@server1"}, "user@ignored")
	if err != nil || len(hosts) != 2 || hosts[0].Name != "local" || hosts[1].Name != "server1" {
		t.Fatalf("flags = %+v, %v", hosts, err)
	}

	hosts, err = ParseHosts([]string{"user@node.a.example", "user@node.b.example", "ssh://u@node.b.example:2222"}, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"node.a.example", "node.b.example", "node.b.example:2222"}
	for i, h := range hosts {
		if h.Name != want[i] {
			t.Errorf("host %d name = %q, want %q", i, h.Name, want[i])
		}
	}

	if _, err := ParseHosts([]string{"ftp://x"}, ""); err == nil {
		t.Error("want error for bad scheme")
	}
}

func TestNewContainer(t *testing.T) {
	tests := []struct {
		name                 string
		cname                string
		labels               map[string]string
		stack, service, slot string
		swarm                bool
	}{
		{
			name:  "swarm replicated",
			cname: "/shop_api.2.abcdef123456",
			labels: map[string]string{
				LabelStackNamespace: "shop",
				LabelSwarmService:   "shop_api",
				LabelSwarmTaskName:  "shop_api.2.abcdef123456",
			},
			stack: "shop", service: "api", slot: "2", swarm: true,
		},
		{
			name:  "swarm global",
			cname: "mon_agent.nodeid123.taskid456",
			labels: map[string]string{
				LabelStackNamespace: "mon",
				LabelSwarmService:   "mon_agent",
				LabelSwarmTaskName:  "mon_agent.nodeid123.taskid456",
			},
			stack: "mon", service: "agent",
		},
		{
			name:  "swarm service without stack",
			cname: "web.1.xyz",
			labels: map[string]string{
				LabelSwarmService:  "web",
				LabelSwarmTaskName: "web.1.xyz",
			},
			stack: NoStack, service: "web", slot: "1", swarm: true,
		},
		{
			name:  "compose",
			cname: "blog-db-1",
			labels: map[string]string{
				LabelComposeProject: "blog",
				LabelComposeService: "db",
				LabelComposeNumber:  "1",
			},
			stack: "blog", service: "db", slot: "1",
		},
		{
			name:   "compose project without service",
			cname:  "/blog-oneoff",
			labels: map[string]string{LabelComposeProject: "blog"},
			stack:  "blog", service: "blog-oneoff",
		},
		{
			name:  "plain",
			cname: "/standalone",
			stack: NoStack, service: "standalone",
		},
	}
	for _, tt := range tests {
		c := NewContainer("server1", "0123456789abcdef", tt.cname, "img", tt.labels, false)
		if c.Stack != tt.stack || c.Service != tt.service || c.Slot != tt.slot || c.SwarmSlot != tt.swarm {
			t.Errorf("%s: got stack=%q service=%q slot=%q swarm=%v", tt.name, c.Stack, c.Service, c.Slot, c.SwarmSlot)
		}
		if c.Name[0] == '/' {
			t.Errorf("%s: name keeps leading slash", tt.name)
		}
		if c.Labels == nil {
			t.Errorf("%s: nil labels", tt.name)
		}
	}
	c := NewContainer("server1", "0123456789abcdef", "x", "", nil, true)
	if c.Key() != "server1/0123456789abcdef" || c.ShortID() != "0123456789ab" || c.ServiceKey() != "server1/-/x" {
		t.Errorf("keys: %q %q %q", c.Key(), c.ShortID(), c.ServiceKey())
	}
}

func TestNamer(t *testing.T) {
	compose := func(id, num string) *Container {
		return NewContainer("server1", id, "blog-web-"+num, "", map[string]string{
			LabelComposeProject: "blog", LabelComposeService: "web", LabelComposeNumber: num,
		}, false)
	}
	n := NewNamer(false)
	a := compose("aaaaaaaaaaaa", "1")
	n.Add(a)
	if got := n.Name(a); got != "blog/web" {
		t.Errorf("single = %q", got)
	}
	b := compose("bbbbbbbbbbbb", "2")
	if got := n.Name(b); got != "blog/web.2" {
		t.Errorf("unregistered sibling = %q", got)
	}
	n.Add(b)
	n.Add(b)
	if got := n.Name(a); got != "blog/web.1" {
		t.Errorf("shared = %q", got)
	}
	n.Remove(b)
	if got := n.Name(a); got != "blog/web" {
		t.Errorf("after remove = %q", got)
	}

	plain1 := NewContainer("server1", "1111111111", "solo", "", nil, false)
	if got := n.Name(plain1); got != "solo" {
		t.Errorf("plain = %q", got)
	}
	noslot1 := NewContainer("server1", "abcdef0123", "x1", "", map[string]string{LabelComposeProject: "p", LabelComposeService: "s"}, false)
	noslot2 := NewContainer("server1", "fedcba9876", "x2", "", map[string]string{LabelComposeProject: "p", LabelComposeService: "s"}, false)
	n.Add(noslot1)
	n.Add(noslot2)
	if got := n.Name(noslot2); got != "p/s.fedcba" {
		t.Errorf("id suffix = %q", got)
	}

	m := NewNamer(true)
	sw := NewContainer("server2", "cccc", "shop_api.3.t", "", map[string]string{
		LabelStackNamespace: "shop", LabelSwarmService: "shop_api", LabelSwarmTaskName: "shop_api.3.t",
	}, false)
	m.Add(sw)
	if got := m.Name(sw); got != "server2:shop/api.3" {
		t.Errorf("swarm multi-host = %q", got)
	}
}

func TestAPITime(t *testing.T) {
	ts := time.Date(2026, 1, 1, 10, 0, 0, 123, time.UTC)
	if got := APITime(ts); got != "1767261600.000000123" {
		t.Errorf("APITime = %q", got)
	}
	if APITime(time.Time{}) != "" {
		t.Error("zero time must give empty string")
	}
	p, err := ParseDockerTime("2026-01-01T10:00:00.1234Z")
	if err != nil || !p.Equal(time.Date(2026, 1, 1, 10, 0, 0, 123400000, time.UTC)) || p.Location() != time.UTC {
		t.Errorf("ParseDockerTime = %v, %v", p, err)
	}
	if _, err := ParseDockerTime("garbage"); err == nil {
		t.Error("want error")
	}
}

func TestCursor(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }

	var c Cursor
	if _, ok := c.Begin(); ok {
		t.Fatal("fresh cursor must not have a since")
	}
	// backlog: everything admitted, including duplicates and non-monotonic times
	for _, l := range []struct {
		ms   int
		line string
	}{{1, "a"}, {2, "b"}, {2, "b"}, {1, "late"}, {3, "c"}, {3, "d"}} {
		if !c.Admit(at(l.ms), Stdout, l.line) {
			t.Fatalf("backlog line %q dropped", l.line)
		}
	}
	since, ok := c.Begin()
	if !ok || !since.Equal(at(3)) {
		t.Fatalf("since = %v, %v", since, ok)
	}
	// follow replays from since (inclusive)
	steps := []struct {
		ms     int
		stream Stream
		line   string
		want   bool
	}{
		{2, Stdout, "b", false}, // before resume point
		{3, Stdout, "c", false}, // already seen at resume point
		{3, Stderr, "d", true},  // same text, other stream: new
		{3, Stdout, "d", false}, // seen
		{3, Stdout, "d", true},  // seen only once
		{4, Stdout, "e", true},  // after resume point
		{3, Stdout, "c", true},  // past the boundary: never dropped
		{4, Stdout, "e", true},  // duplicate content, legitimately new
	}
	for i, s := range steps {
		if got := c.Admit(at(s.ms), s.stream, s.line); got != s.want {
			t.Errorf("step %d (%d %v %q) = %v, want %v", i, s.ms, s.stream, s.line, got, s.want)
		}
	}
	// re-follow: resume at 4 where "e" was admitted twice
	since, _ = c.Begin()
	if !since.Equal(at(4)) || !c.Last().Equal(at(4)) {
		t.Fatalf("since = %v", since)
	}
	for range 2 {
		if c.Admit(at(4), Stdout, "e") {
			t.Error("seen lines at resume must be dropped")
		}
	}
	if !c.Admit(at(4), Stdout, "e") {
		t.Error("third e is new")
	}
	if !c.Admit(at(5), Stdout, "f") {
		t.Error("f is new")
	}
}
