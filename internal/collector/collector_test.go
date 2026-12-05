package collector

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/tdotmich/verkada_exporter/internal/verkada"
)

// fakeAPI returns fixed data, or errors, instead of calling Verkada.
type fakeAPI struct {
	cameras            []verkada.Camera
	camerasErr         error
	camerasCalls       *atomic.Int32
	camerasDelay       time.Duration
	viewingStations    []verkada.ViewingStation
	viewingStationsErr error
	sensors            []verkada.Sensor
	sensorsErr         error
	sensorReadings     map[string]*verkada.SensorReading
	objectCounts       map[string]*verkada.ObjectCountSample
}

func (api fakeAPI) ListCameras(ctx context.Context) ([]verkada.Camera, error) {
	if api.camerasDelay > 0 {
		time.Sleep(api.camerasDelay)
	}
	if api.camerasCalls != nil {
		api.camerasCalls.Add(1)
	}
	return api.cameras, api.camerasErr
}

func (api fakeAPI) ListViewingStations(ctx context.Context) ([]verkada.ViewingStation, error) {
	return api.viewingStations, api.viewingStationsErr
}

func (api fakeAPI) ListSensors(ctx context.Context) ([]verkada.Sensor, error) {
	return api.sensors, api.sensorsErr
}

func (api fakeAPI) GetLatestSensorReading(ctx context.Context, sensorID string) (*verkada.SensorReading, error) {
	reading, exists := api.sensorReadings[sensorID]
	if !exists {
		return nil, errors.New("verkada API returned HTTP status 404 Not Found")
	}

	return reading, nil
}

func (api fakeAPI) GetLatestObjectCounts(ctx context.Context, cameraID string) (*verkada.ObjectCountSample, error) {
	sample, exists := api.objectCounts[cameraID]
	if !exists {
		return &verkada.ObjectCountSample{CameraID: cameraID}, nil
	}
	return sample, nil
}

func TestCollectCameraMetrics(t *testing.T) {
	api := fakeAPI{cameras: []verkada.Camera{
		{
			CameraID:             "cam-1",
			Name:                 "Front Door",
			Site:                 "HQ",
			SiteID:               "site-1",
			Model:                "CD52",
			Serial:               "ABC123",
			Status:               "Live",
			Firmware:             "Up to date",
			LastOnlineRaw:        json.RawMessage(`1700000000`),
			DeviceRetentionRaw:   json.RawMessage(`30`),
			CloudRetentionRaw:    json.RawMessage(`30`),
			PeopleHistoryEnabled: true,
		},
		{
			CameraID:           "cam-2",
			Name:               "Car Park",
			Site:               "HQ",
			Status:             "Offline",
			DeviceRetentionRaw: json.RawMessage(`7`),
		},
	}}

	expected := `
# HELP verkada_up 1 when all enabled Verkada collectors in the last scrape worked, 0 when one or more failed.
# TYPE verkada_up gauge
verkada_up 1
# HELP verkada_collector_up 1 when a specific Verkada subsystem collector succeeded in the last scrape, 0 when it failed.
# TYPE verkada_collector_up gauge
verkada_collector_up{collector="cameras"} 1
# HELP verkada_camera_online 1 when the camera status is Live, 0 when it is not.
# TYPE verkada_camera_online gauge
verkada_camera_online{camera_id="cam-1",name="Front Door",site="HQ"} 1
verkada_camera_online{camera_id="cam-2",name="Car Park",site="HQ"} 0
# HELP verkada_camera_cloud_retention_days Days of video kept in the Verkada cloud.
# TYPE verkada_camera_cloud_retention_days gauge
verkada_camera_cloud_retention_days{camera_id="cam-1",name="Front Door",site="HQ"} 30
# HELP verkada_camera_last_online_timestamp_seconds Unix time when the camera was last online.
# TYPE verkada_camera_last_online_timestamp_seconds gauge
verkada_camera_last_online_timestamp_seconds{camera_id="cam-1",name="Front Door",site="HQ"} 1.7e+09
# HELP verkada_camera_info Information about the camera. The value is always 1.
# TYPE verkada_camera_info gauge
verkada_camera_info{camera_id="cam-1",firmware="Up to date",model="CD52",name="Front Door",serial="ABC123",site="HQ"} 1
verkada_camera_info{camera_id="cam-2",firmware="",model="",name="Car Park",serial="",site="HQ"} 1
`

	err := testutil.CollectAndCompare(
		New(api, Options{Timeout: time.Second}),
		strings.NewReader(expected),
		"verkada_up",
		"verkada_collector_up",
		"verkada_camera_online",
		"verkada_camera_cloud_retention_days",
		"verkada_camera_last_online_timestamp_seconds",
		"verkada_camera_info",
	)
	if err != nil {
		t.Error(err)
	}
}

func TestCollectAPIErrorAndAnalyticsFailure(t *testing.T) {
	api := fakeAPI{camerasErr: errors.New("verkada API returned HTTP status 429 Too Many Requests")}

	expected := `
# HELP verkada_up 1 when all enabled Verkada collectors in the last scrape worked, 0 when one or more failed.
# TYPE verkada_up gauge
verkada_up 0
# HELP verkada_collector_up 1 when a specific Verkada subsystem collector succeeded in the last scrape, 0 when it failed.
# TYPE verkada_collector_up gauge
verkada_collector_up{collector="analytics"} 0
verkada_collector_up{collector="cameras"} 0
`

	err := testutil.CollectAndCompare(
		New(api, Options{Timeout: time.Second, CameraAnalytics: true}),
		strings.NewReader(expected),
		"verkada_up",
		"verkada_collector_up",
	)
	if err != nil {
		t.Error(err)
	}

	count := testutil.CollectAndCount(New(api, Options{Timeout: time.Second}), "verkada_camera_online")
	if count != 0 {
		t.Errorf("expected no camera metrics, got %d", count)
	}
}

func TestCollectViewingStationsWhenCamerasFail(t *testing.T) {
	api := fakeAPI{
		camerasErr: errors.New("cameras 500"),
		viewingStations: []verkada.ViewingStation{
			{
				DeviceID:   "vs-1",
				Name:       "Security Desk",
				SiteID:     "site-1",
				Serial:     "VS123",
				LastStatus: "online",
				AppVersion: "2.4.0",
				LastSeenAt: json.RawMessage(`"1700000000"`),
			},
			{
				DeviceID:   "vs-2",
				Name:       "Lobby",
				SiteID:     "site-1",
				LastStatus: "offline",
			},
		},
	}

	expected := `
# HELP verkada_up 1 when all enabled Verkada collectors in the last scrape worked, 0 when one or more failed.
# TYPE verkada_up gauge
verkada_up 0
# HELP verkada_collector_up 1 when a specific Verkada subsystem collector succeeded in the last scrape, 0 when it failed.
# TYPE verkada_collector_up gauge
verkada_collector_up{collector="cameras"} 0
verkada_collector_up{collector="viewing_stations"} 1
# HELP verkada_viewing_station_online 1 when the viewing station status is online, 0 when it is not.
# TYPE verkada_viewing_station_online gauge
verkada_viewing_station_online{device_id="vs-1",name="Security Desk",site_id="site-1"} 1
verkada_viewing_station_online{device_id="vs-2",name="Lobby",site_id="site-1"} 0
# HELP verkada_viewing_station_last_seen_timestamp_seconds Unix time when the viewing station was last online.
# TYPE verkada_viewing_station_last_seen_timestamp_seconds gauge
verkada_viewing_station_last_seen_timestamp_seconds{device_id="vs-1",name="Security Desk",site_id="site-1"} 1.7e+09
`

	err := testutil.CollectAndCompare(
		New(api, Options{Timeout: time.Second, ViewingStations: true}),
		strings.NewReader(expected),
		"verkada_up",
		"verkada_collector_up",
		"verkada_viewing_station_online",
		"verkada_viewing_station_last_seen_timestamp_seconds",
	)
	if err != nil {
		t.Error(err)
	}
}

func TestCollectAutoDiscoveredSensorsAndAnalytics(t *testing.T) {
	api := fakeAPI{
		cameras: []verkada.Camera{
			{CameraID: "cam-1", Name: "Entry", Site: "HQ", Status: "Live", PeopleHistoryEnabled: true},
		},
		sensors: []verkada.Sensor{
			{
				DeviceID: "s-1",
				Name:     "Server Room",
				Site:     "HQ",
				Model:    "SV25",
				Serial:   "SN-1",
				Online:   true,
				HasState: true,
				Readings: map[string]float64{"temperature": 22.0},
			},
		},
		objectCounts: map[string]*verkada.ObjectCountSample{
			"cam-1": {
				CameraID:        "cam-1",
				Timestamp:       1700000000,
				PersonCount:     4,
				HasPersonCount:  true,
				VehicleCount:    1,
				HasVehicleCount: true,
				HasData:         true,
			},
		},
	}

	expected := `
# HELP verkada_up 1 when all enabled Verkada collectors in the last scrape worked, 0 when one or more failed.
# TYPE verkada_up gauge
verkada_up 1
# HELP verkada_sensor_online 1 when the environmental sensor reports online via Verkada V2 API, 0 when offline.
# TYPE verkada_sensor_online gauge
verkada_sensor_online{name="Server Room",sensor_id="s-1",site="HQ"} 1
# HELP verkada_sensor_reading Newest reading of an environmental sensor, in the units Verkada uses. The reading label says what it measures.
# TYPE verkada_sensor_reading gauge
verkada_sensor_reading{name="Server Room",reading="temperature",sensor_id="s-1",site="HQ"} 22
# HELP verkada_camera_detected_people Newest people count detected by the camera.
# TYPE verkada_camera_detected_people gauge
verkada_camera_detected_people{camera_id="cam-1",name="Entry",site="HQ"} 4
# HELP verkada_camera_detected_vehicles Newest vehicle count detected by the camera.
# TYPE verkada_camera_detected_vehicles gauge
verkada_camera_detected_vehicles{camera_id="cam-1",name="Entry",site="HQ"} 1
`

	err := testutil.CollectAndCompare(
		New(api, Options{Timeout: time.Second, AutoDiscoverSensors: true, CameraAnalytics: true}),
		strings.NewReader(expected),
		"verkada_up",
		"verkada_sensor_online",
		"verkada_sensor_reading",
		"verkada_camera_detected_people",
		"verkada_camera_detected_vehicles",
	)
	if err != nil {
		t.Error(err)
	}
}

func TestCollectExplicitSensorsPartialFailure(t *testing.T) {
	api := fakeAPI{sensorReadings: map[string]*verkada.SensorReading{
		"sensor-1": {
			SensorID: "sensor-1",
			Name:     "Server Room",
			Site:     "HQ",
			Time:     1700000000,
			Values:   map[string]float64{"temperature": 21.5, "humidity": 40},
		},
		"sensor-2": {
			SensorID: "sensor-2",
			Name:     "Bathroom",
			Site:     "HQ",
			Values:   map[string]float64{},
		},
	}}

	expected := `
# HELP verkada_up 1 when all enabled Verkada collectors in the last scrape worked, 0 when one or more failed.
# TYPE verkada_up gauge
verkada_up 0
# HELP verkada_collector_up 1 when a specific Verkada subsystem collector succeeded in the last scrape, 0 when it failed.
# TYPE verkada_collector_up gauge
verkada_collector_up{collector="cameras"} 1
verkada_collector_up{collector="sensors"} 0
# HELP verkada_sensor_reading Newest reading of an environmental sensor, in the units Verkada uses. The reading label says what it measures.
# TYPE verkada_sensor_reading gauge
verkada_sensor_reading{name="Server Room",reading="humidity",sensor_id="sensor-1",site="HQ"} 40
verkada_sensor_reading{name="Server Room",reading="temperature",sensor_id="sensor-1",site="HQ"} 21.5
# HELP verkada_sensor_reporting 1 when the environmental sensor sent a reading in the last 10 minutes, 0 when it did not.
# TYPE verkada_sensor_reporting gauge
verkada_sensor_reporting{name="Bathroom",sensor_id="sensor-2",site="HQ"} 0
verkada_sensor_reporting{name="Server Room",sensor_id="sensor-1",site="HQ"} 1
`

	err := testutil.CollectAndCompare(
		New(api, Options{Timeout: time.Second, SensorIDs: []string{"sensor-1", "sensor-2", "sensor-3"}}),
		strings.NewReader(expected),
		"verkada_up",
		"verkada_collector_up",
		"verkada_sensor_reading",
		"verkada_sensor_reporting",
	)
	if err != nil {
		t.Error(err)
	}
}

func TestCollectSingleflightAndCacheTTL(t *testing.T) {
	var calls atomic.Int32
	api := fakeAPI{
		camerasCalls: &calls,
		camerasDelay: 30 * time.Millisecond,
		cameras:      []verkada.Camera{{CameraID: "cam-1", Name: "A", Status: "Live"}},
	}

	c := New(api, Options{Timeout: time.Second, CacheTTL: 5 * time.Second})

	// Run 5 concurrent scrapes simultaneously; singleflight must coalesce them into 1 API call.
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if n := testutil.CollectAndCount(c, "verkada_camera_online"); n != 1 {
				t.Errorf("expected 1 camera metric, got %d", n)
			}
		}()
	}
	wg.Wait()

	// Subsequent scrape within CacheTTL must also reuse cache.
	_ = testutil.CollectAndCount(c, "verkada_camera_online")

	if got := calls.Load(); got != 1 {
		t.Errorf("expected singleflight + cache to call ListCameras once, got %d", got)
	}
}
