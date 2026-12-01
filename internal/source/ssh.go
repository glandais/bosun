package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/glandais/bosun/internal/model"
)

// SSHCommand returns the argv (argv[0] = "ssh") used to reach the Docker
// daemon of a remote host:
//
//	ssh -o BatchMode=yes -o ConnectTimeout=<s> [-p <port>] -- <destination> docker system dial-stdio
//
// BatchMode=yes makes ssh fail instead of prompting (many ssh processes
// run in parallel; keys must come from ssh-agent or unencrypted key files).
// The user's ~/.ssh/config applies (aliases, ProxyJump, ControlMaster...).
// "--" guarantees the destination is never parsed as an option; ParseHost
// already rejects destinations starting with "-". connectTimeoutSec <= 0
// omits the ConnectTimeout option.
func SSHCommand(h model.Host, connectTimeoutSec int) []string {
	args := []string{"ssh", "-o", "BatchMode=yes"}
	if connectTimeoutSec > 0 {
		args = append(args, "-o", "ConnectTimeout="+strconv.Itoa(connectTimeoutSec))
	}
	if h.Port != 0 {
		args = append(args, "-p", strconv.Itoa(h.Port))
	}
	return append(args, "--", h.Destination(), "docker", "system", "dial-stdio")
}

// NewSSHDialer returns a DialContext function for client.WithDialContext
// that ignores network/addr and, on every call, starts SSHCommand(h, ...) as
// a child process and returns a net.Conn over its stdin (writes) and stdout
// (reads). One HTTP connection = one ssh process; the http.Transport of the
// client keeps idle ones for reuse.
//
// Contract of the returned net.Conn:
//   - Read/Write go to the process stdout/stdin; Close closes stdin, then
//     terminates the process (SIGTERM, then kill after a short grace period)
//     and reaps it. Close is idempotent and safe to call concurrently with
//     Read/Write.
//   - Read deadlines are honoured (SetDeadline/SetReadDeadline) so the HTTP
//     transport can time out; LocalAddr/RemoteAddr return placeholder
//     addresses.
//   - ssh's stderr is captured (last few KiB); when the process exits
//     early, Read returns an error that includes that stderr text (e.g.
//     "Permission denied (publickey)" or the remote docker error), which is
//     what the user will see in EventHostDown.
//   - the process is not tied to the dial ctx lifetime beyond the dial
//     itself (a dial ctx cancelled after success must not kill the
//     connection); it is killed by Close.
//
// To avoid tripping sshd's MaxStartups when dozens of containers are
// followed at once, at most 4 ssh processes per host may be in their
// handshake phase concurrently (the dialer waits, honouring ctx).
func NewSSHDialer(h model.Host, connectTimeoutSec int) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return newSSHDialer(h, connectTimeoutSec, sshArgv)
}

// sshArgv builds the dial-stdio command (replaced by tests).
var sshArgv = SSHCommand

const (
	maxHandshakes = 4
	stderrKeep    = 4 << 10
	killGrace     = 2 * time.Second
)

// newSSHDialer is NewSSHDialer with an injectable command builder (tests).
func newSSHDialer(h model.Host, secs int, argv func(model.Host, int) []string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	slots := make(chan struct{}, maxHandshakes)
	// A handshake slot is released on the first byte from the process, when
	// it exits, when the conn is closed, or after this delay.
	hold := time.Duration(secs) * time.Second
	if hold <= 0 {
		hold = DefaultConnectTimeout
	}
	return func(ctx context.Context, _, _ string) (net.Conn, error) {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		c, err := startSSH(h, argv(h, secs))
		if err != nil {
			<-slots
			return nil, err
		}
		c.releaseSlot = func() { <-slots }
		c.slotTimer = time.AfterFunc(hold, c.release)
		go func() {
			<-c.exited
			c.release()
		}()
		return c, nil
	}
}

// tailBuffer keeps the last stderrKeep bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > stderrKeep {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-stderrKeep:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

type sshAddr string

func (sshAddr) Network() string  { return "ssh" }
func (a sshAddr) String() string { return string(a) }

// sshConn is a net.Conn over the stdin/stdout pipes of an ssh process.
type sshConn struct {
	addr   sshAddr
	cmd    *exec.Cmd
	rd     *os.File // process stdout (our read end)
	wr     *os.File // process stdin (our write end)
	stderr *tailBuffer

	exited  chan struct{} // closed once the process has been reaped
	waitErr error         // valid after exited is closed

	closeOnce sync.Once
	closed    chan struct{}

	slotOnce    sync.Once
	releaseSlot func()
	slotTimer   *time.Timer
}

func startSSH(h model.Host, argv []string) (*sshConn, error) {
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		_ = inR.Close()
		_ = inW.Close()
		return nil, err
	}
	tail := &tailBuffer{}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin = inR
	cmd.Stdout = outW
	cmd.Stderr = tail
	setPdeathsig(cmd)
	c := &sshConn{
		addr:   sshAddr(h.Target),
		cmd:    cmd,
		rd:     outR,
		wr:     inW,
		stderr: tail,
		exited: make(chan struct{}),
		closed: make(chan struct{}),
	}
	// Start and Wait run on one locked OS thread: Pdeathsig fires when the
	// thread that forked the child exits, and the Go runtime may otherwise
	// retire that thread at any time. The thread lives until the child is
	// reaped.
	started := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		err := cmd.Start()
		started <- err
		if err != nil {
			return
		}
		c.waitErr = cmd.Wait()
		close(c.exited)
	}()
	err = <-started
	// The child has its own copies now.
	_ = inR.Close()
	_ = outW.Close()
	if err != nil {
		_ = inW.Close()
		_ = outR.Close()
		return nil, fmt.Errorf("%s: start %s: %w", h.Target, argv[0], err)
	}
	return c, nil
}

func (c *sshConn) release() {
	c.slotOnce.Do(func() {
		if c.slotTimer != nil {
			c.slotTimer.Stop()
		}
		if c.releaseSlot != nil {
			c.releaseSlot()
		}
	})
}

// deathError builds the error reported when the process went away.
func (c *sshConn) deathError(cause error) error {
	select {
	case <-c.closed:
		return net.ErrClosed
	default:
	}
	select {
	case <-c.exited:
	case <-time.After(2 * time.Second):
	}
	msg := c.stderr.String()
	select {
	case <-c.exited:
		if c.waitErr == nil && msg == "" {
			return cause
		}
		if msg == "" {
			return fmt.Errorf("%s: %w", c.addr, c.waitErr)
		}
		if c.waitErr == nil {
			// e.g. "docker system dial-stdio" failing to reach the socket
			// prints its reason and exits 0.
			return fmt.Errorf("%s: %s", c.addr, msg)
		}
		return fmt.Errorf("%s: %s (%w)", c.addr, msg, c.waitErr)
	default:
		if msg != "" {
			return fmt.Errorf("%s: %s: %w", c.addr, msg, cause)
		}
		return cause
	}
}

func (c *sshConn) Read(p []byte) (int, error) {
	n, err := c.rd.Read(p)
	if n > 0 {
		c.release()
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return n, &net.OpError{Op: "read", Net: "ssh", Err: os.ErrDeadlineExceeded}
	}
	if err != nil {
		c.release()
		if errors.Is(err, os.ErrClosed) {
			return n, net.ErrClosed
		}
		return n, c.deathError(err)
	}
	return n, err
}

func (c *sshConn) Write(p []byte) (int, error) {
	n, err := c.wr.Write(p)
	switch {
	case err == nil:
	case errors.Is(err, os.ErrDeadlineExceeded):
		return n, &net.OpError{Op: "write", Net: "ssh", Err: os.ErrDeadlineExceeded}
	case errors.Is(err, os.ErrClosed):
		return n, net.ErrClosed
	case errors.Is(err, syscall.EPIPE):
		return n, c.deathError(err)
	}
	return n, err
}

// Close closes stdin, terminates the process (SIGTERM, then kill after a
// grace period) and reaps it. It is idempotent and concurrency-safe.
func (c *sshConn) Close() error {
	c.closeOnce.Do(func() {
		close(c.closed)
		_ = c.wr.Close()
		select {
		case <-c.exited:
		default:
			_ = c.cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-c.exited:
			case <-time.After(killGrace):
				_ = c.cmd.Process.Kill()
				<-c.exited
			}
		}
		_ = c.rd.Close()
		c.release()
	})
	return nil
}

func (c *sshConn) LocalAddr() net.Addr  { return sshAddr("local") }
func (c *sshConn) RemoteAddr() net.Addr { return c.addr }

func (c *sshConn) SetDeadline(t time.Time) error {
	e1 := c.rd.SetReadDeadline(t)
	e2 := c.wr.SetWriteDeadline(t)
	return errors.Join(ignoreClosed(e1), ignoreClosed(e2))
}
func (c *sshConn) SetReadDeadline(t time.Time) error  { return ignoreClosed(c.rd.SetReadDeadline(t)) }
func (c *sshConn) SetWriteDeadline(t time.Time) error { return ignoreClosed(c.wr.SetWriteDeadline(t)) }

func ignoreClosed(err error) error {
	if errors.Is(err, os.ErrClosed) {
		return nil
	}
	return err
}

var _ io.ReadWriteCloser = (*sshConn)(nil)
