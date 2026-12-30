package chaos

import (
	"strings"
	"testing"
	"time"
)

func TestResourceWindow(t *testing.T) {
	start := time.Unix(1000, 0)
	for _, c := range []struct {
		after time.Duration
		want  string
	}{
		{10 * time.Second, "60s"},
		{90*time.Second + 400*time.Millisecond, "91s"},
		{20 * time.Minute, "1200s"},
	} {
		if got := resourceWindow(start, start.Add(c.after)); got != c.want {
			t.Errorf("after %s: %s, want %s", c.after, got, c.want)
		}
	}
}

func TestResourceQueriesUseTheWindow(t *testing.T) {
	cpuAvg, cpuPeak, rss, backlogs := resourceQueries("300s")
	for _, q := range append([]string{cpuAvg, cpuPeak, rss}, backlogs[0].query, backlogs[1].query, backlogs[2].query) {
		if !strings.Contains(q, "300s") {
			t.Errorf("query %q ignores the window", q)
		}
	}
	if !strings.Contains(backlogs[0].query, "sum by (job, instance) (fleetwire_ingest_consumer_lag)") {
		t.Errorf("lag is not summed over partitions: %s", backlogs[0].query)
	}
}

func TestParseVector(t *testing.T) {
	body := `{"status":"success","data":{"resultType":"vector","result":[
	  {"metric":{"job":"fleetwire-ingest","instance":"ingest-1:9090"},"value":[1,"2.5"]},
	  {"metric":{"job":"fleetwire-ingest","instance":"ingest-2:9090"},"value":[1,"NaN"]},
	  {"metric":{"job":"fleetwire-bridge","instance":"bridge-1:9090"},"value":[1,"7"]}]}}`
	got, err := parseVector(200, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].process != "fleetwire-ingest ingest-1:9090" || got[0].value != 2.5 || got[1].value != 7 {
		t.Fatalf("parsed %+v; a NaN sample must be dropped, not read as 0", got)
	}
	if _, err := parseVector(400, strings.NewReader(`{"status":"error","error":"bad query"}`)); err == nil || !strings.Contains(err.Error(), "bad query") {
		t.Fatalf("an error response gave %v", err)
	}
}

func TestResourceTable(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	rows := []Row{
		{Scenario: "quiet"},
		{Scenario: "ingest-kill", Resources: []Resource{
			{Process: "fleetwire-ingest ingest-1:9090", CPUAvg: f(1.234), CPUPeak: f(2), RSSPeak: f(512 << 20),
				Backlog: map[string]float64{"kafka records behind": 4000, "devices with unpublished acks": 12}},
			{Process: "fleetwire-loadgen x:9466"},
		}},
	}
	got := ResourceTable(rows)
	for _, want := range []string{
		"| ingest-kill | fleetwire-ingest ingest-1:9090 | 1.23 | 2.00 | 512 | 12 devices with unpublished acks, 4000 kafka records behind |",
		"| ingest-kill | fleetwire-loadgen x:9466 | n/a | n/a | n/a | - |",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("table lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "quiet") {
		t.Error("a scenario without figures got rows")
	}
	if ResourceTable([]Row{{Scenario: "a"}}) != "" {
		t.Error("table for no figures is not empty")
	}
}
