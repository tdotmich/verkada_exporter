package events

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/tdotmich/verkada_exporter/internal/otlp"
	"github.com/tdotmich/verkada_exporter/internal/verkada"
)

type fakeEventAPI struct {
	events       []verkada.Event
	eventsErr    error
	doors        []verkada.Door
	queries      []verkada.EventsQuery
	sensorCalled bool
}

func (f *fakeEventAPI) ListEvents(ctx context.Context, opts verkada.EventsQuery) ([]verkada.Event, error) {
	f.queries = append(f.queries, opts)
	if f.eventsErr != nil {
		return nil, f.eventsErr
	}
	return f.events, nil
}
func (f *fakeEventAPI) ListCameras(ctx context.Context) ([]verkada.Camera, error) { return nil, nil }
func (f *fakeEventAPI) ListSensors(ctx context.Context) ([]verkada.Sensor, error) {
	f.sensorCalled = true
	return nil, nil
}
func (f *fakeEventAPI) ListDoors(ctx context.Context) ([]verkada.Door, error) { return f.doors, nil }

type recordingSink struct {
	batches [][]otlp.LogRecord
	err     error
}

func (s *recordingSink) ExportLogs(ctx context.Context, records []otlp.LogRecord) error {
	if s.err != nil {
		return s.err
	}
	s.batches = append(s.batches, records)
	return nil
}

func TestPollerEnrichesDedupesAndClampsWatermark(t *testing.T) {
	door := verkada.Door{DoorID: "door-1", Name: "Front Entry"}
	door.Site.Name = "HQ"

	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	api := &fakeEventAPI{
		doors: []verkada.Door{door},
		events: []verkada.Event{
			{
				EventID:     "ev-1",
				DeviceID:    "door-1",
				ProductType: "access_control",
				EventType:   "door_forced_open",
				// Clock-skewed future timestamp must NOT push watermark beyond now.
				Timestamp: now.Add(30 * time.Minute),
			},
		},
	}

	sink := &recordingSink{}
	reg := prometheus.NewRegistry()
	poller := NewPoller(reg, api, sink, Options{
		ProductTypes: []string{"access_control"},
		Interval:     time.Minute,
		Timeout:      5 * time.Second,
	})
	poller.nowFn = func() time.Time { return now }
	poller.watermark = now.Add(-2 * time.Hour) // simulate long outage (> maxLookback)

	poller.PollOnce(context.Background())

	// Must NOT call ListSensors when only access_control is enabled.
	if api.sensorCalled {
		t.Error("expected ListSensors not to be called when sensor product is disabled")
	}

	// Outage lookback must be capped at maxLookback (1h).
	if gotWindow := api.queries[0].EndTime.Sub(api.queries[0].StartTime); gotWindow != maxLookback {
		t.Errorf("expected outage lookback capped at %s, got %s", maxLookback, gotWindow)
	}

	// Watermark must be clamped to now (not now+30m).
	if !poller.watermark.Equal(now) {
		t.Errorf("expected watermark clamped to %s, got %s", now, poller.watermark)
	}

	// Poll again 1 minute later with the same event ID: must be deduplicated, and overlap window must be 5m.
	now = now.Add(time.Minute)
	poller.PollOnce(context.Background())

	if gotStart := api.queries[1].StartTime; !gotStart.Equal(now.Add(-time.Minute - pollOverlap)) {
		t.Errorf("expected 5m overlap window start %s, got %s", now.Add(-time.Minute-pollOverlap), gotStart)
	}

	if got := testutil.ToFloat64(poller.eventsTotal.WithLabelValues("access_control", "door_forced_open", "HQ")); got != 1 {
		t.Errorf("expected 1 deduplicated event for site HQ, got %v", got)
	}
	if len(sink.batches) != 1 || len(sink.batches[0]) != 1 {
		t.Fatalf("expected 1 OTLP log batch with 1 record, got %+v", sink.batches)
	}
	rec := sink.batches[0][0]
	if rec.SeverityText != "WARN" || rec.Attributes["verkada.device.name"] != "Front Entry" || rec.Attributes["verkada.site"] != "HQ" {
		t.Errorf("unexpected OTLP log record: %+v", rec)
	}
}

func TestPollerRetriesEventsWhenOTLPSinkFails(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	api := &fakeEventAPI{
		events: []verkada.Event{
			{EventID: "ev-retry", DeviceID: "cam-1", ProductType: "camera", EventType: "tamper", Timestamp: now},
		},
	}

	sink := &recordingSink{err: errors.New("otlp unavailable")}
	reg := prometheus.NewRegistry()
	poller := NewPoller(reg, api, sink, Options{ProductTypes: []string{"camera"}, Interval: time.Minute, Timeout: 5 * time.Second})
	poller.nowFn = func() time.Time { return now }

	// First poll: Verkada succeeded so Prometheus counters & pollUp must stay healthy even while OTLP sink is down.
	poller.PollOnce(context.Background())
	if got := testutil.ToFloat64(poller.pollUp); got != 1 {
		t.Errorf("expected pollUp=1 even when OTLP export fails, got %v", got)
	}
	if got := testutil.ToFloat64(poller.otlpLogUp); got != 0 {
		t.Errorf("expected otlpLogUp=0 when OTLP export fails, got %v", got)
	}
	if got := testutil.ToFloat64(poller.otlpLogErrors); got != 1 {
		t.Errorf("expected 1 OTLP log error, got %v", got)
	}
	if got := testutil.ToFloat64(poller.eventsTotal.WithLabelValues("camera", "tamper", "")); got != 1 {
		t.Errorf("expected event counter=1 immediately on Verkada poll, got %v", got)
	}

	// Sink recovers: next poll flushes the buffered log record without double-counting the Prometheus counter.
	sink.err = nil
	poller.PollOnce(context.Background())
	if got := testutil.ToFloat64(poller.otlpLogUp); got != 1 {
		t.Errorf("expected otlpLogUp=1 after recovery, got %v", got)
	}
	if got := testutil.ToFloat64(poller.eventsTotal.WithLabelValues("camera", "tamper", "")); got != 1 {
		t.Errorf("expected event counter to stay at 1 without double counting, got %v", got)
	}
	if len(sink.batches) != 1 || len(sink.batches[0]) != 1 {
		t.Errorf("expected 1 delivered OTLP batch after recovery, got %+v", sink.batches)
	}
}
