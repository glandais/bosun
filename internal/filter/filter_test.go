package filter

import (
	"errors"
	"path"
	"testing"

	"github.com/glandais/bosun/internal/model"
)

func ctr(name string, labels map[string]string) *model.Container {
	return model.NewContainer("h", "id-"+name, name, "img", labels, false)
}

func TestMatch(t *testing.T) {
	swarm := ctr("web.1.abc", map[string]string{
		model.LabelStackNamespace: "Shop", model.LabelSwarmService: "Shop_web",
	})
	compose := ctr("db-1", map[string]string{
		model.LabelComposeProject: "blog", model.LabelComposeService: "postgres",
	})
	plain := ctr("standalone", nil)

	tests := []struct {
		name       string
		stacks     []string
		containers []string
		c          *model.Container
		want       bool
	}{
		{"empty", nil, nil, plain, true},
		{"blank ignored", []string{" ", ""}, []string{""}, plain, true},
		{"stack substring ci", []string{"SHO"}, nil, swarm, true},
		{"stack substring miss", []string{"blog"}, nil, swarm, false},
		{"stack glob full match", []string{"sh*"}, nil, swarm, true},
		{"stack glob must be full", []string{"h*"}, nil, swarm, false},
		{"stack dash selects none", []string{"-"}, nil, plain, true},
		{"stack dash excludes stacked", []string{"-"}, nil, swarm, false},
		{"stack OR", []string{"nope", "blog"}, nil, compose, true},
		{"container by name", nil, []string{"standalone"}, plain, true},
		{"container by service", nil, []string{"postgres"}, compose, true},
		{"container glob service", nil, []string{"post*"}, compose, true},
		{"container glob name", nil, []string{"db-?"}, compose, true},
		{"container class", nil, []string{"[a-d]b-1"}, compose, true},
		{"AND both", []string{"blog"}, []string{"postgres"}, compose, true},
		{"AND stack fails", []string{"shop"}, []string{"postgres"}, compose, false},
		{"AND container fails", []string{"blog"}, []string{"redis"}, compose, false},
		{"escaped glob", nil, []string{`db\-1`}, compose, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m, err := Compile(tc.stacks, tc.containers)
			if err != nil {
				t.Fatal(err)
			}
			if got := m.Match(tc.c); got != tc.want {
				t.Errorf("Match = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCompileErrors(t *testing.T) {
	_, err := Compile([]string{"ok", "[abc"}, nil)
	if !errors.Is(err, path.ErrBadPattern) {
		t.Fatalf("stack err = %v", err)
	}
	if got := err.Error(); !contains(got, "[abc") {
		t.Errorf("error %q does not name the pattern", got)
	}
	if _, err := Compile(nil, []string{"x[", "y"}); !errors.Is(err, path.ErrBadPattern) {
		t.Fatalf("container err = %v", err)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestNilAndEmpty(t *testing.T) {
	var m *Matcher
	if !m.Empty() || !m.Match(ctr("a", nil)) {
		t.Error("nil matcher must be empty and match all")
	}
	e, _ := Compile([]string{" "}, nil)
	if !e.Empty() {
		t.Error("blank patterns must compile to an empty matcher")
	}
	f, _ := Compile([]string{"x"}, nil)
	if f.Empty() {
		t.Error("non-empty matcher reported empty")
	}
}
