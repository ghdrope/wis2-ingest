package mqtt

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ghdrope/wis2-ingest/internal/config"
	"github.com/ghdrope/wis2-ingest/internal/metrics"
	"github.com/ghdrope/wis2-ingest/internal/validate"

	"go.uber.org/zap"
)

// httpClient downloads the files. The MQTT client handles messages one at a
// time, so a download without a timeout could block the whole ingestion.
var httpClient = &http.Client{Timeout: 2 * time.Minute}

// staleLockAge is the age after which a lock file is considered left behind
// by a process that crashed or was killed. It must be longer than the
// longest download (see httpClient).
var staleLockAge = 10 * time.Minute

// Processor handles MQTT message processing pipeline:
// parse → download → validate → store.
type Processor struct {
	client *Client
}

// NewProcessor creates a message processor.
func NewProcessor(c *Client) *Processor {
	return &Processor{client: c}
}

// Process executes full message processing pipeline.
func (p *Processor) Process(msg Msg) {

	topic := msg.Topic()
	ctx := context.Background()

	p.client.metrics.IncReceived(ctx, topic)

	var payload Payload

	if err := json.Unmarshal(msg.Payload(), &payload); err != nil {
		p.client.logger.Error("invalid JSON payload", zap.Error(err), zap.String("topic", topic))
		p.client.metrics.IncFailure(ctx, topic, metrics.FailureInvalidMessage)
		return
	}

	pendingDir := filepath.Join(p.client.cfg.OutputDir, "pending_validation")
	outputDir := p.client.cfg.OutputDir

	if err := os.MkdirAll(pendingDir, 0755); err != nil { //nolint:gosec // G301: same permissions as the output directory
		p.client.logger.Error("failed to create pending directory", zap.Error(err), zap.String("dir", pendingDir))
		p.client.metrics.IncFailure(ctx, topic, metrics.FailureStorage)
		return
	}

	authPolicy := p.client.findAuthPolicy(topic)
	pubTime := parsePubTime(payload.Properties.PubTime)

	valid := 0
	for _, link := range payload.Links {
		if !isValidLink(link) {
			continue
		}

		valid++
		p.processLink(ctx, topic, link, pendingDir, outputDir, authPolicy, pubTime)
	}

	// A notification without any downloadable link stores nothing and
	// fails nothing; count it, or a change in the link format of a
	// publisher would go unnoticed.
	if valid == 0 {
		p.client.logger.Warn("no downloadable link in notification",
			zap.String("topic", topic),
			zap.String("data_id", payload.Properties.DataID),
			zap.Strings("links", describeLinks(payload.Links)),
		)
		p.client.metrics.IncSkipped(ctx, topic, metrics.SkipNoValidLink)
	}
}

// parsePubTime parses the pubtime of a notification. It returns the zero
// time when the field is missing or invalid, so no delay is recorded.
func parsePubTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// processLink handles download → validate → store for a single link.
func (p *Processor) processLink(
	ctx context.Context,
	topic string,
	link Link,
	pendingDir string,
	outputDir string,
	authPolicy *config.AuthPolicy,
	pubTime time.Time,
) {

	start := time.Now()

	// Idempotency key
	key := fmt.Sprintf("%s|%s|%s", topic, link.Href, link.Type)
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(key)))

	finalPath := filepath.Join(outputDir, hash+".bufr")
	tmpPath := filepath.Join(pendingDir, hash+".tmp")
	lockPath := finalPath + ".lock"

	// Idempotency check
	if _, err := os.Stat(finalPath); err == nil {
		p.client.metrics.IncSkipped(ctx, topic, metrics.SkipDuplicate)
		return
	}

	lockFile, ok := acquireLock(lockPath)
	if !ok {
		p.client.metrics.IncSkipped(ctx, topic, metrics.SkipLocked)
		return // already being processed
	}
	defer func() {
		_ = lockFile.Close()
		_ = os.Remove(lockPath)
	}()

	// Another worker may have stored the file between the check above and
	// taking the lock.
	if _, err := os.Stat(finalPath); err == nil {
		p.client.metrics.IncSkipped(ctx, topic, metrics.SkipDuplicate)
		return
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link.Href, nil)
	if err != nil {
		p.client.logger.Error("failed to create request", zap.Error(err), zap.String("href", link.Href))
		p.client.metrics.IncFailure(ctx, topic, metrics.FailureRequest)
		return
	}

	if authPolicy != nil {

		password, err := authPolicy.Password.ResolveValue()
		if err != nil {
			p.client.logger.Error(
				"failed to resolve authentication secret",
				zap.String("reason", "secret resolution failed"),
				zap.String("policy", authPolicy.Name),
			)

			p.client.metrics.IncFailure(ctx, topic, metrics.FailureAuthSecret)
			return
		}

		req.SetBasicAuth(
			authPolicy.Username,
			password,
		)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		p.client.logger.Error("download failed", zap.Error(err), zap.String("href", link.Href))
		p.client.metrics.IncFailure(ctx, topic, metrics.FailureDownload)
		return
	}

	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		msg, reason := "download failed", metrics.FailureHTTPStatus
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			msg, reason = "authentication failed", metrics.FailureAuth
		}
		p.client.logger.Error(msg, zap.Int("status", resp.StatusCode), zap.String("href", link.Href))
		p.client.metrics.IncFailure(ctx, topic, reason)
		return
	}

	if err := p.client.saveToFile(tmpPath, resp.Body); err != nil {
		p.client.logger.Error("failed to store file", zap.Error(err), zap.String("file", tmpPath))
		p.client.metrics.IncFailure(ctx, topic, metrics.FailureStorage)
		_ = os.Remove(tmpPath)
		return
	}

	if ok, err := validate.IsBUFR(tmpPath); err != nil || !ok {

		p.client.logger.Error("invalid BUFR file", zap.Error(err), zap.String("file", tmpPath), zap.String("href", link.Href))

		_ = os.Remove(tmpPath)

		p.client.metrics.IncFailure(ctx, topic, metrics.FailureInvalidBUFR)
		return
	}

	if err := os.Rename(tmpPath, finalPath); err != nil {

		p.client.logger.Error("failed to move file",
			zap.Error(err),
			zap.String("source", tmpPath),
			zap.String("dest", finalPath),
		)

		p.client.metrics.IncFailure(ctx, topic, metrics.FailureStorage)
		return
	}

	p.client.metrics.IncSuccess(ctx, topic)
	p.client.metrics.ObserveLatency(ctx, topic, start)
	p.client.metrics.ObserveDelay(ctx, topic, pubTime)

	p.client.logger.Info("stored file",
		zap.String("file", finalPath),
		zap.String("topic", topic),
	)
}

// acquireLock creates the lock file at path. It reports false when another
// worker holds the lock. A lock older than staleLockAge was left behind by a
// process that died while downloading, so it is removed and taken over.
func acquireLock(path string) (*os.File, bool) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL, 0600)
	if err == nil {
		return f, true
	}

	info, statErr := os.Stat(path)
	if statErr != nil || time.Since(info.ModTime()) < staleLockAge {
		return nil, false
	}

	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, false
	}

	f, err = os.OpenFile(path, os.O_CREATE|os.O_EXCL, 0600)
	return f, err == nil
}

// bufrMediaTypes are the link types that may point to a BUFR file.
// Publishers differ: some announce BUFR as a generic binary, others with a
// BUFR type. The content is validated after the download in any case.
var bufrMediaTypes = map[string]bool{
	"application/octet-stream": true,
	"application/bufr":         true,
	"application/x-bufr":       true,
}

// isValidLink reports whether a link is eligible for download.
//
// A valid link must:
//   - have Rel set to "canonical"
//   - contain a non-empty Href
//   - have one of bufrMediaTypes as media type (parameters such as
//     "; charset=binary" and letter case are ignored)
func isValidLink(link Link) bool {
	mediaType, _, _ := strings.Cut(link.Type, ";")
	return link.Rel == "canonical" &&
		link.Href != "" &&
		bufrMediaTypes[strings.ToLower(strings.TrimSpace(mediaType))]
}

// describeLinks returns "rel type" for each link, to log why none of them
// was downloaded.
func describeLinks(links []Link) []string {
	out := make([]string, 0, len(links))
	for _, l := range links {
		out = append(out, l.Rel+" "+l.Type)
	}
	return out
}
