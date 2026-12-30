package chaos

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Resource is what one process used over a scenario, from Prometheus, or
// from /proc on the stack host for the processes it does not scrape. A
// figure that could not be read is null in the JSON and "n/a" in the table,
// so a missing scrape cannot pass for an idle process.
type Resource struct {
	// Process is the Prometheus job and instance, for example
	// "fleetwire-ingest ingest-1:9090", or "stack host postgres".
	Process string `json:"process"`
	// CPUAvg and CPUPeak are CPU cores in use: the mean over the scenario's
	// load, and the highest 30 s mean within it.
	CPUAvg  *float64 `json:"cpu_cores_avg"`
	CPUPeak *float64 `json:"cpu_cores_peak"`
	// RSSPeak is the highest resident memory in bytes.
	RSSPeak *float64 `json:"rss_bytes_peak"`
	// Backlog holds the highest value of each of the process's own queues,
	// by name: Kafka records behind and devices with unpublished acks for
	// ingest, unconfirmed messages for the bridge. Absent for processes
	// without one.
	Backlog map[string]float64 `json:"backlog_peak,omitempty"`
}

// resourceWindow is the PromQL range of a scenario's load, rounded up to
// whole seconds. It is at least a minute so that the 30 s CPU mean has
// samples under it.
func resourceWindow(loadStart, now time.Time) string {
	d := max(now.Sub(loadStart), time.Minute)
	return strconv.Itoa(int(math.Ceil(d.Seconds()))) + "s"
}

// resourceQueries are the PromQL queries behind a Resource, for a range w.
// Each returns one series per process, with the labels job and instance.
func resourceQueries(w string) (cpuAvg, cpuPeak, rssPeak string, backlogs []backlogQuery) {
	cpuAvg = fmt.Sprintf(`rate(process_cpu_seconds_total[%s])`, w)
	cpuPeak = fmt.Sprintf(`max_over_time(rate(process_cpu_seconds_total[30s])[%s:5s])`, w)
	rssPeak = fmt.Sprintf(`max_over_time(process_resident_memory_bytes[%s])`, w)
	backlogs = []backlogQuery{
		// Lag is per partition; an instance's backlog is their sum at each
		// moment, so the peak is taken of the sum.
		{"kafka records behind", fmt.Sprintf(`max_over_time(sum by (job, instance) (fleetwire_ingest_consumer_lag)[%s:5s])`, w)},
		{"unconfirmed messages", fmt.Sprintf(`max_over_time(fleetwire_bridge_pending_acks[%s])`, w)},
		{"devices with unpublished acks", fmt.Sprintf(`max_over_time(fleetwire_ingest_pending_acks[%s])`, w)},
	}
	return cpuAvg, cpuPeak, rssPeak, backlogs
}

type backlogQuery struct {
	name  string
	query string
}

// resources reads every process's figures for the scenario. It logs and
// returns what it could read: a failed query must not fail a scenario whose
// checker passed.
func (r *run) resources(ctx context.Context) []Resource {
	w := resourceWindow(r.loadStart, time.Now())
	cpuAvg, cpuPeak, rssPeak, backlogs := resourceQueries(w)
	byProc := map[string]*Resource{}
	get := func(proc string) *Resource {
		if byProc[proc] == nil {
			byProc[proc] = &Resource{Process: proc}
		}
		return byProc[proc]
	}
	for _, q := range []struct {
		query string
		set   func(*Resource, float64)
	}{
		{cpuAvg, func(x *Resource, v float64) { x.CPUAvg = &v }},
		{cpuPeak, func(x *Resource, v float64) { x.CPUPeak = &v }},
		{rssPeak, func(x *Resource, v float64) { x.RSSPeak = &v }},
	} {
		samples, err := r.promVector(ctx, q.query)
		if err != nil {
			r.o.Log.Warn("resource query failed", "query", q.query, "err", err)
			continue
		}
		for _, s := range samples {
			q.set(get(s.process), s.value)
		}
	}
	for _, b := range backlogs {
		samples, err := r.promVector(ctx, b.query)
		if err != nil {
			r.o.Log.Warn("backlog query failed", "query", b.query, "err", err)
			continue
		}
		for _, s := range samples {
			x := get(s.process)
			if x.Backlog == nil {
				x.Backlog = map[string]float64{}
			}
			x.Backlog[b.name] = s.value
		}
	}
	out := make([]Resource, 0, len(byProc))
	for _, x := range byProc {
		out = append(out, *x)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Process < out[j].Process })
	return out
}

type vectorSample struct {
	process string
	value   float64
}

// promVector runs an instant query and returns one sample per series that
// has a finite value. The process is "job instance".
func (r *run) promVector(ctx context.Context, query string) ([]vectorSample, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.o.PrometheusURL+"/api/v1/query?query="+url.QueryEscape(query), nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return parseVector(resp.StatusCode, resp.Body)
}

func parseVector(status int, body io.Reader) ([]vectorSample, error) {
	var b struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Value  [2]any            `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(body).Decode(&b); err != nil {
		return nil, fmt.Errorf("decode prometheus response (HTTP %d): %w", status, err)
	}
	if status != http.StatusOK || b.Status != "success" {
		return nil, fmt.Errorf("prometheus: HTTP %d: %s", status, b.Error)
	}
	var out []vectorSample
	for _, res := range b.Data.Result {
		s, _ := res.Value[1].(string)
		v, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		out = append(out, vectorSample{process: res.Metric["job"] + " " + res.Metric["instance"], value: v})
	}
	return out, nil
}

// ResourceTable renders the resource figures of every scenario as
// Markdown; "" when none was recorded.
func ResourceTable(rows []Row) string {
	var b strings.Builder
	for _, r := range rows {
		if len(r.Resources) == 0 {
			continue
		}
		if b.Len() == 0 {
			b.WriteString("| Scenario | Process | CPU avg (cores) | CPU peak (cores) | Memory peak (MiB) | Backlog peak |\n")
			b.WriteString("|---|---|---:|---:|---:|---|\n")
		}
		for _, x := range r.Resources {
			var parts []string
			for _, name := range slices.Sorted(maps.Keys(x.Backlog)) {
				parts = append(parts, fmt.Sprintf("%.0f %s", x.Backlog[name], name))
			}
			backlog := "-"
			if len(parts) > 0 {
				backlog = strings.Join(parts, ", ")
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n", r.Scenario, x.Process,
				num(x.CPUAvg, 1, 2), num(x.CPUPeak, 1, 2), num(x.RSSPeak, 1.0/(1<<20), 0), backlog)
		}
	}
	return b.String()
}

// num formats *v*scale with prec decimals, or "n/a" when it is unknown.
func num(v *float64, scale float64, prec int) string {
	if v == nil {
		return "n/a"
	}
	return strconv.FormatFloat(*v*scale, 'f', prec, 64)
}
