# bosun

bosun follows the logs of all Docker containers, pretty-printed, on the local
daemon and/or on several remote daemons reached over SSH, merged into one
time-ordered stream.

## Install

With Homebrew (macOS and Linux):

```sh
brew install --cask glandais/tap/bosun

# Later, to update
brew update && brew upgrade --cask bosun
```

The macOS binaries are not signed or notarized, so the cask removes their
quarantine attribute after installation.

With Go:

```sh
go install github.com/glandais/bosun/cmd/bosun@latest
```

Or download a binary (linux and darwin, amd64 and arm64) from the
[releases page](https://github.com/glandais/bosun/releases) and check it
against `checksums.txt`. On macOS, a binary downloaded with a browser may be
blocked by Gatekeeper; to allow it, run
`xattr -d com.apple.quarantine ./bosun`.

## Usage

```
bosun [flags]          follow logs (default command)
bosun ls [flags]       list hosts / stacks / containers that match the filters, then exit
bosun version
```

| Flag | Description |
| --- | --- |
| `-H, --host <target>` | Repeatable. `local` (default when none is given), `user@host` or `ssh://user@host[:port]`. Also read from `BOSUN_HOSTS` (comma separated). |
| `-s, --stack <pattern>` | Repeatable. Match on the stack name. |
| `-c, --container <pattern>` | Repeatable. Match on the container name or the service name. |
| `--since <duration>` | Backlog shown at startup. Default `2m`. |
| `--no-follow` | Print the backlog and exit. |
| `--color auto\|always\|never` | `auto` colours only when stdout is a TTY and honours `NO_COLOR`. |
| `--raw` | Print the application line untouched (still prefixed with time and source). |
| `--utc` | Show times in UTC instead of local time. |

### Examples

```sh
# Local daemon, last 2 minutes, then follow
bosun

# Two remote daemons plus the local one, merged
bosun -H local -H user@server1 -H ssh://user@server2:2222

# Same thing through the environment
BOSUN_HOSTS=user@server1,user@server2 bosun

# Only the "web" stack, containers whose name or service contains "api"
bosun -s web -c api

# Last 30 minutes of one stack, no follow, no colour
bosun --since 30m --no-follow --color never -s 'prod-*'

# See what would be followed
bosun ls -H user@server1
```

### Filters

- Patterns use glob semantics (`path.Match`) and are case-insensitive.
- A pattern without glob characters (`*`, `?`, `[`) is a substring match.
- Several values of the same flag are OR-ed; different flags are AND-ed.

The stack is the label `com.docker.stack.namespace` (swarm), else
`com.docker.compose.project` (compose), else `-`. The service is the swarm
service name (without the `<stack>_` prefix), else the compose service, else
the container name.

## Output

```
HH:MM:SS.mmm source LEVEL message  key=value ...
```

- The source is `<stack>/<service>`, with `.<slot>` for swarm tasks or when
  several containers share a service, and prefixed by a short host name when
  more than one host is in use. Each source has a stable colour.
- JSON lines, logfmt lines and plain text are detected. Time, level and
  message are extracted when present; the remaining fields are shown dimmed as
  `key=value`. The application timestamp is dropped, since Docker's is shown.
- Lines already containing ANSI escapes are kept as is when colour is on and
  stripped when it is off.
- Lines written to stderr without a detectable level get a discreet `!` in
  the level column (never a fake `ERROR`).
- Continuation lines (stack traces, indented lines, empty lines) keep their
  container prefix.

`bosun ls` prints one row per running container that matches the filters,
grouped by stack:

```
HOST     STACK  SERVICE  CONTAINER       ID            IMAGE
server1  blog   web      blog-web-1      0123456789ab  nginx:1.27
server1  shop   api      shop_api.1.xyz  89abcdef0123  shop/api:2
server1  -      solo     solo            456789abcdef  busybox
```

Problems with a host (unreachable, permission denied, reconnection) are
reported on stderr as `bosun: <host>: <message>`.

### Terminal status

When stderr is a terminal, bosun reports its state with the
[Program Status Protocol](https://www.superlogical.com/rex/docs/build/program-status)
(OSC 7501), which terminals such as Rex and iTerm2 can show in their
interface; other terminals ignore it. Nothing is reported when `TERM=dumb`,
and the reports never go to stdout.

| State | When |
| --- | --- |
| `working` | Reading the backlog, then following; the message gives the number of containers, the error count and the unreachable hosts |
| `done` | Normal end (`--no-follow`, `ls`, closed output) |
| `idle` | Stopped by a signal (Ctrl-C) |
| `error` | Exit code 1, with the reason |

The error count covers the lines detected as `ERROR` or `FATAL` since bosun
started following (not the backlog), with the time and source of the last one:
`Following 5 containers, 12 errors, last 14:32 shop/api`. The text of the lines
is never reported, and error lines do not change the state.

## Ordering

Lines are always ordered by the timestamp assigned by the Docker daemon, never
by the application's own timestamp. At startup the backlog of all containers
is sorted globally, then live lines go through a short reorder window
(about 250 ms) so that output stays ordered across containers and hosts. Order
inside one container is never changed.

Limits: timestamps from different hosts come from different clocks. With clock
skew between hosts, lines from different hosts can be interleaved in an order
that does not match real time; keep the hosts synchronised (NTP). A line
arriving later than the reorder window is printed immediately, out of order.

## Requirements

- Local daemon: access to the Docker socket.
- Remote hosts, over SSH (the system `ssh` client, so `~/.ssh/config`
  aliases, users, ports and `ProxyJump` apply):
  - key authentication usable non-interactively (`BatchMode=yes`), for example
    a key loaded in `ssh-agent`; no password or passphrase prompt is possible;
  - the SSH user must be allowed to use the Docker socket (for example member
    of the `docker` group).
  - bosun runs one `ssh` process per host that forwards the remote
    `/var/run/docker.sock` to a private local socket, so all the log streams
    of a host share one SSH connection. This needs stream local forwarding
    to be allowed by the server (`AllowStreamLocalForwarding`, the default).
    When the daemon cannot be reached that way (other socket path,
    forwarding disabled), bosun falls back to running
    `docker system dial-stdio` on the host, one SSH connection per log
    stream, which needs the `docker` CLI there.
- bosun only reads: it lists and inspects containers, reads logs and watches
  events. It never starts, stops, removes or executes anything.
- A host that fails (SSH down, permission denied) is reported on stderr and
  retried with backoff; the other hosts keep being followed. When following,
  bosun only gives up (exit code 1) if no host at all could be reached at
  startup. Containers that
  start or stop after launch are picked up or dropped automatically.

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | Normal end, SIGINT/SIGTERM, or closed output (`bosun \| head`) |
| 1 | Runtime error: with `--no-follow` or `ls`, at least one host failed; when following, no host could be reached at startup |
| 2 | Usage error |

## Development

```sh
go build ./cmd/bosun
go vet ./...
go test -race ./...
golangci-lint run
```

Releases are automated with [semantic-release](https://semantic-release.gitbook.io/):
once CI passes on `main`, the next version is computed from the
[Conventional Commits](https://www.conventionalcommits.org/) since the last tag
(`fix:` → patch, `feat:` → minor, `BREAKING CHANGE:` → major), the tag and the
GitHub release are created, and GoReleaser attaches the binaries and updates the
cask in [glandais/homebrew-tap](https://github.com/glandais/homebrew-tap).

Updating the cask needs the `HOMEBREW_TAP_TOKEN` repository secret: a
fine-grained personal access token with read and write access to the contents
of `homebrew-tap`. Renew it before it expires, otherwise the cask is no longer
updated.

## License

[Apache License 2.0](LICENSE)
