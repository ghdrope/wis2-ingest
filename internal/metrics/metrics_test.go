package metrics

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ghdrope/wis2-ingest/pkg/testhelper"
)

// New registers an exporter in the global Prometheus registry, and calling
// it twice in one process makes the /metrics endpoint fail with duplicate
// target_info samples. Production calls it once per process, so tests share
// a single instance too.
var (
	sharedOnce    sync.Once
	sharedMetrics *Metrics
	sharedHandler http.Handler
	sharedErr     error
)

// topicSeq makes uniqueTopic return a new topic on every call.
var topicSeq atomic.Int64

// uniqueTopic returns base with a unique suffix, so counters start from zero
// even when the tests run more than once (-count > 1).
func uniqueTopic(base string) string {
	return fmt.Sprintf("%s/%d", base, topicSeq.Add(1))
}

func shared(t *testing.T) (*Metrics, http.Handler) {
	t.Helper()
	sharedOnce.Do(func() {
		sharedMetrics, sharedHandler, sharedErr = New("wis2-ingest-test")
	})
	if sharedErr != nil {
		t.Fatalf("New() error: %v", sharedErr)
	}
	return sharedMetrics, sharedHandler
}

// TestNew verifies New returns usable metrics and a handler.
func TestNew(t *testing.T) {
	m, h := shared(t)
	if m == nil || h == nil {
		t.Fatalf("New() = %v, %v; want non-nil metrics and handler", m, h)
	}
}

// TestCounters verifies success/failure counters are exported under the
// names used by the Grafana dashboards, labelled by topic, and failures also
// by reason.
func TestCounters(t *testing.T) {
	m, h := shared(t)
	ctx := context.Background()
	topic := uniqueTopic("test/counters")

	m.IncReceived(ctx, topic)
	m.IncSuccess(ctx, topic)
	m.IncSuccess(ctx, topic)
	m.IncFailure(ctx, topic, FailureAuth)
	m.IncFailure(ctx, topic, FailureAuth)
	m.IncFailure(ctx, topic, FailureInvalidBUFR)
	m.IncSkipped(ctx, topic, SkipDuplicate)

	tests := []struct {
		name   string
		labels []string
		want   float64
	}{
		{"wis2_ingest_messages_received_total", []string{"topic", topic}, 1},
		{"wis2_ingest_files_success_total", []string{"topic", topic}, 2},
		{"wis2_ingest_files_failed_total", []string{"topic", topic, "reason", "auth"}, 2},
		{"wis2_ingest_files_failed_total", []string{"topic", topic, "reason", "invalid_bufr"}, 1},
		{"wis2_ingest_files_skipped_total", []string{"topic", topic, "reason", "duplicate"}, 1},
		{"wis2_ingest_files_success_total", []string{"topic", "other/topic"}, 0},
	}
	for _, tt := range tests {
		got, _ := testhelper.MetricSample(t, h, tt.name, tt.labels...)
		if got != tt.want {
			t.Errorf("%s%v = %v; want %v", tt.name, tt.labels, got, tt.want)
		}
	}
}

// TestObserveLatency verifies latency is recorded in seconds, in buckets
// that separate sub-second downloads.
func TestObserveLatency(t *testing.T) {
	m, h := shared(t)
	topic := uniqueTopic("test/latency")

	m.ObserveLatency(context.Background(), topic, time.Now().Add(-300*time.Millisecond))

	if got := testhelper.MetricValue(t, h, "wis2_ingest_latency_seconds_count", topic); got != 1 {
		t.Errorf("wis2_ingest_latency_seconds_count = %v; want 1", got)
	}
	if got := testhelper.MetricValue(t, h, "wis2_ingest_latency_seconds_sum", topic); got < 0.3 || got > 5 {
		t.Errorf("wis2_ingest_latency_seconds_sum = %v; want ~0.3 (seconds)", got)
	}
	assertBucket(t, h, "wis2_ingest_latency_seconds_bucket", topic, "0.25", 0)
	assertBucket(t, h, "wis2_ingest_latency_seconds_bucket", topic, "5", 1)
}

// TestObserveDelay verifies the delay from pubtime is recorded in seconds,
// a missing pubtime is ignored and a future one counts as no delay.
func TestObserveDelay(t *testing.T) {
	m, h := shared(t)
	ctx := context.Background()
	topic := uniqueTopic("test/delay")

	m.ObserveDelay(ctx, topic, time.Now().Add(-90*time.Second))
	m.ObserveDelay(ctx, topic, time.Now().Add(time.Hour)) // clock skew
	m.ObserveDelay(ctx, topic, time.Time{})               // no pubtime

	if got := testhelper.MetricValue(t, h, "wis2_ingest_delay_seconds_count", topic); got != 2 {
		t.Errorf("wis2_ingest_delay_seconds_count = %v; want 2", got)
	}
	if got := testhelper.MetricValue(t, h, "wis2_ingest_delay_seconds_sum", topic); got < 90 || got > 100 {
		t.Errorf("wis2_ingest_delay_seconds_sum = %v; want ~90", got)
	}
	assertBucket(t, h, "wis2_ingest_delay_seconds_bucket", topic, "1", 1)   // the skewed one
	assertBucket(t, h, "wis2_ingest_delay_seconds_bucket", topic, "60", 1)  // not the 90 s one
	assertBucket(t, h, "wis2_ingest_delay_seconds_bucket", topic, "120", 2) // both
}

func assertBucket(t *testing.T, h http.Handler, name, topic, le string, want float64) {
	t.Helper()
	got, ok := testhelper.MetricSample(t, h, name, "topic", topic, "le", le)
	if !ok {
		t.Fatalf("%s{le=%q} not exported", name, le)
	}
	if got != want {
		t.Errorf("%s{le=%q} = %v; want %v", name, le, got, want)
	}
}

// TestConnectionMetrics verifies the connection gauge follows SetConnected
// and lost connections are counted.
func TestConnectionMetrics(t *testing.T) {
	m, h := shared(t)

	before, _ := testhelper.MetricSample(t, h, "wis2_ingest_mqtt_connection_lost_total")
	m.IncConnectionLost(context.Background())
	if got, _ := testhelper.MetricSample(t, h, "wis2_ingest_mqtt_connection_lost_total"); got != before+1 {
		t.Errorf("wis2_ingest_mqtt_connection_lost_total = %v; want %v", got, before+1)
	}

	for _, connected := range []bool{true, false} {
		m.SetConnected(connected)
		want := 0.0
		if connected {
			want = 1
		}
		got, ok := testhelper.MetricSample(t, h, "wis2_ingest_mqtt_connected")
		if !ok || got != want {
			t.Errorf("after SetConnected(%v): wis2_ingest_mqtt_connected = %v (present %v); want %v", connected, got, ok, want)
		}
	}
}

// TestSubscribed verifies the gauge has one sample per configured topic, and
// that a later call replaces the list.
func TestSubscribed(t *testing.T) {
	m, h := shared(t)

	a, b := uniqueTopic("test/subscribed"), uniqueTopic("test/subscribed")
	topics := []string{a, b}
	m.SetSubscribed(topics)
	topics[0] = "changed" // the caller's slice is copied

	for _, topic := range []string{a, b} {
		if got, ok := testhelper.MetricSample(t, h, "wis2_ingest_subscribed", "topic", topic); !ok || got != 1 {
			t.Errorf("wis2_ingest_subscribed{topic=%q} = %v (present %v); want 1", topic, got, ok)
		}
	}

	m.SetSubscribed([]string{b})
	if _, ok := testhelper.MetricSample(t, h, "wis2_ingest_subscribed", "topic", a); ok {
		t.Errorf("wis2_ingest_subscribed{topic=%q} still present after it was removed", a)
	}
}

// TestLastSuccessTimestamp verifies the gauge holds the Unix time of the
// last stored file.
func TestLastSuccessTimestamp(t *testing.T) {
	m, h := shared(t)

	before := float64(time.Now().Unix())
	m.IncSuccess(context.Background(), uniqueTopic("test/last-success"))
	after := float64(time.Now().Unix()) + 1

	got, ok := testhelper.MetricSample(t, h, "wis2_ingest_last_success_timestamp_seconds")
	if !ok || got < before || got > after {
		t.Errorf("wis2_ingest_last_success_timestamp_seconds = %v (present %v); want between %v and %v", got, ok, before, after)
	}
}

// TestNilMetricsIsSafe verifies a nil *Metrics is a no-op, since the MQTT
// client allows running without metrics.
func TestNilMetricsIsSafe(t *testing.T) {
	var m *Metrics
	ctx := context.Background()
	m.IncReceived(ctx, "t")
	m.IncSuccess(ctx, "t")
	m.IncFailure(ctx, "t", FailureDownload)
	m.IncSkipped(ctx, "t", SkipLocked)
	m.ObserveLatency(ctx, "t", time.Now())
	m.ObserveDelay(ctx, "t", time.Now())
	m.SetConnected(true)
	m.SetSubscribed([]string{"t"})
	m.IncConnectionLost(ctx)
}
