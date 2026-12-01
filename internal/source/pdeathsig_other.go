//go:build !linux

package source

import "os/exec"

// setPdeathsig is a no-op: only Linux can tie a child's life to its parent's.
// Elsewhere an ssh child may outlive a bosun that was killed with SIGKILL.
func setPdeathsig(*exec.Cmd) {}
