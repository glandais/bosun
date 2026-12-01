// Package filter decides which containers bosun follows, from the --stack
// and --container flag values.
//
// Owner: C (with package merge).
//
// Matching rules (the contract):
//   - Matching is case-insensitive (pattern and value are lower-cased).
//   - A pattern containing any of the glob characters `*`, `?`, `[` or `\`
//     is a glob with path.Match semantics and must match the whole value.
//     Any other pattern matches when it is a substring of the value.
//   - --stack patterns are matched against Container.Stack ("-" for
//     containers without stack, so `--stack -` selects them).
//   - --container patterns are matched against Container.Name OR
//     Container.Service.
//   - Several values of the same flag are OR-ed; the two flags are AND-ed.
//     A flag with no value does not constrain anything.
//   - Empty patterns (after trimming spaces) are ignored.
package filter

import (
	"fmt"
	"path"
	"strings"

	"github.com/glandais/bosun/internal/model"
)

// pattern is one compiled pattern, already lower-cased.
type pattern struct {
	text string
	glob bool
}

func (p pattern) match(v string) bool {
	if p.glob {
		ok, _ := path.Match(p.text, strings.ToLower(v))
		return ok
	}
	return strings.Contains(strings.ToLower(v), p.text)
}

func anyMatch(ps []pattern, values ...string) bool {
	for _, p := range ps {
		for _, v := range values {
			if p.match(v) {
				return true
			}
		}
	}
	return false
}

func compileAll(kind string, in []string) ([]pattern, error) {
	var out []pattern
	for _, raw := range in {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		t = strings.ToLower(t)
		p := pattern{text: t, glob: strings.ContainsAny(t, "*?[\\")}
		if p.glob {
			if _, err := path.Match(p.text, ""); err != nil {
				return nil, fmt.Errorf("invalid %s pattern %q: %w", kind, raw, err)
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// Matcher is a compiled filter. It is immutable and safe for concurrent use.
// A nil *Matcher matches every container.
type Matcher struct {
	stacks     []pattern
	containers []pattern
}

// Compile validates and compiles the patterns. It returns an error naming
// the offending pattern when a glob is malformed (path.ErrBadPattern).
func Compile(stacks, containers []string) (*Matcher, error) {
	s, err := compileAll("stack", stacks)
	if err != nil {
		return nil, err
	}
	c, err := compileAll("container", containers)
	if err != nil {
		return nil, err
	}
	return &Matcher{stacks: s, containers: c}, nil
}

// Match reports whether c passes the filter. A nil Matcher matches all.
func (m *Matcher) Match(c *model.Container) bool {
	if m == nil {
		return true
	}
	if len(m.stacks) > 0 && !anyMatch(m.stacks, c.Stack) {
		return false
	}
	if len(m.containers) > 0 && !anyMatch(m.containers, c.Name, c.Service) {
		return false
	}
	return true
}

// Empty reports whether the filter has no pattern at all (matches every
// container). A nil Matcher is empty.
func (m *Matcher) Empty() bool {
	return m == nil || len(m.stacks) == 0 && len(m.containers) == 0
}
