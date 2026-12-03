package testhelper

import (
	"bufio"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// MetricValue scrapes a Prometheus handler and returns the value of the
// sample named name whose labels include topic="<topic>". It returns 0 when
// the sample is not present (e.g. a counter that was never incremented).
func MetricValue(t *testing.T, h http.Handler, name, topic string) float64 {
	t.Helper()
	v, _ := MetricSample(t, h, name, "topic", topic)
	return v
}

// MetricSample scrapes a Prometheus handler and returns the value of the
// first sample named name whose labels include every given label, passed as
// name/value pairs (e.g. "topic", "a", "reason", "auth"). It reports false
// when there is no such sample.
func MetricSample(t *testing.T, h http.Handler, name string, labels ...string) (float64, bool) {
	t.Helper()

	if len(labels)%2 != 0 {
		t.Fatalf("MetricSample: labels must be name/value pairs, got %q", labels)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics endpoint returned %d: %s", rec.Code, rec.Body.String())
	}

	sc := bufio.NewScanner(rec.Body)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, name+"{") && !strings.HasPrefix(line, name+" ") {
			continue
		}
		if !hasLabels(line, labels) {
			continue
		}
		fields := strings.Fields(line)
		v, err := strconv.ParseFloat(fields[len(fields)-1], 64)
		if err != nil {
			t.Fatalf("cannot parse metric line %q: %v", line, err)
		}
		return v, true
	}
	return 0, false
}

// hasLabels reports whether a sample line has every name="value" pair.
func hasLabels(line string, pairs []string) bool {
	for i := 0; i < len(pairs); i += 2 {
		label := pairs[i] + `="` + pairs[i+1] + `"`
		// Match whole labels: a label is preceded by "{" or ",".
		if !strings.Contains(line, "{"+label) && !strings.Contains(line, ","+label) {
			return false
		}
	}
	return true
}
