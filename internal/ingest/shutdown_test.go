package ingest

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/redaalaarabi/fleetwire/internal/tenantkey"
)

// A shutdown ends the poll loop between a poll and the release of the
// rebalance that the poll blocks. Closing the client then has to release it,
// or leaving the group never returns and the service is killed instead of
// draining its acks.
func TestRunReturnsOnShutdown(t *testing.T) {
	cluster, err := kfake.NewCluster(kfake.SeedTopics(1, UplinkTopic))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cluster.Close)
	log := slog.New(slog.DiscardHandler)
	s, err := New(Config{
		Kafka: []kgo.Opt{kgo.SeedBrokers(cluster.ListenAddrs()...)},
		// Nothing listens here; the publisher retries in the background.
		MQTTURL: "mqtt://127.0.0.1:1", InstanceID: "test",
	}, nil, tenantkey.New(nil, nil, log), log, prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	polled := make(chan struct{})
	s.proc = &fakeProc{fn: func(int) (Outcome, error) {
		close(polled)
		return Outcome{}, nil
	}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	// One record through the loop: the group is joined and polling.
	rec := &kgo.Record{Topic: UplinkTopic, Key: []byte(uuid.NewString())}
	producer, err := kgo.NewClient(kgo.SeedBrokers(cluster.ListenAddrs()...))
	if err != nil {
		t.Fatal(err)
	}
	defer producer.Close()
	if err := producer.ProduceSync(ctx, rec).FirstErr(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-polled:
	case <-time.After(30 * time.Second):
		t.Fatal("the record was never processed")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Run did not return after its context ended")
	}
}
