package source

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/glandais/bosun/internal/model"
)

func fakeArgv(script string) func(model.Host, int) []string {
	return func(model.Host, int) []string { return []string{"sh", "-c", script} }
}

func testHost(t *testing.T) model.Host {
	t.Helper()
	h, err := model.ParseHost("user@server1")
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestSSHConnEcho(t *testing.T) {
	dial := newSSHDialer(testHost(t), 5, fakeArgv("cat"))
	ctx, cancel := context.WithCancel(context.Background())
	conn, err := dial(ctx, "tcp", "docker.invalid:80")
	if err != nil {
		t.Fatal(err)
	}
	cancel() // the dial ctx must not kill an established connection
	if _, err := conn.Write([]byte("ping\n")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping\n" {
		t.Fatalf("read %q, %v", buf, err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal("second Close:", err)
	}
	if _, err := conn.Read(buf); err == nil {
		t.Error("read after close should fail")
	}
}

func TestSSHConnDeadline(t *testing.T) {
	dial := newSSHDialer(testHost(t), 5, fakeArgv("cat"))
	conn, err := dial(context.Background(), "tcp", "x")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	_, err = conn.Read(make([]byte, 1))
	var ne net.Error
	if ne2, ok := errors.AsType[net.Error](err); ok {
		ne = ne2
	}
	if ne == nil || !ne.Timeout() {
		t.Fatalf("want timeout, got %v", err)
	}
}

func TestSSHConnEarlyDeath(t *testing.T) {
	dial := newSSHDialer(testHost(t), 5, fakeArgv(`echo "user@server1: Permission denied (publickey)." >&2; exit 255`))
	conn, err := dial(context.Background(), "tcp", "x")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, err = conn.Read(make([]byte, 10))
	if err == nil || !strings.Contains(err.Error(), "Permission denied (publickey)") {
		t.Fatalf("err = %v", err)
	}
}

func TestSSHConnCloseKillsStubbornProcess(t *testing.T) {
	dial := newSSHDialer(testHost(t), 5, fakeArgv(`trap '' TERM; while :; do sleep 1; done`))
	conn, err := dial(context.Background(), "tcp", "x")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_ = conn.Close()
	if d := time.Since(start); d > killGrace+3*time.Second {
		t.Errorf("Close took %v", d)
	}
}

func TestSSHStartFailure(t *testing.T) {
	dial := newSSHDialer(testHost(t), 5, func(model.Host, int) []string { return []string{"/nonexistent/ssh-binary"} })
	if _, err := dial(context.Background(), "tcp", "x"); err == nil || !strings.Contains(err.Error(), "ssh://user@server1") {
		t.Fatalf("err = %v", err)
	}
}

func TestSSHHandshakeLimit(t *testing.T) {
	// "cat" never writes first, so slots stay held until Close.
	dial := newSSHDialer(testHost(t), 30, fakeArgv("cat"))
	var conns []net.Conn
	for range maxHandshakes {
		c, err := dial(context.Background(), "tcp", "x")
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := dial(ctx, "tcp", "x"); err == nil {
		t.Fatal("fifth concurrent handshake should wait for ctx")
	}
	_ = conns[0].Close()
	c, err := dial(context.Background(), "tcp", "x")
	if err != nil {
		t.Fatal(err)
	}
	conns = append(conns, c)
	for _, c := range conns {
		_ = c.Close()
	}
}

func fakeForward(script string) func(model.Host, int, string, string) []string {
	return func(_ model.Host, _ int, local, _ string) []string {
		return []string{"sh", "-c", script, "sh", local}
	}
}

func TestForwardCommand(t *testing.T) {
	h, err := model.ParseHost("ssh://user@server1:2222")
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(ForwardCommand(h, 7, "/tmp/x/docker.sock", RemoteSocket), " ")
	for _, want := range []string{"BatchMode=yes", "ConnectTimeout=7", "ExitOnForwardFailure=yes", "-p 2222", "-N -T -L /tmp/x/docker.sock:/var/run/docker.sock -- user@server1"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q lacks %q", got, want)
		}
	}
}

func TestForwardStart(t *testing.T) {
	// The fake ssh creates the "socket" file and waits.
	f, err := startForward(context.Background(), testHost(t), 5*time.Second, fakeForward(`touch "$1"; exec sleep 30`))
	if err != nil {
		t.Fatal(err)
	}
	dir := f.dir
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("temp dir left behind: %v", err)
	}
}

func TestForwardDies(t *testing.T) {
	_, err := startForward(context.Background(), testHost(t), 5*time.Second,
		fakeForward(`echo "user@server1: Permission denied (publickey)." >&2; exit 255`))
	var died errForwardDied
	if !errors.As(err, &died) || !strings.Contains(err.Error(), "Permission denied (publickey)") || !strings.Contains(err.Error(), "ssh://user@server1") {
		t.Fatalf("err = %v", err)
	}
}

func TestForwardTimeout(t *testing.T) {
	start := time.Now()
	_, err := startForward(context.Background(), testHost(t), 300*time.Millisecond, fakeForward(`exec sleep 30`))
	var died errForwardDied
	if !errors.As(err, &died) || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 4*time.Second {
		t.Errorf("took %v", time.Since(start))
	}
}

// The remote "docker system dial-stdio" reports a socket permission problem
// on stderr; that message must reach the user instead of the moby client's
// generic "Cannot connect to the Docker daemon" (regression).
func TestConnectReportsRemoteDockerError(t *testing.T) {
	oldFwd, oldSSH := forwardArgv, sshArgv
	t.Cleanup(func() { forwardArgv, sshArgv = oldFwd, oldSSH })
	// The forward "comes up" (its socket file exists) but nothing answers.
	forwardArgv = fakeForward(`touch "$1"; exec sleep 30`)
	sshArgv = fakeArgv(`echo "failed to open the raw stream connection: dial unix /var/run/docker.sock: connect: permission denied" >&2; exit 1`)
	_, err := Connect(context.Background(), testHost(t), 3*time.Second)
	if err == nil {
		t.Fatal("Connect succeeded")
	}
	msg := err.Error()
	if !strings.Contains(msg, "connect: permission denied") || !strings.HasPrefix(msg, "ssh://user@server1: ") || strings.Contains(msg, "Cannot connect") {
		t.Errorf("err = %q", msg)
	}
}

// A forward whose ssh fails is reported as is, without trying dial-stdio.
func TestConnectSSHFailureNoFallback(t *testing.T) {
	oldFwd, oldSSH := forwardArgv, sshArgv
	t.Cleanup(func() { forwardArgv, sshArgv = oldFwd, oldSSH })
	forwardArgv = fakeForward(`echo "ssh: Could not resolve hostname server1: Name or service not known" >&2; exit 255`)
	sshArgv = func(model.Host, int) []string { t.Error("dial-stdio fallback used"); return []string{"false"} }
	_, err := Connect(context.Background(), testHost(t), 3*time.Second)
	if err == nil || !strings.Contains(err.Error(), "Could not resolve hostname") {
		t.Errorf("err = %v", err)
	}
}

func TestSSHConnExitZeroWithMessage(t *testing.T) {
	dial := newSSHDialer(testHost(t), 5, fakeArgv(`echo "remote problem" >&2; exit 0`))
	conn, err := dial(context.Background(), "tcp", "x")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, err = conn.Read(make([]byte, 1))
	if err == nil || err.Error() != "ssh://user@server1: remote problem" {
		t.Errorf("err = %v", err)
	}
}
