package chaos

import (
	"fmt"
	"testing"
	"testing/fstest"
	"time"
)

// fakeProc is a /proc with one process per entry.
type fakeProcess struct {
	comm             string
	ticks, anon, shm uint64
	cgroup           string
}

func fakeProc(busy uint64, procs map[int]fakeProcess) fstest.MapFS {
	m := fstest.MapFS{
		"stat":    {Data: fmt.Appendf(nil, "cpu  %d 0 0 999 999 0 0 0 0 0\ncpu0 1\n", busy)},
		"meminfo": {Data: []byte("MemTotal: 1000 kB\nMemFree: 1 kB\nMemAvailable: 400 kB\n")},
		"uptime":  {Data: []byte("1 1\n")},
	}
	for pid, p := range procs {
		d := fmt.Sprintf("%d/", pid)
		m[d+"stat"] = &fstest.MapFile{Data: fmt.Appendf(nil, "%d (%s) S 1 1 1 0 -1 0 0 0 0 0 %d 0 0 0 20 0 1 0 77 0 0\n", pid, p.comm, p.ticks)}
		m[d+"status"] = &fstest.MapFile{Data: fmt.Appendf(nil, "Name: x\nRssAnon: %d kB\nRssShmem: %d kB\n", p.anon, p.shm)}
		m[d+"cgroup"] = &fstest.MapFile{Data: []byte("0::" + p.cgroup + "\n")}
	}
	return m
}

func TestHostFigures(t *testing.T) {
	services := map[string]string{"abc123": "kafka-1", "def456": "ingest-1"}
	at := func(s int) time.Time { return time.Unix(int64(1000+s), 0) }
	procs := func(ticks uint64) map[int]fakeProcess {
		return map[int]fakeProcess{
			10: {comm: "postgres", ticks: ticks, anon: 40_000, shm: 500_000},
			11: {comm: "postgres", ticks: ticks, anon: 10_000, shm: 400_000},
			20: {comm: "java", ticks: 2 * ticks, anon: 1000, cgroup: "/system.slice/docker-abc123.scope"},
			// Covered by Prometheus.
			30: {comm: "service", ticks: ticks, anon: 90_000, cgroup: "/system.slice/docker-def456.scope"},
			31: {comm: "fleetwire-loadg", ticks: ticks, anon: 90_000},
			// Idle and small.
			40: {comm: "sleep (x) y", anon: 1},
		}
	}
	got := summarizeHost([]hostReading{
		readHost(fakeProc(0, procs(100)), services, at(0)),
		readHost(fakeProc(1000, procs(600)), services, at(5)),
	}, services)
	want := map[string][2]float64{
		// Two processes, 500 ticks each in 5 s; private memory added up,
		// the shared segment counted once.
		"stack host postgres": {2, (40_000 + 10_000 + 500_000) * 1024},
		"stack host kafka-1":  {2, 1000 * 1024},
		hostEntry:             {2, 600 * 1024},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d rows: %+v", len(got), got)
	}
	for _, r := range got {
		w, ok := want[r.Process]
		if !ok || *r.CPUAvg != w[0] || *r.CPUPeak != w[0] || *r.RSSPeak != w[1] {
			t.Errorf("%s: cpu %v, peak %v, memory %v; want %v", r.Process, *r.CPUAvg, *r.CPUPeak, *r.RSSPeak, w)
		}
	}
	if summarizeHost(nil, nil) != nil {
		t.Error("figures from no readings")
	}
}

func TestHostSampler(t *testing.T) {
	s := startHostSampler(hostProc(), nil, 10*time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	got := s.stop()
	if len(got) == 0 || len(s.stop()) != len(got) {
		t.Fatalf("figures: %d, then %d", len(got), len(s.stop()))
	}
}
