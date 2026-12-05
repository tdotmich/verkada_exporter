package otlp

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

func TestParseHeadersPreservesPlusAndRedactsEndpoint(t *testing.T) {
	got := ParseHeaders("Authorization=Basic%20dXNlcjpw+YXNz, X-Org=acme , invalid")
	if got["Authorization"] != "Basic dXNlcjpw+YXNz" || got["X-Org"] != "acme" || len(got) != 2 {
		t.Errorf("unexpected headers: %+v", got)
	}

	redacted := RedactEndpoint("https://user:secret@otlp.example.com:4318/v1/logs?token=abc")
	if redacted != "https://otlp.example.com:4318/v1/logs" {
		t.Errorf("expected redacted endpoint, got %q", redacted)
	}
}

func TestExportLogsRetryAndMetricsSkipsNaN(t *testing.T) {
	var gotLogsPayload otlpLogsPayload
	var gotMetricsPayload otlpMetricsPayload
	var gotAuth string
	var logCalls atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/v1/logs":
			if logCalls.Add(1) == 1 {
				http.Error(w, "try again", http.StatusServiceUnavailable)
				return
			}
			if err := json.NewDecoder(r.Body).Decode(&gotLogsPayload); err != nil {
				t.Errorf("decode logs: %v", err)
			}
			w.WriteHeader(http.StatusOK)
		case "/v1/metrics":
			if err := json.NewDecoder(r.Body).Decode(&gotMetricsPayload); err != nil {
				t.Errorf("decode metrics: %v", err)
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	exp := NewExporter(Config{
		Endpoint:           server.URL + "/v1/logs", // signalURL should normalize cleanly
		Headers:            map[string]string{"Authorization": "Bearer tok+1"},
		ResourceAttributes: map[string]string{"deployment.environment": "prod"},
		ServiceName:        "verkada_exporter",
		ServiceVersion:     "1.0.0",
		Timeout:            5 * time.Second,
	})
	exp.sleepFn = func(ctx context.Context, d time.Duration) error { return nil }

	err := exp.ExportLogs(context.Background(), []LogRecord{{
		SeverityNumber: SeverityWarn,
		SeverityText:   "WARN",
		Body:           "verkada access_control event: door_forced_open",
		Attributes:     map[string]string{"verkada.event.type": "door_forced_open"},
	}})
	if err != nil {
		t.Fatalf("ExportLogs failed: %v", err)
	}
	if logCalls.Load() != 2 {
		t.Errorf("expected retry on 503 (2 attempts), got %d", logCalls.Load())
	}
	if gotAuth != "Bearer tok+1" {
		t.Errorf("expected Authorization header, got %q", gotAuth)
	}
	if len(gotLogsPayload.ResourceLogs) != 1 || len(gotLogsPayload.ResourceLogs[0].ScopeLogs[0].LogRecords) != 1 {
		t.Fatalf("unexpected OTLP logs payload: %+v", gotLogsPayload)
	}
	if gotLogsPayload.ResourceLogs[0].ScopeLogs[0].LogRecords[0].TimeUnixNano != "" {
		t.Error("expected missing event timestamp to stay unset instead of fabricated")
	}

	reg := prometheus.NewRegistry()
	g := prometheus.NewGauge(prometheus.GaugeOpts{Name: "verkada_up", Help: "up"})
	g.Set(1)
	nanGauge := prometheus.NewGauge(prometheus.GaugeOpts{Name: "verkada_nan_test", Help: "nan"})
	nanGauge.Set(math.NaN())
	c := prometheus.NewCounter(prometheus.CounterOpts{Name: "verkada_events_total", Help: "events"})
	c.Add(3)
	reg.MustRegister(g, nanGauge, c)

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}

	if err := exp.ExportMetrics(context.Background(), time.Unix(1700000000, 0), families); err != nil {
		t.Fatalf("ExportMetrics failed with NaN gauge present: %v", err)
	}
	if len(gotMetricsPayload.ResourceMetrics) != 1 || len(gotMetricsPayload.ResourceMetrics[0].ScopeMetrics[0].Metrics) != 2 {
		t.Fatalf("expected 2 valid OTLP metrics (NaN skipped), got %+v", gotMetricsPayload)
	}
}
