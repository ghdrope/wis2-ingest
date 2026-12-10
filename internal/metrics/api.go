package metrics

import (
	"context"
	"math"
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// FailureReason says why a file could not be stored. It is the "reason"
// label of wis2_ingest_files_failed_total, so keep the set small and fixed.
type FailureReason string

const (
	FailureInvalidMessage FailureReason = "invalid_message" // payload is not a valid notification
	FailureRequest        FailureReason = "request"         // the download request could not be built (bad href)
	FailureAuthSecret     FailureReason = "auth_secret"     // the auth policy secret could not be read
	FailureDownload       FailureReason = "download"        // network error or timeout
	FailureAuth           FailureReason = "auth"            // HTTP 401 or 403
	FailureHTTPStatus     FailureReason = "http_status"     // any other non-200 response
	FailureInvalidBUFR    FailureReason = "invalid_bufr"    // downloaded content is not BUFR
	FailureStorage        FailureReason = "storage"         // the file could not be written or moved
	FailureQueueFull      FailureReason = "queue_full"      // the download queue was full: notification dropped
)

// SkipReason says why a link was not downloaded. It is the "reason" label of
// wis2_ingest_files_skipped_total.
type SkipReason string

const (
	SkipDuplicate   SkipReason = "duplicate"     // the file is already stored
	SkipLocked      SkipReason = "locked"        // another worker is downloading it
	SkipNoValidLink SkipReason = "no_valid_link" // the notification has no downloadable link
)

func topicAttr(topic string) metric.MeasurementOption {
	return metric.WithAttributes(attribute.String("topic", topic))
}

// IncReceived counts a notification received on a topic, before it is
// processed. Compared with the stored files, it tells a silent broker from
// an ingestor that fails.
func (m *Metrics) IncReceived(ctx context.Context, topic string) {
	if m == nil {
		return
	}

	m.messagesReceived.Add(ctx, 1, topicAttr(topic))
}

// IncSuccess counts a file stored from a topic and records the time of the
// last success.
func (m *Metrics) IncSuccess(ctx context.Context, topic string) {
	if m == nil {
		return
	}

	m.filesSuccess.Add(ctx, 1, topicAttr(topic))
	m.lastSuccess.Store(math.Float64bits(float64(time.Now().UnixNano()) / 1e9))
}

// IncFailure counts a file from a topic that could not be stored.
func (m *Metrics) IncFailure(ctx context.Context, topic string, reason FailureReason) {
	if m == nil {
		return
	}

	m.filesFailed.Add(ctx, 1,
		metric.WithAttributes(
			attribute.String("topic", topic),
			attribute.String("reason", string(reason)),
		),
	)
}

// IncSkipped counts a link from a topic that was not downloaded.
func (m *Metrics) IncSkipped(ctx context.Context, topic string, reason SkipReason) {
	if m == nil {
		return
	}

	m.filesSkipped.Add(ctx, 1,
		metric.WithAttributes(
			attribute.String("topic", topic),
			attribute.String("reason", string(reason)),
		),
	)
}

// ObserveLatency records the time taken to download, validate and store one
// file from a topic, started at start.
func (m *Metrics) ObserveLatency(ctx context.Context, topic string, start time.Time) {
	if m == nil {
		return
	}

	m.latency.Record(ctx, time.Since(start).Seconds(), topicAttr(topic))
}

// ObserveDelay records the time from the publication of a notification
// (pubTime) to now, when its file is stored. A zero pubTime (missing or
// unparsable in the notification) is not recorded. A pubTime in the future,
// from clock skew between the publisher and this host, counts as no delay.
func (m *Metrics) ObserveDelay(ctx context.Context, topic string, pubTime time.Time) {
	if m == nil || pubTime.IsZero() {
		return
	}

	m.delay.Record(ctx, max(time.Since(pubTime).Seconds(), 0), topicAttr(topic))
}

// SetConnected records whether the client is connected to the broker and
// subscribed to every topic.
func (m *Metrics) SetConnected(connected bool) {
	if m == nil {
		return
	}

	m.connected.Store(connected)
}

// SetSubscribed records the topics the ingestor is configured to subscribe
// to, exposed as wis2_ingest_subscribed. Alerts on topics that stopped
// publishing join on it, so that removing a topic from the configuration
// does not raise them.
func (m *Metrics) SetSubscribed(topics []string) {
	if m == nil {
		return
	}

	topics = slices.Clone(topics)
	m.subscribed.Store(&topics)
}

// IncConnectionLost counts a lost connection to the broker.
func (m *Metrics) IncConnectionLost(ctx context.Context) {
	if m == nil {
		return
	}

	m.connectionLost.Add(ctx, 1)
}
