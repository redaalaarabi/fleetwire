package chaos

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A remote load generator runs on another host, started and controlled over
// SSH, so that simulating the devices does not compete with the stack for
// CPU. Its control files live in the scenario's remote directory:
//
//	pid           the load generator's process ID
//	rc            its exit status, written when it ends
//	loadgen.log   its output
//	devices/      the devices' state (keys included) and results.jsonl
//
// The runner needs no daemon on the remote host, only a POSIX shell and the
// load generator binary.

// sshArgs are the options of every ssh call. BatchMode makes a missing key
// fail at once instead of waiting for a password nobody can type.
// ControlMaster=no keeps a user's connection sharing from leaving a master
// process that holds the call's pipes open.
var sshArgs = []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=15", "-o", "ControlMaster=no"}

// shellQuote quotes s for a POSIX shell as one word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// shellJoin quotes and joins words.
func shellJoin(words []string) string {
	q := make([]string, len(words))
	for i, w := range words {
		q[i] = shellQuote(w)
	}
	return strings.Join(q, " ")
}

// sshCommand runs script with sh on the load generator host, whatever the
// user's login shell there is.
func (r *run) sshCommand(ctx context.Context, script string) *exec.Cmd {
	args := append(append([]string{}, sshArgs...), "--", r.o.LoadgenHost, "sh -c "+shellQuote(script))
	cmd := exec.CommandContext(ctx, "ssh", args...) //nolint:gosec // G204: fixed program, the host is the operator's own option
	// Its own process group: a Ctrl-C at the terminal must reach the
	// runner, which then stops the remote process, and not cut the
	// connections it needs to do that.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 10 * time.Second
	return cmd
}

// ssh runs script on the load generator host and returns its output.
func (r *run) ssh(ctx context.Context, stdin, script string) ([]byte, error) {
	cmd := r.sshCommand(ctx, script)
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("ssh %s: %w: %s", r.o.LoadgenHost, err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// remoteDir is the scenario's directory on the load generator host.
func (r *run) remoteDir() string { return path.Join(r.o.RemoteDir, r.stamp, r.scenarioName) }

func (r *run) remote() bool { return r.o.LoadgenHost != "" }

// ownDirScript creates root for this user only and refuses one that is not
// theirs. The default is under /var/tmp, which every user of the host can
// write to: someone else's directory there would receive the devices' private
// keys.
func ownDirScript(root string) string {
	q := shellQuote(root)
	return strings.Join([]string{
		"umask 077",
		"mkdir -p " + q,
		"if [ -L " + q + " ] || [ ! -O " + q + " ]; then echo \"$(id -un) does not own \"" + q + "\" (or it is a symlink); refusing to use it\" >&2; exit 1; fi",
	}, "\n")
}

// remoteStartScript is the shell script that starts the load generator
// detached from the ssh session, and returns once its pid is written. The
// tenant token is read from the first line of stdin, so it never appears in
// a command line on either host.
func remoteStartScript(root, dir, bin string, args []string) string {
	q := shellQuote(dir)
	inner := "echo $$ > pid; exec " + shellQuote(bin) + " " + shellJoin(args)
	return strings.Join([]string{
		"set -e",
		"IFS= read -r FLEETWIRE_TENANT_TOKEN",
		"export FLEETWIRE_TENANT_TOKEN",
		ownDirScript(root),
		"mkdir -p " + q,
		"cd " + q,
		"rm -f rc pid",
		// The subshell outlives the ssh session and records the exit
		// status, which is how the runner learns that the process ended.
		// "|| rc=$?" keeps set -e from ending the subshell before it
		// writes the status. It ignores SIGHUP for hosts that send one
		// when the session ends.
		"( trap '' HUP; rc=0; sh -c " + shellQuote(inner) + " >> loadgen.log 2>&1 < /dev/null || rc=$?; echo $rc > rc ) > /dev/null 2>&1 < /dev/null &",
		// A signal sent right after this script returns needs the pid.
		"i=0",
		"while [ ! -s pid ] && [ $i -lt 100 ]; do sleep 0.1; i=$((i+1)); done",
		"[ -s pid ] || { echo 'the load generator wrote no pid' >&2; exit 1; }",
	}, "\n")
}

// remoteWaitScript blocks until the process in dir has ended, and prints its
// exit status, or "lost" when it is gone without one: the host rebooted, or
// something killed the shell that records it.
func remoteWaitScript(dir string) string {
	return strings.Join([]string{
		"cd " + shellQuote(dir) + " || exit 1",
		"pid=$(cat pid) || exit 1",
		"while [ ! -s rc ]; do",
		"  if ! kill -0 \"$pid\" 2>/dev/null; then sleep 2; [ -s rc ] || { echo lost; exit 0; }; fi",
		"  sleep 1",
		"done",
		"cat rc",
	}, "\n")
}

func remoteKillScript(dir, signal string) string {
	return "kill -" + signal + " \"$(cat " + shellQuote(path.Join(dir, "pid")) + ")\""
}

// startRemoteLoadgen starts the load generator on the load generator host.
func (r *run) startRemoteLoadgen(ctx context.Context, args []string) error {
	// A load generator left from an earlier run would hold the port, and
	// the runner would read its device counts as this one's.
	if _, err := r.loadgenStats(ctx); err == nil {
		return fmt.Errorf("something already answers on http://%s/status: stop the load generator left on %s first", r.o.LoadgenListen, r.o.LoadgenHost)
	}
	dir := r.remoteDir()
	args = append(args, "-state-dir", path.Join(dir, "devices"))
	script := remoteStartScript(r.o.RemoteDir, dir, path.Join(r.o.RemoteBin, "fleetwire-loadgen"), args)
	// Not canceled with ctx: cutting the connection half way could leave a
	// process running that the runner does not know about. ssh's own
	// timeouts bound the call.
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if _, err := r.ssh(sctx, r.tenantTok+"\n", script); err != nil {
		// The script may have started it before the connection failed.
		_, _ = r.ssh(context.WithoutCancel(ctx), "", remoteKillScript(dir, "KILL")+" 2>/dev/null || true")
		return fmt.Errorf("start loadgen: %w", err)
	}
	p := &process{done: make(chan struct{}), desc: "on " + r.o.LoadgenHost}
	p.signal = func(sig syscall.Signal) error {
		var name string
		switch sig {
		case syscall.SIGKILL:
			name = "KILL"
		case syscall.SIGTERM:
			name = "TERM"
		default:
			return fmt.Errorf("signal %v is not supported for a remote process", sig)
		}
		_, err := r.ssh(context.WithoutCancel(ctx), "", remoteKillScript(dir, name))
		return err
	}
	go r.watchRemote(context.WithoutCancel(ctx), p, dir)
	r.loadgen = p
	return nil
}

// remoteLostAfter is how long the runner keeps trying to reach a load
// generator host that does not answer before it gives up on the process.
const remoteLostAfter = 5 * time.Minute

// watchRemote closes p.done when the remote process has ended. It holds one
// ssh session open while the process runs: polling with a new connection
// every second would load both machines under test with key exchanges.
func (r *run) watchRemote(ctx context.Context, p *process, dir string) {
	defer close(p.done)
	var failingSince time.Time
	for {
		began := time.Now()
		out, err := r.ssh(ctx, "", remoteWaitScript(dir))
		if err == nil {
			switch rc := strings.TrimSpace(string(out)); rc {
			case "0":
			case "lost":
				p.err = errors.New("the process is gone and left no exit status")
			default:
				p.err = fmt.Errorf("exit status %s", rc)
			}
			return
		}
		// A session that lasted was a working connection that dropped.
		if failingSince.IsZero() || time.Since(began) > time.Minute {
			failingSince = time.Now()
		}
		if time.Since(failingSince) > remoteLostAfter {
			p.err = fmt.Errorf("lost the load generator host: %w", err)
			return
		}
		r.o.Log.Warn("lost the connection that watches the load generator; retrying", "err", err)
		time.Sleep(2 * time.Second)
	}
}

// fetchRemote copies the scenario's results.jsonl and log from the load
// generator host. A missing results file is not fatal here: the caller finds
// out when it reads it.
func (r *run) fetchRemote(ctx context.Context) error {
	dir := r.remoteDir()
	var errs []error
	for _, f := range []struct{ remote, local string }{
		{path.Join(dir, "devices", "results.jsonl"), filepath.Join(r.devDir, "results.jsonl")},
		{path.Join(dir, "loadgen.log"), filepath.Join(r.dir, "loadgen.log")},
	} {
		out, err := r.ssh(ctx, "", "cat "+shellQuote(f.remote))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := os.WriteFile(f.local, out, 0o600); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// pruneRemote deletes the scenario's remote directory, and the run's
// directory with it once that is empty.
func (r *run) pruneRemote(ctx context.Context) error {
	if r.stamp == "" || r.scenarioName == "" {
		return errors.New("prune remote device state: the run has no directory of its own")
	}
	dir := r.remoteDir()
	script := "rm -rf " + shellQuote(dir) + " && { rmdir " + shellQuote(path.Dir(dir)) + " 2>/dev/null || true; }"
	if _, err := r.ssh(ctx, "", script); err != nil {
		return fmt.Errorf("prune remote device state: %w", err)
	}
	return nil
}

// remoteMachine describes the load generator host like Machine does the
// local one.
func remoteMachine(ctx context.Context, r *run) string {
	out, err := r.ssh(ctx, "", `printf '%s vCPU ' "$(nproc)"; awk -F': *' '/^model name/ {printf "%s", $2; exit}' /proc/cpuinfo; awk 'NR==1 {printf ", %s kB RAM", $2}' /proc/meminfo; awk -F= '/^PRETTY_NAME=/ {gsub(/"/, "", $2); printf ", %s", $2}' /etc/os-release`)
	if err != nil {
		return "unknown (" + err.Error() + ")"
	}
	return strings.TrimSpace(string(out))
}

// remoteStateLocation says what kind of filesystem holds the remote devices'
// state, as stateLocation does for a local directory.
func remoteStateLocation(ctx context.Context, r *run) string {
	dir := r.o.RemoteDir
	out, err := r.ssh(ctx, "", ownDirScript(dir)+"\nstat -f -c %T "+shellQuote(dir))
	if err != nil {
		return fmt.Sprintf("on %s (%s), file system unknown", r.o.LoadgenHost, dir)
	}
	if strings.TrimSpace(string(out)) == "tmpfs" {
		return fmt.Sprintf("on tmpfs on %s (%s): the devices' fsyncs do not reach a disk", r.o.LoadgenHost, dir)
	}
	return fmt.Sprintf("on disk on %s (%s), shared by every device", r.o.LoadgenHost, dir)
}

var buildCommit = regexp.MustCompile(`\(commit ([^,)]+)`)

// checkRemoteBinary refuses a load generator on the other host that was
// built from another commit than this one: the results name one commit.
func (r *run) checkRemoteBinary(ctx context.Context) error {
	local, err := exec.CommandContext(ctx, filepath.Join(r.o.BinDir, "fleetwire-loadgen"), "version").Output() //nolint:gosec // G204: our own binary
	if err != nil {
		return fmt.Errorf("local fleetwire-loadgen version: %w", err)
	}
	remote, err := r.ssh(ctx, "", shellQuote(path.Join(r.o.RemoteBin, "fleetwire-loadgen"))+" version")
	if err != nil {
		return fmt.Errorf("remote fleetwire-loadgen version: %w", err)
	}
	l, m := buildCommit.FindStringSubmatch(string(local)), buildCommit.FindStringSubmatch(string(remote))
	if l == nil || m == nil || l[1] != m[1] {
		return fmt.Errorf("fleetwire-loadgen on %s is %q, here it is %q: copy the one built here (scripts/two-host.sh does)",
			r.o.LoadgenHost, strings.TrimSpace(string(remote)), strings.TrimSpace(string(local)))
	}
	return nil
}

// maxClockOffset is how far apart the two hosts' clocks may be. The delay a
// recovery is judged by runs from the device's clock, on the load generator
// host, to the commit, on the stack host: a load generator ahead makes the
// stack look faster than it is.
const maxClockOffset = 500 * time.Millisecond

// clockSample is one exchange with the other host: it said remote between
// our sent and received.
type clockSample struct{ sent, received, remote time.Time }

// clockOffset estimates from the quickest exchange how far the other host's
// clock is ahead of ours, and by how much the estimate can be off.
func clockOffset(samples []clockSample) (offset, uncertainty time.Duration) {
	best := samples[0]
	for _, s := range samples[1:] {
		if s.received.Sub(s.sent) < best.received.Sub(best.sent) {
			best = s
		}
	}
	uncertainty = best.received.Sub(best.sent) / 2
	return best.remote.Sub(best.sent.Add(uncertainty)), uncertainty
}

// clocksAgree reports whether the offset is within maxClockOffset even if
// the estimate is wrong by its whole uncertainty.
func clocksAgree(offset, uncertainty time.Duration) error {
	if offset.Abs()+uncertainty > maxClockOffset {
		return fmt.Errorf("the load generator host's clock is %s ahead of this one (± %s), more than %s apart: synchronize both with NTP",
			offset.Round(time.Millisecond), uncertainty.Round(time.Millisecond), maxClockOffset)
	}
	return nil
}

// measureClock asks the other host for the time over one open session, so
// that setting up the connection is not part of the measurement.
func (r *run) measureClock(ctx context.Context) (offset, uncertainty time.Duration, err error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := r.sshCommand(ctx, "while IFS= read -r _; do date +%s.%N; done")
	in, err := cmd.StdinPipe()
	if err != nil {
		return 0, 0, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return 0, 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, 0, err
	}
	defer func() {
		_ = in.Close()
		if werr := cmd.Wait(); err == nil && werr != nil {
			err = fmt.Errorf("ssh %s: %w", r.o.LoadgenHost, werr)
		}
	}()
	lines := bufio.NewScanner(out)
	var samples []clockSample
	for i := range 6 {
		s := clockSample{sent: time.Now()}
		if _, err := fmt.Fprintln(in); err != nil {
			return 0, 0, fmt.Errorf("read the clock of %s: %w", r.o.LoadgenHost, err)
		}
		if !lines.Scan() {
			return 0, 0, fmt.Errorf("read the clock of %s: no answer", r.o.LoadgenHost)
		}
		s.received = time.Now()
		if s.remote, err = parseUnixTime(lines.Text()); err != nil {
			return 0, 0, fmt.Errorf("read the clock of %s: %w", r.o.LoadgenHost, err)
		}
		// The first exchange includes setting up the session.
		if i > 0 {
			samples = append(samples, s)
		}
	}
	offset, uncertainty = clockOffset(samples)
	return offset, uncertainty, nil
}

// parseUnixTime parses the output of date +%s.%N.
func parseUnixTime(s string) (time.Time, error) {
	sec, frac, ok := strings.Cut(strings.TrimSpace(s), ".")
	a, err1 := strconv.ParseInt(sec, 10, 64)
	b, err2 := strconv.ParseInt(frac, 10, 64)
	if !ok || err1 != nil || err2 != nil || len(frac) != 9 {
		return time.Time{}, fmt.Errorf("date +%%s.%%N answered %q", s)
	}
	return time.Unix(a, b), nil
}

// remoteDefaults fills the paths not given from the ssh user's home
// directory and user ID there: paths an ordinary user can write. A shared
// name in /var/tmp would belong to whoever ran first.
func remoteDefaults(o Options, home, uid string) Options {
	if o.RemoteBin == "" {
		o.RemoteBin = path.Join(home, ".fleetwire", "bin")
	}
	if o.RemoteCA == "" {
		o.RemoteCA = path.Join(home, ".fleetwire", "ca-bundle.pem")
	}
	if o.RemoteDir == "" {
		o.RemoteDir = "/var/tmp/fleetwire-chaos-" + uid
	}
	return o
}

// resolveRemotePaths asks the load generator host for what remoteDefaults
// needs.
func (r *run) resolveRemotePaths(ctx context.Context) (Options, error) {
	out, err := r.ssh(ctx, "", `printf '%s\n%s\n' "$HOME" "$(id -u)"`)
	if err != nil {
		return r.o, err
	}
	home, uid, ok := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if !ok || !path.IsAbs(home) {
		return r.o, fmt.Errorf("home directory and user ID on %s: got %q", r.o.LoadgenHost, out)
	}
	return remoteDefaults(r.o, home, uid), nil
}

// validateRemote checks the options a remote run needs.
func validateRemote(o Options) error {
	if o.LoadgenHost == "" {
		return nil
	}
	for _, p := range []string{o.RemoteDir, o.RemoteBin, o.RemoteCA} {
		if p != "" && !path.IsAbs(p) {
			return errors.New("-remote-dir, -remote-bin and -remote-ca must be absolute paths on the load generator host")
		}
	}
	if strings.HasPrefix(o.LoadgenHost, "-") {
		return fmt.Errorf("-loadgen-host %q looks like an ssh option", o.LoadgenHost)
	}
	host, port, err := net.SplitHostPort(o.LoadgenListen)
	if _, perr := strconv.ParseUint(port, 10, 16); err != nil || perr != nil || host == "" {
		return fmt.Errorf("-loadgen-metrics %q must be host:port", o.LoadgenListen)
	}
	ip := net.ParseIP(host)
	// 172.31.250.1 is the default: the Compose network's gateway, which is
	// the stack's host.
	if host == "localhost" || host == "172.31.250.1" || (ip != nil && (ip.IsLoopback() || ip.IsUnspecified())) {
		return fmt.Errorf("-loadgen-metrics %q does not name the load generator host; give that host's own address", o.LoadgenListen)
	}
	return nil
}
