package metrics

import (
	"context"
	"math"
	"net/http"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	prom "go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

// latencyBuckets are the bucket boundaries, in seconds, of the time taken to
// download, validate and store one file. Downloads time out after 2 minutes;
// in production most files take less than 50 ms.
//
// They must be set explicitly: the OpenTelemetry defaults (0, 5, 10, 25, ...
// 10000) are meant for milliseconds, and in seconds every file falls into the
// first bucket.
var latencyBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120}

// delayBuckets are the bucket boundaries, in seconds, of the time between the
// publication of a notification and the file being stored. In production it
// is usually under a second.
var delayBuckets = []float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1800, 3600}

// Metrics provides OpenTelemetry metrics tracking for a service.
type Metrics struct {
	messagesReceived metric.Int64Counter
	filesSuccess     metric.Int64Counter
	filesFailed      metric.Int64Counter
	filesSkipped     metric.Int64Counter
	connectionLost   metric.Int64Counter
	latency          metric.Float64Histogram
	delay            metric.Float64Histogram

	// Read by the observable gauges when /metrics is scraped.
	connected   atomic.Bool
	lastSuccess atomic.Uint64 // math.Float64bits of a Unix time in seconds; 0 until the first success
	subscribed  atomic.Pointer[[]string]
}

// New initializes OpenTelemetry metrics for the specified service and
// returns a Metrics instance together with an Prometheus http handler
// that exposes the metrics endpoint.
func New(service string) (*Metrics, http.Handler, error) {

	exporter, err := prom.New()
	if err != nil {
		return nil, nil, err
	}

	provider := sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(exporter),
	)

	otel.SetMeterProvider(provider)

	meter := otel.Meter(service)
	m := &Metrics{}

	counters := []struct {
		dst  *metric.Int64Counter
		name string
		desc string
	}{
		{&m.messagesReceived, "wis2_ingest_messages_received_total", "Notifications received from the broker."},
		{&m.filesSuccess, "wis2_ingest_files_success_total", "Files downloaded, validated and stored."},
		{&m.filesFailed, "wis2_ingest_files_failed_total", "Files that could not be stored, by reason."},
		{&m.filesSkipped, "wis2_ingest_files_skipped_total", "Links not downloaded, by reason."},
		{&m.connectionLost, "wis2_ingest_mqtt_connection_lost_total", "Times the connection to the broker was lost."},
	}
	for _, c := range counters {
		if *c.dst, err = meter.Int64Counter(c.name, metric.WithDescription(c.desc)); err != nil {
			return nil, nil, err
		}
	}

	m.latency, err = meter.Float64Histogram("wis2_ingest_latency_seconds",
		metric.WithDescription("Time to download, validate and store one file."),
		metric.WithExplicitBucketBoundaries(latencyBuckets...),
	)
	if err != nil {
		return nil, nil, err
	}

	m.delay, err = meter.Float64Histogram("wis2_ingest_delay_seconds",
		metric.WithDescription("Time from the publication of a notification (pubtime) to the file being stored."),
		metric.WithExplicitBucketBoundaries(delayBuckets...),
	)
	if err != nil {
		return nil, nil, err
	}

	_, err = meter.Int64ObservableGauge("wis2_ingest_mqtt_connected",
		metric.WithDescription("1 while connected to the broker and subscribed to every topic, 0 otherwise."),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			if m.connected.Load() {
				o.Observe(1)
			} else {
				o.Observe(0)
			}
			return nil
		}),
	)
	if err != nil {
		return nil, nil, err
	}

	_, err = meter.Int64ObservableGauge("wis2_ingest_subscribed",
		metric.WithDescription("1 for each topic the ingestor is configured to subscribe to. Lets alerts ignore topics that were removed on purpose."),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			if topics := m.subscribed.Load(); topics != nil {
				for _, topic := range *topics {
					o.Observe(1, metric.WithAttributes(attribute.String("topic", topic)))
				}
			}
			return nil
		}),
	)
	if err != nil {
		return nil, nil, err
	}

	_, err = meter.Float64ObservableGauge("wis2_ingest_last_success_timestamp_seconds",
		metric.WithDescription("Unix time of the last file stored. Absent until the first one."),
		metric.WithFloat64Callback(func(_ context.Context, o metric.Float64Observer) error {
			if bits := m.lastSuccess.Load(); bits != 0 {
				o.Observe(math.Float64frombits(bits))
			}
			return nil
		}),
	)
	if err != nil {
		return nil, nil, err
	}

	return m, promhttp.Handler(), nil
}
