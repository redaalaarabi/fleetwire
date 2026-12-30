package chaos

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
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
//	devices/      the devices' state, including results.jsonl
//
// The runner needs no daemon on the remote host, only a POSIX shell and the
// load generator binary.

// sshArgs are the options of every ssh call. BatchMode makes a missing key
// fail at once instead of waiting for a password nobody can type.
var sshArgs = []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=15"}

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

// remoteStartScript is the shell script that starts the load generator
// detached from the ssh session and returns at once. The tenant token is
// read from the first line of stdin, so it never appears in a command line
// on either host.
func remoteStartScript(dir string, bin string, args []string) string {
	q := shellQuote(dir)
	return strings.Join([]string{
		"set -e",
		"IFS= read -r FLEETWIRE_TENANT_TOKEN",
		"export FLEETWIRE_TENANT_TOKEN",
		"mkdir -p " + q,
		"cd " + q,
		"rm -f rc pid",
		// The subshell outlives the ssh session and records the exit
		// status, which is how the runner learns that the process ended.
		// "|| rc=$?" keeps set -e from ending the subshell before it
		// writes the status.
		"( rc=0; sh -c " + shellQuote("echo $$ > pid; exec "+shellQuote(bin)+" "+shellJoin(args)) + " >> loadgen.log 2>&1 < /dev/null || rc=$?; echo $rc > rc ) > /dev/null 2>&1 < /dev/null &",
	}, "\n")
}

// ssh runs a command on the load generator host.
func (r *run) ssh(ctx context.Context, stdin string, script string) ([]byte, error) {
	args := append(append([]string{}, sshArgs...), r.o.LoadgenHost, script)
	cmd := exec.CommandContext(ctx, "ssh", args...) //nolint:gosec // G204: fixed program, the host is the operator's own option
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

// startRemoteLoadgen starts the load generator on the load generator host.
func (r *run) startRemoteLoadgen(ctx context.Context, args []string) error {
	dir := r.remoteDir()
	args = append(args, "-state-dir", path.Join(dir, "devices"))
	script := remoteStartScript(dir, path.Join(r.o.RemoteBin, "fleetwire-loadgen"), args)
	if _, err := r.ssh(ctx, r.tenantTok+"\n", script); err != nil {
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
		_, err := r.ssh(context.WithoutCancel(ctx), "", "kill -"+name+" \"$(cat "+shellQuote(path.Join(dir, "pid"))+")\"")
		return err
	}
	go r.watchRemote(context.WithoutCancel(ctx), p, dir)
	r.loadgen = p
	return nil
}

// remoteLostAfter is how long the runner keeps polling a load generator
// host that does not answer before it gives up on the process.
const remoteLostAfter = 5 * time.Minute

// watchRemote closes p.done when the remote process has ended.
func (r *run) watchRemote(ctx context.Context, p *process, dir string) {
	defer close(p.done)
	lastOK := time.Now()
	for {
		out, err := r.ssh(ctx, "", "cat "+shellQuote(path.Join(dir, "rc"))+" 2>/dev/null || true")
		switch {
		case err != nil:
			if time.Since(lastOK) > remoteLostAfter {
				p.err = fmt.Errorf("lost the load generator host: %w", err)
				return
			}
		default:
			lastOK = time.Now()
			if rc := strings.TrimSpace(string(out)); rc != "" {
				if rc != "0" {
					p.err = fmt.Errorf("exit status %s", rc)
				}
				return
			}
		}
		time.Sleep(time.Second)
	}
}

// fetchRemote copies the scenario's results.jsonl and log from the load
// generator host. A missing results file is not an error here: the caller
// finds out when it reads it.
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

// pruneRemote deletes the scenario's remote directory.
func (r *run) pruneRemote(ctx context.Context) error {
	if _, err := r.ssh(ctx, "", "rm -rf "+shellQuote(r.remoteDir())); err != nil {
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
	out, err := r.ssh(ctx, "", "mkdir -p "+shellQuote(r.o.RemoteDir)+" && stat -f -c %T "+shellQuote(r.o.RemoteDir))
	dir := r.o.RemoteDir
	if err != nil {
		return fmt.Sprintf("on %s (%s), file system unknown", r.o.LoadgenHost, dir)
	}
	if strings.TrimSpace(string(out)) == "tmpfs" {
		return fmt.Sprintf("on tmpfs on %s (%s): the devices' fsyncs do not reach a disk", r.o.LoadgenHost, dir)
	}
	return fmt.Sprintf("on disk on %s (%s), shared by every device", r.o.LoadgenHost, dir)
}

// validateRemote checks the options a remote run needs.
func validateRemote(o Options) error {
	if o.LoadgenHost == "" {
		return nil
	}
	switch {
	case !filepath.IsAbs(o.RemoteDir) || !filepath.IsAbs(o.RemoteBin) || !filepath.IsAbs(o.RemoteCA):
		return errors.New("-remote-dir, -remote-bin and -remote-ca must be absolute paths on the load generator host")
	case strings.HasPrefix(o.LoadgenHost, "-"):
		return fmt.Errorf("-loadgen-host %q looks like an ssh option", o.LoadgenHost)
	case strings.HasPrefix(o.LoadgenListen, "172.31.250.1:") || strings.HasPrefix(o.LoadgenListen, "127.0.0.1:") || strings.HasPrefix(o.LoadgenListen, "localhost:"):
		return fmt.Errorf("-loadgen-metrics %q is local to the stack's host; give the load generator host's own address", o.LoadgenListen)
	}
	if _, err := strconv.Atoi(o.LoadgenListen[strings.LastIndex(o.LoadgenListen, ":")+1:]); err != nil {
		return fmt.Errorf("-loadgen-metrics %q must be host:port", o.LoadgenListen)
	}
	return nil
}
