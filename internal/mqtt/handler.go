package mqtt

import (
	"context"

	"github.com/ghdrope/wis2-ingest/internal/metrics"

	"go.uber.org/zap"
)

// Download workers and queue. paho calls the message handler on the same
// goroutine that reads the connection, so a handler that downloads blocks the
// keepalive: a few slow downloads in a row (e.g. a global cache whose TLS
// handshake times out) make the client miss the PINGRESP and disconnect. The
// handler only queues the notification; the workers process it.
const (
	downloadWorkers = 8
	queueSize       = 10000
)

// messageHandler is the MQTT entrypoint: it queues the notification and
// returns at once. When the queue is full the notification is dropped and
// counted, rather than blocking the connection.
func (c *Client) messageHandler(msg Msg) {
	select {
	case c.queue <- msg:
	default:
		c.logger.Error("download queue full, notification dropped", zap.String("topic", msg.Topic()))
		c.metrics.IncFailure(context.Background(), msg.Topic(), metrics.FailureQueueFull)
	}
}

// startWorkers starts the workers that process the queued notifications,
// until ctx is cancelled.
func (c *Client) startWorkers(ctx context.Context) {
	for range downloadWorkers {
		go c.worker(ctx)
	}
}

func (c *Client) worker(ctx context.Context) {
	p := NewProcessor(c)
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-c.queue:
			p.Process(msg)
		}
	}
}
