package otlp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	dto "github.com/prometheus/client_model/go"
)

// Severity numbers from the OpenTelemetry Logs Data Model.
const (
	SeverityInfo  = 9
	SeverityWarn  = 13
	SeverityError = 17

	maxExportAttempts = 3
)

// Config configures the OTLP/HTTP JSON exporter for metrics and logs.
type Config struct {
	Endpoint           string
	LogsEndpoint       string
	MetricsEndpoint    string
	Headers            map[string]string
	ResourceAttributes map[string]string
	ServiceName        string
	ServiceVersion     string
	ServiceInstanceID  string
	Timeout            time.Duration
}

// LogRecord is a structured event ready for OTLP /v1/logs export.
type LogRecord struct {
	Time           time.Time
	ObservedTime   time.Time
	SeverityNumber int
	SeverityText   string
	Body           string
	Attributes     map[string]string
}

// Exporter sends OTLP/HTTP JSON payloads to /v1/logs and /v1/metrics without
// requiring heavy SDK dependencies.
type Exporter struct {
	httpClient         *http.Client
	baseEndpoint       string
	logsEndpoint       string
	metricsEndpoint    string
	headers            map[string]string
	resourceAttributes map[string]string
	serviceName        string
	serviceVersion     string
	serviceInstanceID  string
	sleepFn            func(context.Context, time.Duration) error
}

// NewExporter creates an OTLP/HTTP JSON exporter.
func NewExporter(cfg Config) *Exporter {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}

	serviceName := cfg.ServiceName
	if serviceName == "" {
		if fromRes := cfg.ResourceAttributes["service.name"]; fromRes != "" {
			serviceName = fromRes
		} else {
			serviceName = "verkada_exporter"
		}
	}

	instanceID := cfg.ServiceInstanceID
	if instanceID == "" {
		instanceID = newInstanceID()
	}

	headers := make(map[string]string, len(cfg.Headers))
	for k, v := range cfg.Headers {
		headers[k] = v
	}

	resAttrs := make(map[string]string, len(cfg.ResourceAttributes))
	for k, v := range cfg.ResourceAttributes {
		resAttrs[k] = v
	}

	return &Exporter{
		httpClient: &http.Client{
			Timeout: timeout,
			// Do not follow redirects so OTLP auth headers cannot leak to another host.
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		baseEndpoint:       strings.TrimRight(cfg.Endpoint, "/"),
		logsEndpoint:       strings.TrimRight(cfg.LogsEndpoint, "/"),
		metricsEndpoint:    strings.TrimRight(cfg.MetricsEndpoint, "/"),
		headers:            headers,
		resourceAttributes: resAttrs,
		serviceName:        serviceName,
		serviceVersion:     cfg.ServiceVersion,
		serviceInstanceID:  instanceID,
		sleepFn:            sleepWithContext,
	}
}

// ParseHeaders parses OTEL_EXPORTER_OTLP_HEADERS ("key1=val1,key2=val2").
// Uses url.PathUnescape (not QueryUnescape) so literal '+' in Base64 tokens is preserved.
func ParseHeaders(raw string) map[string]string {
	return parseKeyValueCSV(raw)
}

// ParseResourceAttributes parses OTEL_RESOURCE_ATTRIBUTES ("k1=v1,k2=v2").
func ParseResourceAttributes(raw string) map[string]string {
	return parseKeyValueCSV(raw)
}

func parseKeyValueCSV(raw string) map[string]string {
	result := map[string]string{}
	for _, pair := range strings.Split(raw, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		k, v, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if unescaped, err := url.PathUnescape(v); err == nil {
			v = unescaped
		}
		if k != "" {
			result[k] = v
		}
	}
	return result
}

// RedactEndpoint strips any userinfo credentials and query parameters before logging a URL.
func RedactEndpoint(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "<invalid URL>"
	}
	parsed.User = nil
	parsed.RawQuery = ""
	return parsed.String()
}

type otlpAnyValue struct {
	StringValue *string `json:"stringValue,omitempty"`
}

type otlpKeyValue struct {
	Key   string       `json:"key"`
	Value otlpAnyValue `json:"value"`
}

type otlpResource struct {
	Attributes []otlpKeyValue `json:"attributes"`
}

type otlpScope struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

type otlpLogRecord struct {
	TimeUnixNano         string         `json:"timeUnixNano,omitempty"`
	ObservedTimeUnixNano string         `json:"observedTimeUnixNano"`
	SeverityNumber       int            `json:"severityNumber"`
	SeverityText         string         `json:"severityText"`
	Body                 otlpAnyValue   `json:"body"`
	Attributes           []otlpKeyValue `json:"attributes,omitempty"`
}

type otlpScopeLogs struct {
	Scope      otlpScope       `json:"scope"`
	LogRecords []otlpLogRecord `json:"logRecords"`
}

type otlpResourceLogs struct {
	Resource  otlpResource    `json:"resource"`
	ScopeLogs []otlpScopeLogs `json:"scopeLogs"`
}

type otlpLogsPayload struct {
	ResourceLogs []otlpResourceLogs `json:"resourceLogs"`
}

// ExportLogs sends a batch of structured log records to /v1/logs.
func (e *Exporter) ExportLogs(ctx context.Context, records []LogRecord) error {
	if len(records) == 0 {
		return nil
	}

	otlpRecords := make([]otlpLogRecord, 0, len(records))
	for _, r := range records {
		obs := r.ObservedTime
		if obs.IsZero() {
			obs = time.Now().UTC()
		}

		var timeNano string
		if !r.Time.IsZero() {
			timeNano = strconv.FormatInt(r.Time.UnixNano(), 10)
		}

		body := r.Body
		keys := make([]string, 0, len(r.Attributes))
		for k := range r.Attributes {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		attrs := make([]otlpKeyValue, 0, len(keys))
		for _, k := range keys {
			v := r.Attributes[k]
			if v == "" {
				continue
			}
			val := v
			attrs = append(attrs, otlpKeyValue{
				Key:   k,
				Value: otlpAnyValue{StringValue: &val},
			})
		}

		otlpRecords = append(otlpRecords, otlpLogRecord{
			TimeUnixNano:         timeNano,
			ObservedTimeUnixNano: strconv.FormatInt(obs.UnixNano(), 10),
			SeverityNumber:       r.SeverityNumber,
			SeverityText:         r.SeverityText,
			Body:                 otlpAnyValue{StringValue: &body},
			Attributes:           attrs,
		})
	}

	payload := otlpLogsPayload{
		ResourceLogs: []otlpResourceLogs{
			{
				Resource: e.resource(),
				ScopeLogs: []otlpScopeLogs{
					{
						Scope: otlpScope{
							Name:    "github.com/tdotmich/verkada_exporter",
							Version: e.serviceVersion,
						},
						LogRecords: otlpRecords,
					},
				},
			},
		},
	}

	return e.postJSON(ctx, e.signalURL(e.logsEndpoint, "/v1/logs"), payload)
}

type otlpNumberDataPoint struct {
	Attributes        []otlpKeyValue `json:"attributes,omitempty"`
	StartTimeUnixNano string         `json:"startTimeUnixNano,omitempty"`
	TimeUnixNano      string         `json:"timeUnixNano"`
	AsDouble          float64        `json:"asDouble"`
}

type otlpGauge struct {
	DataPoints []otlpNumberDataPoint `json:"dataPoints"`
}

type otlpSum struct {
	DataPoints             []otlpNumberDataPoint `json:"dataPoints"`
	AggregationTemporality int                   `json:"aggregationTemporality"` // 2 = CUMULATIVE
	IsMonotonic            bool                  `json:"isMonotonic"`
}

type otlpMetric struct {
	Name        string     `json:"name"`
	Description string     `json:"description,omitempty"`
	Gauge       *otlpGauge `json:"gauge,omitempty"`
	Sum         *otlpSum   `json:"sum,omitempty"`
}

type otlpScopeMetrics struct {
	Scope   otlpScope    `json:"scope"`
	Metrics []otlpMetric `json:"metrics"`
}

type otlpResourceMetrics struct {
	Resource     otlpResource       `json:"resource"`
	ScopeMetrics []otlpScopeMetrics `json:"scopeMetrics"`
}

type otlpMetricsPayload struct {
	ResourceMetrics []otlpResourceMetrics `json:"resourceMetrics"`
}

// ExportMetrics converts Prometheus MetricFamily snapshots (Gauges & Counters;
// histograms/summaries are omitted) into an OTLP/HTTP JSON payload and sends it to /v1/metrics.
// Non-finite values (NaN, +/-Inf) are skipped so one bad gauge cannot fail JSON encoding.
func (e *Exporter) ExportMetrics(ctx context.Context, startTime time.Time, families []*dto.MetricFamily) error {
	nowNano := strconv.FormatInt(time.Now().UTC().UnixNano(), 10)
	startNano := strconv.FormatInt(startTime.UTC().UnixNano(), 10)

	otlpMetrics := make([]otlpMetric, 0, len(families))

	for _, mf := range families {
		name := mf.GetName()
		if name == "" {
			continue
		}

		switch mf.GetType() {
		case dto.MetricType_GAUGE:
			points := make([]otlpNumberDataPoint, 0, len(mf.GetMetric()))
			for _, m := range mf.GetMetric() {
				if m.GetGauge() == nil {
					continue
				}
				val := m.GetGauge().GetValue()
				if math.IsNaN(val) || math.IsInf(val, 0) {
					continue
				}
				points = append(points, otlpNumberDataPoint{
					Attributes:   labelsToAttributes(m.GetLabel()),
					TimeUnixNano: nowNano,
					AsDouble:     val,
				})
			}
			if len(points) > 0 {
				otlpMetrics = append(otlpMetrics, otlpMetric{
					Name:        name,
					Description: mf.GetHelp(),
					Gauge:       &otlpGauge{DataPoints: points},
				})
			}

		case dto.MetricType_COUNTER:
			points := make([]otlpNumberDataPoint, 0, len(mf.GetMetric()))
			for _, m := range mf.GetMetric() {
				if m.GetCounter() == nil {
					continue
				}
				val := m.GetCounter().GetValue()
				if math.IsNaN(val) || math.IsInf(val, 0) {
					continue
				}
				points = append(points, otlpNumberDataPoint{
					Attributes:        labelsToAttributes(m.GetLabel()),
					StartTimeUnixNano: startNano,
					TimeUnixNano:      nowNano,
					AsDouble:          val,
				})
			}
			if len(points) > 0 {
				otlpMetrics = append(otlpMetrics, otlpMetric{
					Name:        name,
					Description: mf.GetHelp(),
					Sum: &otlpSum{
						DataPoints:             points,
						AggregationTemporality: 2, // CUMULATIVE
						IsMonotonic:            true,
					},
				})
			}
		}
	}

	if len(otlpMetrics) == 0 {
		return nil
	}

	payload := otlpMetricsPayload{
		ResourceMetrics: []otlpResourceMetrics{
			{
				Resource: e.resource(),
				ScopeMetrics: []otlpScopeMetrics{
					{
						Scope: otlpScope{
							Name:    "github.com/tdotmich/verkada_exporter",
							Version: e.serviceVersion,
						},
						Metrics: otlpMetrics,
					},
				},
			},
		},
	}

	return e.postJSON(ctx, e.signalURL(e.metricsEndpoint, "/v1/metrics"), payload)
}

func (e *Exporter) resource() otlpResource {
	merged := make(map[string]string, len(e.resourceAttributes)+3)
	for k, v := range e.resourceAttributes {
		merged[k] = v
	}
	// Per OpenTelemetry spec, explicit OTEL_SERVICE_NAME overrides service.name in OTEL_RESOURCE_ATTRIBUTES.
	merged["service.name"] = e.serviceName
	if e.serviceVersion != "" {
		if _, exists := merged["service.version"]; !exists {
			merged["service.version"] = e.serviceVersion
		}
	}
	if _, exists := merged["service.instance.id"]; !exists {
		merged["service.instance.id"] = e.serviceInstanceID
	}

	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	attrs := make([]otlpKeyValue, 0, len(keys))
	for _, k := range keys {
		val := merged[k]
		attrs = append(attrs, otlpKeyValue{
			Key:   k,
			Value: otlpAnyValue{StringValue: &val},
		})
	}
	return otlpResource{Attributes: attrs}
}

func (e *Exporter) signalURL(override string, signalPath string) string {
	if override != "" {
		return override
	}
	base := e.baseEndpoint
	// Strip a mistakenly included signal suffix before appending the target signal path.
	base = strings.TrimSuffix(base, "/v1/logs")
	base = strings.TrimSuffix(base, "/v1/metrics")
	return base + signalPath
}

func (e *Exporter) postJSON(ctx context.Context, targetURL string, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode OTLP payload: %w", err)
	}

	backoff := 500 * time.Millisecond
	var lastErr error

	for attempt := 1; attempt <= maxExportAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("create OTLP request: %w", err)
		}

		req.Header.Set("Content-Type", "application/json")
		for k, v := range e.headers {
			req.Header.Set(k, v)
		}

		resp, err := e.httpClient.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("send OTLP request: %w", err)
			if attempt < maxExportAttempts {
				if sleepErr := e.sleep(ctx, backoff); sleepErr != nil {
					return lastErr
				}
				backoff *= 2
				continue
			}
			return lastErr
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			return nil
		}

		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		_ = resp.Body.Close()
		lastErr = fmt.Errorf("OTLP endpoint returned HTTP status %s: %s", resp.Status, string(errBody))

		if isRetryableStatus(resp.StatusCode) && attempt < maxExportAttempts {
			if sleepErr := e.sleep(ctx, backoff); sleepErr != nil {
				return lastErr
			}
			backoff *= 2
			continue
		}

		return lastErr
	}

	return lastErr
}

func isRetryableStatus(code int) bool {
	return code == http.StatusTooManyRequests ||
		code == http.StatusBadGateway ||
		code == http.StatusServiceUnavailable ||
		code == http.StatusGatewayTimeout
}

func (e *Exporter) sleep(ctx context.Context, d time.Duration) error {
	if e.sleepFn != nil {
		return e.sleepFn(ctx, d)
	}
	return sleepWithContext(ctx, d)
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func newInstanceID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hex.EncodeToString(b[0:4]),
		hex.EncodeToString(b[4:6]),
		hex.EncodeToString(b[6:8]),
		hex.EncodeToString(b[8:10]),
		hex.EncodeToString(b[10:16]),
	)
}

func labelsToAttributes(labels []*dto.LabelPair) []otlpKeyValue {
	if len(labels) == 0 {
		return nil
	}
	attrs := make([]otlpKeyValue, 0, len(labels))
	for _, lp := range labels {
		val := lp.GetValue()
		attrs = append(attrs, otlpKeyValue{
			Key:   lp.GetName(),
			Value: otlpAnyValue{StringValue: &val},
		})
	}
	return attrs
}
