package events

import (
	"context"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/tdotmich/verkada_exporter/internal/otlp"
	"github.com/tdotmich/verkada_exporter/internal/verkada"
)

const (
	// pollOverlap re-queries a 5-minute overlap window so late-arriving camera/access
	// events are not missed. Duplicate event IDs are filtered out by seenIDs.
	pollOverlap = 5 * time.Minute

	// maxLookback caps how far back a single poll queries after an outage so a long
	// outage cannot cause the poller to time out permanently.
	maxLookback = time.Hour

	// seenRetention keeps seen event IDs in memory long enough to cover overlaps.
	seenRetention = 30 * time.Minute

	// inventoryRefreshInterval controls how often device_id -> name/site lookups refresh.
	inventoryRefreshInterval = 15 * time.Minute

	// maxPendingLogs bounds buffered OTLP log records during an OTLP collector outage
	// so memory stays bounded while keeping Prometheus event counters independent of OTLP.
	maxPendingLogs = 1000
)

// EventAPI is the subset of the Verkada client used by the event poller.
type EventAPI interface {
	ListEvents(ctx context.Context, opts verkada.EventsQuery) ([]verkada.Event, error)
	ListCameras(ctx context.Context) ([]verkada.Camera, error)
	ListSensors(ctx context.Context) ([]verkada.Sensor, error)
	ListDoors(ctx context.Context) ([]verkada.Door, error)
}

// LogSink exports structured event log records (implemented by otlp.Exporter).
type LogSink interface {
	ExportLogs(ctx context.Context, records []otlp.LogRecord) error
}

// Options configures the unified Verkada V2 event poller.
type Options struct {
	ProductTypes []string
	Interval     time.Duration
	Timeout      time.Duration
}

type deviceMeta struct {
	name string
	site string
}

// Poller periodically fetches unified Verkada V2 events (cameras, access control, sensors),
// increments low-cardinality Prometheus counters, and optionally forwards structured OTLP logs.
type Poller struct {
	api     EventAPI
	sink    LogSink
	options Options
	nowFn   func() time.Time

	eventsTotal      *prometheus.CounterVec
	pollUp           prometheus.Gauge
	lastPollTime     prometheus.Gauge
	otlpExportedLogs prometheus.Counter
	otlpLogErrors    prometheus.Counter
	otlpLogUp        prometheus.Gauge

	mu             sync.Mutex
	watermark      time.Time
	seenIDs        map[string]time.Time
	devices        map[string]deviceMeta
	lastInvRefresh time.Time
	pendingLogs    []otlp.LogRecord
}

// NewPoller creates and registers metrics for a unified Verkada V2 event poller.
func NewPoller(registry prometheus.Registerer, api EventAPI, sink LogSink, options Options) *Poller {
	if options.Interval <= 0 {
		options.Interval = time.Minute
	}
	if options.Timeout <= 0 {
		options.Timeout = 20 * time.Second
	}
	if len(options.ProductTypes) == 0 {
		options.ProductTypes = []string{"camera", "access_control", "sensor"}
	}

	now := time.Now().UTC()

	p := &Poller{
		api:       api,
		sink:      sink,
		options:   options,
		nowFn:     func() time.Time { return time.Now().UTC() },
		watermark: now.Add(-options.Interval),
		seenIDs:   make(map[string]time.Time),
		devices:   make(map[string]deviceMeta),

		eventsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "verkada_events_total",
				Help: "Number of Verkada V2 events observed, by product, event type, and site.",
			},
			[]string{"product", "event_type", "site"},
		),
		pollUp: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: "verkada_events_poll_up",
				Help: "1 when the last Verkada /v2/events poll succeeded, 0 when it failed.",
			},
		),
		lastPollTime: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: "verkada_events_last_poll_timestamp_seconds",
				Help: "Unix time of the last successful Verkada /v2/events poll.",
			},
		),
		otlpExportedLogs: prometheus.NewCounter(
			prometheus.CounterOpts{
				Name: "verkada_otlp_exported_logs_total",
				Help: "Number of Verkada event log records exported over OTLP.",
			},
		),
		otlpLogErrors: prometheus.NewCounter(
			prometheus.CounterOpts{
				Name: "verkada_otlp_log_export_errors_total",
				Help: "Number of failed OTLP log export batches.",
			},
		),
		otlpLogUp: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: "verkada_otlp_log_export_up",
				Help: "1 when the last OTLP log export succeeded (or none was needed), 0 when it failed.",
			},
		),
	}

	registry.MustRegister(
		p.eventsTotal,
		p.pollUp,
		p.lastPollTime,
		p.otlpExportedLogs,
		p.otlpLogErrors,
		p.otlpLogUp,
	)

	return p
}

// Run polls Verkada /v2/events until ctx is cancelled.
func (p *Poller) Run(ctx context.Context) {
	p.PollOnce(ctx)

	ticker := time.NewTicker(p.options.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.PollOnce(ctx)
		}
	}
}

// PollOnce runs one event poll cycle. Exported for testing.
func (p *Poller) PollOnce(ctx context.Context) {
	// Refresh device enrichment under its own timeout so slow inventory calls
	// do not consume the ListEvents budget.
	invCtx, cancelInv := context.WithTimeout(ctx, p.options.Timeout)
	p.maybeRefreshInventory(invCtx)
	cancelInv()

	pollCtx, cancelPoll := context.WithTimeout(ctx, p.options.Timeout)
	defer cancelPoll()

	now := p.nowFn()

	p.mu.Lock()
	startTime := p.watermark.Add(-pollOverlap)
	if earliest := now.Add(-maxLookback); startTime.Before(earliest) {
		startTime = earliest
	}
	p.mu.Unlock()

	evts, err := p.api.ListEvents(pollCtx, verkada.EventsQuery{
		ProductTypes: p.options.ProductTypes,
		StartTime:    startTime,
		EndTime:      now,
	})
	if err != nil {
		log.Printf("Verkada events poll failed: %v", err)
		p.pollUp.Set(0)
		return
	}

	// Count events, mark seen, and advance watermark independently of OTLP export so
	// an OTLP collector outage never freezes Prometheus counters or security alerts.
	p.mu.Lock()
	for _, ev := range evts {
		key := eventDedupKey(ev)
		if _, seen := p.seenIDs[key]; seen {
			continue
		}
		p.seenIDs[key] = now

		deviceName := ev.DeviceName
		site := ev.Site
		if meta, ok := p.devices[ev.DeviceID]; ok {
			if deviceName == "" {
				deviceName = meta.name
			}
			if site == "" {
				site = meta.site
			}
		}

		product := ev.ProductType
		if product == "" {
			product = "unknown"
		}
		eventType := ev.EventType
		if eventType == "" {
			eventType = "unknown"
		}

		p.eventsTotal.WithLabelValues(product, eventType, site).Inc()

		if p.sink != nil {
			sevNum, sevText := eventSeverity(eventType)
			p.pendingLogs = append(p.pendingLogs, otlp.LogRecord{
				Time:           ev.Timestamp,
				ObservedTime:   now,
				SeverityNumber: sevNum,
				SeverityText:   sevText,
				Body:           fmt.Sprintf("verkada %s event: %s", product, eventType),
				Attributes: map[string]string{
					"verkada.event.id":     ev.EventID,
					"verkada.product.type": product,
					"verkada.event.type":   eventType,
					"verkada.device.id":    ev.DeviceID,
					"verkada.device.name":  deviceName,
					"verkada.site":         site,
				},
			})
		}
	}

	if len(p.pendingLogs) > maxPendingLogs {
		dropped := len(p.pendingLogs) - maxPendingLogs
		log.Printf("OTLP log buffer full; dropping %d oldest event records", dropped)
		p.pendingLogs = append([]otlp.LogRecord(nil), p.pendingLogs[dropped:]...)
	}

	// Watermark advances to now (never beyond now due to future-clock-skewed events).
	p.watermark = now
	p.pruneSeenLocked(now)

	var toExport []otlp.LogRecord
	if p.sink != nil && len(p.pendingLogs) > 0 {
		toExport = append([]otlp.LogRecord(nil), p.pendingLogs...)
	}
	p.mu.Unlock()

	p.pollUp.Set(1)
	p.lastPollTime.Set(float64(now.Unix()))

	if p.sink != nil {
		if len(toExport) == 0 {
			p.otlpLogUp.Set(1)
			return
		}

		exportCtx, cancelExport := context.WithTimeout(ctx, p.options.Timeout)
		err := p.sink.ExportLogs(exportCtx, toExport)
		cancelExport()
		if err != nil {
			log.Printf("OTLP event log export failed (%d buffered): %v", len(toExport), err)
			p.otlpLogErrors.Inc()
			p.otlpLogUp.Set(0)
			return
		}

		p.mu.Lock()
		// Remove the exported prefix (preserving any newer records if appended concurrently).
		if len(p.pendingLogs) >= len(toExport) {
			p.pendingLogs = p.pendingLogs[len(toExport):]
		} else {
			p.pendingLogs = nil
		}
		p.mu.Unlock()

		p.otlpExportedLogs.Add(float64(len(toExport)))
		p.otlpLogUp.Set(1)
	}
}

func (p *Poller) maybeRefreshInventory(ctx context.Context) {
	p.mu.Lock()
	needsRefresh := p.lastInvRefresh.IsZero() || time.Since(p.lastInvRefresh) >= inventoryRefreshInterval
	p.mu.Unlock()

	if !needsRefresh {
		return
	}

	updated := make(map[string]deviceMeta)
	anySucceeded := false

	if slices.Contains(p.options.ProductTypes, "camera") {
		if cameras, err := p.api.ListCameras(ctx); err != nil {
			log.Printf("Verkada events inventory refresh (cameras) failed: %v", err)
		} else {
			anySucceeded = true
			for _, c := range cameras {
				updated[c.CameraID] = deviceMeta{name: c.Name, site: c.Site}
			}
		}
	}

	if slices.Contains(p.options.ProductTypes, "sensor") {
		if sensors, err := p.api.ListSensors(ctx); err != nil {
			log.Printf("Verkada events inventory refresh (sensors) failed: %v", err)
		} else {
			anySucceeded = true
			for _, s := range sensors {
				updated[s.DeviceID] = deviceMeta{name: s.Name, site: s.Site}
			}
		}
	}

	if slices.Contains(p.options.ProductTypes, "access_control") {
		if doors, err := p.api.ListDoors(ctx); err != nil {
			log.Printf("Verkada events inventory refresh (doors) failed: %v", err)
		} else {
			anySucceeded = true
			for _, d := range doors {
				updated[d.DoorID] = deviceMeta{name: d.Name, site: d.Site.Name}
			}
		}
	}

	if !anySucceeded {
		// Retry on the next poll instead of leaving enrichment empty for 15 minutes.
		return
	}

	p.mu.Lock()
	for id, meta := range updated {
		p.devices[id] = meta
	}
	p.lastInvRefresh = time.Now()
	p.mu.Unlock()
}

func (p *Poller) pruneSeenLocked(now time.Time) {
	cutoff := now.Add(-seenRetention)
	for id, seenAt := range p.seenIDs {
		if seenAt.Before(cutoff) {
			delete(p.seenIDs, id)
		}
	}
}

func eventDedupKey(ev verkada.Event) string {
	if ev.EventID != "" {
		return ev.EventID
	}
	return fmt.Sprintf("%s|%s|%s|%d", ev.ProductType, ev.EventType, ev.DeviceID, ev.Timestamp.UnixNano())
}

func eventSeverity(eventType string) (int, string) {
	lower := strings.ToLower(eventType)
	switch {
	case strings.Contains(lower, "forced"),
		strings.Contains(lower, "tamper"),
		strings.Contains(lower, "offline"),
		strings.Contains(lower, "vape"),
		strings.Contains(lower, "alarm"),
		strings.Contains(lower, "tailgating"),
		strings.Contains(lower, "held_open"),
		strings.Contains(lower, "rejected"),
		strings.Contains(lower, "inactivity"):
		return otlp.SeverityWarn, "WARN"
	default:
		return otlp.SeverityInfo, "INFO"
	}
}
