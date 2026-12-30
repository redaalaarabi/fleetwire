package chaos

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Prometheus knows only fleetwire's own processes. PostgreSQL, Kafka,
// Mosquitto, Toxiproxy and Docker itself are read from /proc on the stack
// host, where the runner runs; a container's processes are on it too.

const (
	// hostSampleEvery is the sampling interval of /proc.
	hostSampleEvery = 5 * time.Second
	// hostPeakSamples intervals make the 30 s the CPU peak is taken over,
	// as for the Prometheus figures.
	hostPeakSamples = 6
	// ticksPerSecond is USER_HZ, the unit of the CPU times in /proc.
	ticksPerSecond = 100
)

// hostEntry names the whole stack host in the resource table.
const hostEntry = "stack host, all processes"

// procReading is one process at one moment.
type procReading struct {
	group     string
	start     uint64 // start time, which tells a reused pid apart
	ticks     uint64 // user and system CPU time
	anon, shm uint64 // resident bytes, private and shared memory
}

type hostReading struct {
	at    time.Time
	procs map[int]procReading
	// busy is the CPU time all CPUs have not been idle, used the memory in
	// use, both of the whole host.
	busy, used uint64
}

// readHost reads every process from proc (the file system at /proc).
// services maps a container ID to its Compose service.
func readHost(proc fs.FS, services map[string]string, now time.Time) hostReading {
	h := hostReading{at: now, procs: map[int]procReading{}}
	entries, err := fs.ReadDir(proc, ".")
	if err != nil {
		return h
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		// A process that ends while being read is skipped.
		if p, ok := readProc(proc, e.Name(), services); ok {
			h.procs[pid] = p
		}
	}
	if b, err := fs.ReadFile(proc, "stat"); err == nil {
		line, _, _ := strings.Cut(string(b), "\n")
		// cpu user nice system idle iowait irq softirq steal ...; guest
		// time is already in user and nice.
		for i, f := range strings.Fields(line) {
			if i >= 1 && i <= 8 && i != 4 && i != 5 {
				h.busy += atou(f)
			}
		}
	}
	if b, err := fs.ReadFile(proc, "meminfo"); err == nil {
		total, free := kbField(b, "MemTotal:"), kbField(b, "MemAvailable:")
		if total > free {
			h.used = total - free
		}
	}
	return h
}

func readProc(proc fs.FS, pid string, services map[string]string) (procReading, bool) {
	var p procReading
	stat, err := fs.ReadFile(proc, pid+"/stat")
	if err != nil {
		return p, false
	}
	// "pid (comm) state ..."; comm may itself contain spaces and ")".
	open, end := bytes.IndexByte(stat, '('), bytes.LastIndexByte(stat, ')')
	if open < 0 || end < open {
		return p, false
	}
	comm := string(stat[open+1 : end])
	f := strings.Fields(string(stat[end+1:]))
	if len(f) < 20 {
		return p, false
	}
	// Fields 14, 15 and 22 of proc(5); f starts at field 3.
	p.ticks, p.start = atou(f[11])+atou(f[12]), atou(f[19])
	status, err := fs.ReadFile(proc, pid+"/status")
	if err != nil {
		return p, false
	}
	p.anon, p.shm = kbField(status, "RssAnon:"), kbField(status, "RssShmem:")
	p.group = comm
	if cg, err := fs.ReadFile(proc, pid+"/cgroup"); err == nil {
		for id, svc := range services {
			if bytes.Contains(cg, []byte(id)) {
				p.group = svc
				break
			}
		}
	}
	return p, true
}

// fromPrometheus reports whether group's figures come from Prometheus.
func fromPrometheus(group string) bool {
	return strings.HasPrefix(group, "fleetwire") || group == "api" || group == "prometheus" ||
		strings.HasPrefix(group, "bridge-") || strings.HasPrefix(group, "ingest-")
}

func atou(s string) uint64 {
	v, _ := strconv.ParseUint(s, 10, 64)
	return v
}

// kbField is the value in bytes of a "Name:  123 kB" line.
func kbField(b []byte, name string) uint64 {
	for line := range strings.Lines(string(b)) {
		if v, ok := strings.CutPrefix(line, name); ok {
			if f := strings.Fields(v); len(f) > 0 {
				return atou(f[0]) * 1024
			}
		}
	}
	return 0
}

// summarizeHost turns the readings into one Resource per process name, and
// one for the whole host. Processes that used next to nothing are left out,
// containers aside. A process that started and ended between two readings is
// not seen.
func summarizeHost(readings []hostReading, services map[string]string) []Resource {
	if len(readings) < 2 {
		return nil
	}
	type group struct {
		ticks []uint64 // per interval
		mem   uint64
	}
	groups := map[string]*group{}
	get := func(name string) *group {
		if groups[name] == nil {
			groups[name] = &group{ticks: make([]uint64, len(readings)-1)}
		}
		return groups[name]
	}
	for i, h := range readings {
		anon, shm := map[string]uint64{}, map[string]uint64{}
		for pid, p := range h.procs {
			if fromPrometheus(p.group) {
				continue
			}
			g := get(p.group)
			anon[p.group] += p.anon
			// Shared memory is one segment that many processes map
			// (PostgreSQL's shared buffers): count it once.
			shm[p.group] = max(shm[p.group], p.shm)
			if i == 0 {
				continue
			}
			before, ok := readings[i-1].procs[pid]
			switch {
			case ok && before.start == p.start && p.ticks >= before.ticks:
				g.ticks[i-1] += p.ticks - before.ticks
			case !ok || before.start != p.start:
				g.ticks[i-1] += p.ticks
			}
		}
		for name, a := range anon {
			g := get(name)
			g.mem = max(g.mem, a+shm[name])
		}
		all := get(hostEntry)
		all.mem = max(all.mem, h.used)
		if i > 0 && h.busy >= readings[i-1].busy {
			all.ticks[i-1] = h.busy - readings[i-1].busy
		}
	}
	cores := func(ticks []uint64, from, to int) float64 {
		var sum uint64
		for _, t := range ticks[from:to] {
			sum += t
		}
		d := readings[to].at.Sub(readings[from].at).Seconds()
		if d <= 0 {
			return 0
		}
		return float64(sum) / ticksPerSecond / d
	}
	containers := map[string]bool{}
	for _, svc := range services {
		containers[svc] = true
	}
	var out []Resource
	for name, g := range groups {
		n := len(g.ticks)
		avg, peak := cores(g.ticks, 0, n), 0.0
		w := min(hostPeakSamples, n)
		for from := 0; from+w <= n; from++ {
			peak = max(peak, cores(g.ticks, from, from+w))
		}
		if name != hostEntry && !containers[name] && avg < 0.01 && g.mem < 32<<20 {
			continue
		}
		mem := float64(g.mem)
		label := name
		if name != hostEntry {
			label = "stack host " + name
		}
		out = append(out, Resource{Process: label, CPUAvg: &avg, CPUPeak: &peak, RSSPeak: &mem})
	}
	slices.SortFunc(out, func(a, b Resource) int { return strings.Compare(a.Process, b.Process) })
	return out
}

// hostSampler reads the stack host until stopped.
type hostSampler struct {
	stopc    chan struct{}
	done     chan struct{}
	once     sync.Once
	services map[string]string
	readings []hostReading // the goroutine's until done is closed
}

func startHostSampler(proc fs.FS, services map[string]string, every time.Duration) *hostSampler {
	s := &hostSampler{stopc: make(chan struct{}), done: make(chan struct{}), services: services}
	go func() {
		defer close(s.done)
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			s.readings = append(s.readings, readHost(proc, services, time.Now()))
			select {
			case <-s.stopc:
				return
			case <-t.C:
			}
		}
	}()
	return s
}

// stop ends the sampling and returns the figures; later calls return the
// same ones.
func (s *hostSampler) stop() []Resource {
	s.once.Do(func() { close(s.stopc) })
	<-s.done
	return summarizeHost(s.readings, s.services)
}

// containerServices maps the running containers' IDs to their Compose
// services, so that the three Kafka brokers are told apart. Empty when
// Compose cannot say; the processes are then grouped by name.
func (r *run) containerServices(ctx context.Context) map[string]string {
	out, err := r.composeCmd(ctx, "ps", "--format", "json").Output()
	if err != nil {
		r.o.Log.Warn("list containers", "err", err)
		return nil
	}
	services := map[string]string{}
	for _, line := range bytes.Split(bytes.TrimSpace(out), []byte("\n")) {
		var e psEntry
		if json.Unmarshal(line, &e) == nil && e.ID != "" && e.Service != "" {
			services[e.ID] = e.Service
		}
	}
	return services
}

// hostProc is where the stack host's processes are read.
func hostProc() fs.FS { return os.DirFS("/proc") }
