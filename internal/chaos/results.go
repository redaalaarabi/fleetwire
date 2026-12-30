package chaos

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

// Machine describes the host the run happened on.
func Machine() string {
	cpu := "unknown CPU"
	if f, err := os.Open("/proc/cpuinfo"); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if k, v, ok := strings.Cut(sc.Text(), ":"); ok && strings.TrimSpace(k) == "model name" {
				cpu = strings.TrimSpace(v)
				break
			}
		}
		_ = f.Close()
	}
	mem := ""
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		f := strings.Fields(strings.SplitN(string(b), "\n", 2)[0])
		if len(f) >= 2 {
			mem = f[1] + " kB RAM"
		}
	}
	osName := ""
	if b, err := os.ReadFile("/etc/os-release"); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(l, "PRETTY_NAME="); ok {
				osName = strings.Trim(v, `"`)
			}
		}
	}
	return fmt.Sprintf("%d vCPU %s, %s, %s", runtime.NumCPU(), cpu, mem, osName)
}

// gitSHA names the commit the results came from, marked -dirty when tracked
// files differ from it, so a table never claims a commit it did not test.
func gitSHA(ctx context.Context, repo string) string {
	ctx = context.WithoutCancel(ctx)
	out, err := exec.CommandContext(ctx, "git", "-C", repo, "rev-parse", "--short=12", "HEAD").Output() //nolint:gosec // G204: fixed program
	if err != nil {
		return "unknown"
	}
	sha := strings.TrimSpace(string(out))
	status, err := exec.CommandContext(ctx, "git", "-C", repo, "status", "--porcelain", "--untracked-files=no").Output() //nolint:gosec // G204: fixed program
	if err != nil || len(bytes.TrimSpace(status)) > 0 {
		sha += "-dirty"
	}
	return sha
}

// Table renders rows as Markdown.
func Table(rows []Row) string {
	var b strings.Builder
	b.WriteString("| Scenario | Devices | Readings | Missing | Duplicates | Gap seqs | Recovery | WAL sync | Result |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|---:|---|---|\n")
	for _, r := range rows {
		res := "PASS"
		if !r.Pass {
			res = "FAIL"
			if r.Note != "" {
				res += " (" + r.Note + ")"
			}
		}
		fmt.Fprintf(&b, "| %s | %d | %d | %d | %d | %d | %s | %s | %s |\n",
			r.Scenario, r.Devices, r.Readings, r.Missing, r.Duplicates, r.GapSeqs, r.Recovery, r.WALSync, res)
	}
	return b.String()
}

// tmpfsMagic is TMPFS_MAGIC from linux/magic.h.
const tmpfsMagic = 0x01021994

// stateLocation says where the devices' local state lives. On one machine
// the devices' fsyncs all reach one disk, where on a real fleet each device
// has its own; a run that keeps the state on tmpfs measures the backend
// without that contention, and the table must say so.
func stateLocation(o Options) string {
	dir := o.StateDir
	if dir == "" {
		dir = o.OutDir
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err == nil && st.Type == tmpfsMagic {
		return fmt.Sprintf("on tmpfs (%s): the devices' fsyncs do not reach a disk", dir)
	}
	return fmt.Sprintf("on disk (%s), shared by every device", dir)
}

// writeResults writes the table for the scenarios done so far. sha is the
// commit the run started from (gitSHA).
func writeResults(ctx context.Context, o Options, stamp, sha string, rows []Row) error {
	if err := os.MkdirAll(o.OutDir, 0o750); err != nil {
		return err
	}
	base := filepath.Join(o.OutDir, stamp+"-"+sha)
	cmdline := fmt.Sprintf("fleetwire-chaos run -devices %d -interval %s -readings %d -wal-sync %s -scenario %s",
		o.Devices, o.Interval, o.Readings, o.WALSync, strings.Join(o.Scenarios, ","))
	if o.StateDir != "" {
		cmdline += " -state-dir " + o.StateDir
	}
	machine, state := Machine(), stateLocation(o)
	loadgenHost, loadgenMachine := "", ""
	if o.LoadgenHost != "" {
		ctx = context.WithoutCancel(ctx)
		r := &run{o: o}
		loadgenMachine = remoteMachine(ctx, r)
		state = remoteStateLocation(ctx, r)
		loadgenHost = fmt.Sprintf("- Load generator host: %s (%s)\n", o.LoadgenHost, loadgenMachine)
		cmdline += fmt.Sprintf(" -loadgen-host %s -loadgen-metrics %s -remote-dir %s -api %s -device-api %s -broker %s",
			o.LoadgenHost, o.LoadgenListen, o.RemoteDir, o.APIURL, o.DeviceAPIURL, o.BrokerURL)
		var offsets []string
		for _, r := range rows {
			if r.ClockOffset != "" {
				offsets = append(offsets, r.Scenario+" "+r.ClockOffset)
			}
		}
		loadgenHost += fmt.Sprintf("- Load generator clock ahead of the stack's by: %s\n", strings.Join(offsets, "; "))
	}
	md := fmt.Sprintf("# Failure test results %s\n\n- Commit: %#q\n- Machine: %s\n%s- Command: %#q\n- Load: %d devices, %d reading(s) every %s each, steady %s before and %s after each fault\n- Device state: %s\n\n%s\nRecovery is the time from the end of the fault to the start of the first 30 s in which every device was connected and the p99 end-to-end delay of newly stored readings stayed under 5 s. It is read from Prometheus, which scrapes every 5 s, so it cannot come out below about 5 to 10 s. Devices counts the devices the checker read back; a run with fewer than it asked for fails. Raw logs, results.jsonl and checker reports are in `raw/%s/` (not committed).\n",
		stamp, sha, machine, loadgenHost, cmdline, o.Devices, o.Readings, o.Interval, o.Steady, o.After, state, Table(rows), stamp)
	if rt := ResourceTable(rows); rt != "" {
		md += "\n## Resources\n\n" + rt + "\nPer process, over the scenario from the moment every device was running until just before the load generator stopped. CPU is in cores: the mean over that time, and the highest 30 s mean. The fleetwire processes and Prometheus are from Prometheus, with memory as the highest resident set size. The \"stack host\" rows are read from /proc on the stack host every 5 s: processes of one name, or of one container, are added up, memory is their private memory plus the largest shared segment, and a process that started and ended between two readings is missed. Backlog is the highest value of the process's own queue; the Kafka figure is the sum over the partitions it owns, sampled every 5 s. n/a means Prometheus had no data.\n"
	}
	if err := os.WriteFile(base+".md", []byte(md), 0o644); err != nil { //nolint:gosec // published results
		return err
	}
	js, err := json.MarshalIndent(map[string]any{"commit": sha, "machine": machine, "loadgen_host": o.LoadgenHost, "loadgen_machine": loadgenMachine, "command": cmdline, "rows": rows}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(base+".json", js, 0o644) //nolint:gosec // published results
}
