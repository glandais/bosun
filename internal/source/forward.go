package source

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/glandais/bosun/internal/model"
)

// RemoteSocket is the Docker socket path forwarded on remote hosts.
const RemoteSocket = "/var/run/docker.sock"

// ForwardCommand returns the argv of the ssh process that forwards the
// remote Docker socket to the local unix socket localSock:
//
//	ssh -o BatchMode=yes -o ConnectTimeout=<s> -o ExitOnForwardFailure=yes
//	    -o StreamLocalBindUnlink=yes -o ServerAliveInterval=15
//	    -o ServerAliveCountMax=3 -o ControlPath=none [-p <port>]
//	    -N -T -L <localSock>:<remoteSock> -- <destination>
//
// One such process (one TCP connection) carries every HTTP connection of a
// host: each one is a forwarded channel, which sshd does not count against
// MaxSessions, so following many containers does not open many ssh
// connections. ControlPath=none keeps a user ControlMaster/ControlPersist
// setup from backgrounding the process.
func ForwardCommand(h model.Host, connectTimeoutSec int, localSock, remoteSock string) []string {
	args := []string{"ssh", "-o", "BatchMode=yes"}
	if connectTimeoutSec > 0 {
		args = append(args, "-o", "ConnectTimeout="+strconv.Itoa(connectTimeoutSec))
	}
	args = append(args,
		"-o", "ExitOnForwardFailure=yes",
		"-o", "StreamLocalBindUnlink=yes",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ControlPath=none",
	)
	if h.Port != 0 {
		args = append(args, "-p", strconv.Itoa(h.Port))
	}
	return append(args, "-N", "-T", "-L", localSock+":"+remoteSock, "--", h.Destination())
}

// sshForward is a running ForwardCommand process and its local socket.
type sshForward struct {
	dir  string
	sock string
	proc *sshConn
}

// liveForwards holds the forwards not closed yet, for CleanupForwards.
var liveForwards sync.Map // *sshForward -> struct{}

// CleanupForwards stops every ssh forward still running and removes its
// temporary directory. It is meant for a process that must exit without
// waiting for the normal shutdown path (watchdog after a signal).
func CleanupForwards() {
	liveForwards.Range(func(k, _ any) bool {
		_ = k.(*sshForward).Close()
		return true
	})
}

// errForwardDied marks a forward whose ssh process exited (or timed out)
// before the local socket appeared: the ssh connection itself failed
// (unreachable host, authentication...), so falling back to another ssh
// transport is useless.
type errForwardDied struct{ err error }

func (e errForwardDied) Error() string { return e.err.Error() }
func (e errForwardDied) Unwrap() error { return e.err }

// startForward starts the forward and waits until its local socket exists.
func startForward(ctx context.Context, h model.Host, timeout time.Duration, argv func(model.Host, int, string, string) []string) (*sshForward, error) {
	dir, err := os.MkdirTemp("", "bosun-")
	if err != nil {
		return nil, fmt.Errorf("%s: %w", h.Target, err)
	}
	sock := filepath.Join(dir, "docker.sock")
	secs := max(int(timeout/time.Second), 1)
	proc, err := startSSH(h, argv(h, secs, sock, RemoteSocket))
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	f := &sshForward{dir: dir, sock: sock, proc: proc}
	liveForwards.Store(f, struct{}{})

	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if _, err := os.Stat(sock); err == nil {
			return f, nil
		}
		select {
		case <-proc.exited:
			if _, err := os.Stat(sock); err == nil {
				// Raced with a successful start: still unusable.
				_ = f.Close()
				return nil, fmt.Errorf("%s: ssh exited", h.Target)
			}
			derr := proc.deathError(errors.New("ssh exited"))
			_ = f.Close()
			return nil, errForwardDied{derr}
		case <-deadline.C:
			msg := proc.stderr.String()
			_ = f.Close()
			if msg != "" {
				return nil, errForwardDied{fmt.Errorf("%s: ssh: timed out after %v: %s", h.Target, timeout, msg)}
			}
			return nil, errForwardDied{fmt.Errorf("%s: ssh: timed out after %v", h.Target, timeout)}
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-tick.C:
		}
	}
}

// Dial opens one connection to the remote Docker socket.
func (f *sshForward) Dial(ctx context.Context, _, _ string) (net.Conn, error) {
	select {
	case <-f.proc.exited:
		return nil, f.proc.deathError(errors.New("ssh exited"))
	default:
	}
	var d net.Dialer
	return d.DialContext(ctx, "unix", f.sock)
}

// Close stops the ssh process and removes the local socket.
func (f *sshForward) Close() error {
	liveForwards.Delete(f)
	_ = f.proc.Close()
	return os.RemoveAll(f.dir)
}
