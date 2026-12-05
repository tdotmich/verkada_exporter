package collector

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/tdotmich/verkada_exporter/internal/verkada"
)

// VerkadaAPI is the part of the Verkada client the collector needs.
// The tests use a fake one, so they do not need a Verkada account.
type VerkadaAPI interface {
	ListCameras(ctx context.Context) ([]verkada.Camera, error)
	ListViewingStations(ctx context.Context) ([]verkada.ViewingStation, error)
	ListSensors(ctx context.Context) ([]verkada.Sensor, error)
	GetLatestSensorReading(ctx context.Context, sensorID string) (*verkada.SensorReading, error)
	GetLatestObjectCounts(ctx context.Context, cameraID string) (*verkada.ObjectCountSample, error)
}

// Options says what the collector gets from Verkada, in addition to the cameras.
type Options struct {
	Timeout             time.Duration
	ViewingStations     bool
	AutoDiscoverSensors bool
	SensorIDs           []string
	CameraAnalytics     bool
	AnalyticsCameraIDs  []string
	Concurrency         int
	CacheTTL            time.Duration
}

// Collector gets data from Verkada when Prometheus (or OTLP push) collects metrics.
// Concurrent scrapes share one in-flight Verkada call (singleflight), and optional
// short-TTL caching protects against HA Prometheus scrape doubling and 429 rate limits.
type Collector struct {
	api     VerkadaAPI
	options Options

	cacheMu     sync.Mutex
	cachedAt    time.Time
	cached      []prometheus.Metric
	inFlight    bool
	inFlightCh  chan struct{}
	inFlightRes []prometheus.Metric

	up                *prometheus.Desc
	scrapeDuration    *prometheus.Desc
	collectorUp       *prometheus.Desc
	collectorDuration *prometheus.Desc

	cameraInfo     *prometheus.Desc
	cameraOnline   *prometheus.Desc
	lastOnline     *prometheus.Desc
	deviceRetain   *prometheus.Desc
	cloudRetain    *prometheus.Desc
	peopleHistory  *prometheus.Desc
	vehicleHistory *prometheus.Desc

	cameraDetectedPeople   *prometheus.Desc
	cameraDetectedVehicles *prometheus.Desc
	cameraAnalyticsTime    *prometheus.Desc

	viewingStationInfo     *prometheus.Desc
	viewingStationOnline   *prometheus.Desc
	viewingStationLastSeen *prometheus.Desc

	sensorInfo        *prometheus.Desc
	sensorOnline      *prometheus.Desc
	sensorReading     *prometheus.Desc
	sensorReporting   *prometheus.Desc
	sensorLastReading *prometheus.Desc
}

// Every camera metric has these labels, so you can see which camera it is without a join.
var cameraLabels = []string{"camera_id", "name", "site"}

// The viewing station API gives a site ID, not a site name. Keeping labels stable avoids breaking existing series.
var viewingStationLabels = []string{"device_id", "name", "site_id"}

var sensorLabels = []string{"sensor_id", "name", "site"}

func New(api VerkadaAPI, options Options) *Collector {
	if options.Concurrency <= 0 {
		options.Concurrency = 5
	}
	if options.Timeout <= 0 {
		options.Timeout = 20 * time.Second
	}

	return &Collector{
		api:     api,
		options: options,

		up: prometheus.NewDesc(
			"verkada_up",
			"1 when all enabled Verkada collectors in the last scrape worked, 0 when one or more failed.",
			nil, nil,
		),
		scrapeDuration: prometheus.NewDesc(
			"verkada_scrape_duration_seconds",
			"Total time the exporter took to get the data from the Verkada API.",
			nil, nil,
		),
		collectorUp: prometheus.NewDesc(
			"verkada_collector_up",
			"1 when a specific Verkada subsystem collector succeeded in the last scrape, 0 when it failed.",
			[]string{"collector"}, nil,
		),
		collectorDuration: prometheus.NewDesc(
			"verkada_collector_duration_seconds",
			"Duration of a specific Verkada subsystem collector.",
			[]string{"collector"}, nil,
		),

		cameraInfo: prometheus.NewDesc(
			"verkada_camera_info",
			"Information about the camera. The value is always 1.",
			append(cameraLabels, "model", "serial", "firmware"), nil,
		),
		cameraOnline: prometheus.NewDesc(
			"verkada_camera_online",
			"1 when the camera status is Live, 0 when it is not.",
			cameraLabels, nil,
		),
		lastOnline: prometheus.NewDesc(
			"verkada_camera_last_online_timestamp_seconds",
			"Unix time when the camera was last online.",
			cameraLabels, nil,
		),
		deviceRetain: prometheus.NewDesc(
			"verkada_camera_device_retention_days",
			"Days of video the camera keeps on the device.",
			cameraLabels, nil,
		),
		cloudRetain: prometheus.NewDesc(
			"verkada_camera_cloud_retention_days",
			"Days of video kept in the Verkada cloud.",
			cameraLabels, nil,
		),
		peopleHistory: prometheus.NewDesc(
			"verkada_camera_people_history_enabled",
			"1 when people history is on for the camera.",
			cameraLabels, nil,
		),
		vehicleHistory: prometheus.NewDesc(
			"verkada_camera_vehicle_history_enabled",
			"1 when vehicle history is on for the camera.",
			cameraLabels, nil,
		),

		cameraDetectedPeople: prometheus.NewDesc(
			"verkada_camera_detected_people",
			"Newest people count detected by the camera.",
			cameraLabels, nil,
		),
		cameraDetectedVehicles: prometheus.NewDesc(
			"verkada_camera_detected_vehicles",
			"Newest vehicle count detected by the camera.",
			cameraLabels, nil,
		),
		cameraAnalyticsTime: prometheus.NewDesc(
			"verkada_camera_analytics_last_timestamp_seconds",
			"Unix time of the newest people/vehicle count sample for the camera.",
			cameraLabels, nil,
		),

		viewingStationInfo: prometheus.NewDesc(
			"verkada_viewing_station_info",
			"Information about the viewing station. The value is always 1.",
			append(viewingStationLabels, "serial", "app_version"), nil,
		),
		viewingStationOnline: prometheus.NewDesc(
			"verkada_viewing_station_online",
			"1 when the viewing station status is online, 0 when it is not.",
			viewingStationLabels, nil,
		),
		viewingStationLastSeen: prometheus.NewDesc(
			"verkada_viewing_station_last_seen_timestamp_seconds",
			"Unix time when the viewing station was last online.",
			viewingStationLabels, nil,
		),

		sensorInfo: prometheus.NewDesc(
			"verkada_sensor_info",
			"Information about an auto-discovered environmental sensor. The value is always 1.",
			append(sensorLabels, "model", "serial"), nil,
		),
		sensorOnline: prometheus.NewDesc(
			"verkada_sensor_online",
			"1 when the environmental sensor reports online via Verkada V2 API, 0 when offline.",
			sensorLabels, nil,
		),
		sensorReading: prometheus.NewDesc(
			"verkada_sensor_reading",
			"Newest reading of an environmental sensor, in the units Verkada uses. The reading label says what it measures.",
			append(sensorLabels, "reading"), nil,
		),
		sensorReporting: prometheus.NewDesc(
			"verkada_sensor_reporting",
			"1 when the environmental sensor sent a reading in the last 10 minutes, 0 when it did not.",
			sensorLabels, nil,
		),
		sensorLastReading: prometheus.NewDesc(
			"verkada_sensor_last_reading_timestamp_seconds",
			"Unix time of the newest reading of the environmental sensor.",
			sensorLabels, nil,
		),
	}
}

// Describe sends the description of each metric to Prometheus.
func (collector *Collector) Describe(descriptions chan<- *prometheus.Desc) {
	descriptions <- collector.up
	descriptions <- collector.scrapeDuration
	descriptions <- collector.collectorUp
	descriptions <- collector.collectorDuration
	descriptions <- collector.cameraInfo
	descriptions <- collector.cameraOnline
	descriptions <- collector.lastOnline
	descriptions <- collector.deviceRetain
	descriptions <- collector.cloudRetain
	descriptions <- collector.peopleHistory
	descriptions <- collector.vehicleHistory
	descriptions <- collector.cameraDetectedPeople
	descriptions <- collector.cameraDetectedVehicles
	descriptions <- collector.cameraAnalyticsTime
	descriptions <- collector.viewingStationInfo
	descriptions <- collector.viewingStationOnline
	descriptions <- collector.viewingStationLastSeen
	descriptions <- collector.sensorInfo
	descriptions <- collector.sensorOnline
	descriptions <- collector.sensorReading
	descriptions <- collector.sensorReporting
	descriptions <- collector.sensorLastReading
}

// Collect runs on each scrape (with singleflight deduplication and optional short-TTL caching).
func (collector *Collector) Collect(metrics chan<- prometheus.Metric) {
	snapshot := collector.collectSnapshot()
	for _, m := range snapshot {
		metrics <- m
	}
}

func (collector *Collector) collectSnapshot() []prometheus.Metric {
	collector.cacheMu.Lock()

	if collector.options.CacheTTL > 0 && len(collector.cached) > 0 && time.Since(collector.cachedAt) < collector.options.CacheTTL {
		snapshot := collector.cached
		collector.cacheMu.Unlock()
		return snapshot
	}

	if collector.inFlight {
		waitCh := collector.inFlightCh
		collector.cacheMu.Unlock()
		<-waitCh
		collector.cacheMu.Lock()
		snapshot := collector.inFlightRes
		collector.cacheMu.Unlock()
		return snapshot
	}

	collector.inFlight = true
	waitCh := make(chan struct{})
	collector.inFlightCh = waitCh
	collector.cacheMu.Unlock()

	var snapshot []prometheus.Metric
	defer func() {
		collector.cacheMu.Lock()
		collector.inFlightRes = snapshot
		if collector.options.CacheTTL > 0 && len(snapshot) > 0 {
			collector.cached = snapshot
			collector.cachedAt = time.Now()
		}
		collector.inFlight = false
		close(waitCh)
		collector.cacheMu.Unlock()
	}()

	snapshot = collector.scrapeFresh()
	return snapshot
}

func (collector *Collector) scrapeFresh() []prometheus.Metric {
	ctx, cancel := context.WithTimeout(context.Background(), collector.options.Timeout)
	defer cancel()

	startTime := time.Now()
	sem := make(chan struct{}, collector.options.Concurrency)

	var (
		outMu     sync.Mutex
		out       []prometheus.Metric
		allWorked = true
		cameras   []verkada.Camera
	)

	appendMetrics := func(ms ...prometheus.Metric) {
		outMu.Lock()
		out = append(out, ms...)
		outMu.Unlock()
	}

	markFailed := func() {
		outMu.Lock()
		allWorked = false
		outMu.Unlock()
	}

	// Step 1: Cameras run first so analytics can discover history-enabled cameras without a second list call.
	camStart := time.Now()
	camList, camMetrics, camErr := collector.fetchCameras(ctx, sem)
	camDur := time.Since(camStart).Seconds()
	if camErr != nil {
		log.Printf("Verkada cameras scrape failed: %v", camErr)
		markFailed()
	} else {
		cameras = camList
		appendMetrics(camMetrics...)
	}
	appendMetrics(
		prometheus.MustNewConstMetric(collector.collectorUp, prometheus.GaugeValue, boolToFloat(camErr == nil), "cameras"),
		prometheus.MustNewConstMetric(collector.collectorDuration, prometheus.GaugeValue, camDur, "cameras"),
	)

	// Step 2: Run optional subsystems (viewing stations, sensors, camera analytics) concurrently.
	var wg sync.WaitGroup

	if collector.options.ViewingStations {
		wg.Add(1)
		go func() {
			defer wg.Done()
			subStart := time.Now()
			vsMetrics, err := collector.fetchViewingStations(ctx, sem)
			subDur := time.Since(subStart).Seconds()
			if err != nil {
				log.Printf("Verkada viewing stations scrape failed: %v", err)
				markFailed()
			} else {
				appendMetrics(vsMetrics...)
			}
			appendMetrics(
				prometheus.MustNewConstMetric(collector.collectorUp, prometheus.GaugeValue, boolToFloat(err == nil), "viewing_stations"),
				prometheus.MustNewConstMetric(collector.collectorDuration, prometheus.GaugeValue, subDur, "viewing_stations"),
			)
		}()
	}

	if collector.options.AutoDiscoverSensors || len(collector.options.SensorIDs) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			subStart := time.Now()
			sensorMetrics, err := collector.fetchSensors(ctx, sem)
			subDur := time.Since(subStart).Seconds()
			if err != nil {
				log.Printf("Verkada sensors scrape failed: %v", err)
				markFailed()
			}
			if len(sensorMetrics) > 0 {
				appendMetrics(sensorMetrics...)
			}
			appendMetrics(
				prometheus.MustNewConstMetric(collector.collectorUp, prometheus.GaugeValue, boolToFloat(err == nil), "sensors"),
				prometheus.MustNewConstMetric(collector.collectorDuration, prometheus.GaugeValue, subDur, "sensors"),
			)
		}()
	}

	if collector.options.CameraAnalytics || len(collector.options.AnalyticsCameraIDs) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			subStart := time.Now()
			analyticsMetrics, err := collector.fetchCameraAnalytics(ctx, sem, cameras, camErr)
			subDur := time.Since(subStart).Seconds()
			if err != nil {
				log.Printf("Verkada camera analytics scrape failed: %v", err)
				markFailed()
			}
			if len(analyticsMetrics) > 0 {
				appendMetrics(analyticsMetrics...)
			}
			appendMetrics(
				prometheus.MustNewConstMetric(collector.collectorUp, prometheus.GaugeValue, boolToFloat(err == nil), "analytics"),
				prometheus.MustNewConstMetric(collector.collectorDuration, prometheus.GaugeValue, subDur, "analytics"),
			)
		}()
	}

	wg.Wait()

	appendMetrics(
		prometheus.MustNewConstMetric(collector.scrapeDuration, prometheus.GaugeValue, time.Since(startTime).Seconds()),
		prometheus.MustNewConstMetric(collector.up, prometheus.GaugeValue, boolToFloat(allWorked)),
	)

	return out
}

func withSemaphore[T any](ctx context.Context, sem chan struct{}, fn func() (T, error)) (T, error) {
	var zero T
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
		return fn()
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

func (collector *Collector) fetchCameras(ctx context.Context, sem chan struct{}) ([]verkada.Camera, []prometheus.Metric, error) {
	cameras, err := withSemaphore(ctx, sem, func() ([]verkada.Camera, error) {
		return collector.api.ListCameras(ctx)
	})
	if err != nil {
		return nil, nil, err
	}

	var ms []prometheus.Metric
	for _, camera := range cameras {
		labels := []string{camera.CameraID, camera.Name, camera.Site}

		ms = append(ms,
			prometheus.MustNewConstMetric(
				collector.cameraInfo, prometheus.GaugeValue, 1,
				camera.CameraID, camera.Name, camera.Site, camera.Model, camera.Serial, camera.Firmware,
			),
			prometheus.MustNewConstMetric(
				collector.cameraOnline, prometheus.GaugeValue, boolToFloat(camera.IsOnline()), labels...,
			),
		)

		if lastOnline, ok := camera.LastOnline(); ok && lastOnline > 0 {
			ms = append(ms, prometheus.MustNewConstMetric(
				collector.lastOnline, prometheus.GaugeValue, lastOnline, labels...,
			))
		}

		if devRetain, ok := camera.DeviceRetentionDays(); ok {
			ms = append(ms, prometheus.MustNewConstMetric(
				collector.deviceRetain, prometheus.GaugeValue, devRetain, labels...,
			))
		}

		if cloudRetain, ok := camera.CloudRetentionDays(); ok {
			ms = append(ms, prometheus.MustNewConstMetric(
				collector.cloudRetain, prometheus.GaugeValue, cloudRetain, labels...,
			))
		}

		ms = append(ms,
			prometheus.MustNewConstMetric(
				collector.peopleHistory, prometheus.GaugeValue, boolToFloat(camera.PeopleHistoryEnabled), labels...,
			),
			prometheus.MustNewConstMetric(
				collector.vehicleHistory, prometheus.GaugeValue, boolToFloat(camera.VehicleHistoryEnabled), labels...,
			),
		)
	}

	return cameras, ms, nil
}

func (collector *Collector) fetchViewingStations(ctx context.Context, sem chan struct{}) ([]prometheus.Metric, error) {
	viewingStations, err := withSemaphore(ctx, sem, func() ([]verkada.ViewingStation, error) {
		return collector.api.ListViewingStations(ctx)
	})
	if err != nil {
		return nil, err
	}

	var ms []prometheus.Metric
	for _, vs := range viewingStations {
		labels := []string{vs.DeviceID, vs.Name, vs.SiteID}

		ms = append(ms,
			prometheus.MustNewConstMetric(
				collector.viewingStationInfo, prometheus.GaugeValue, 1,
				vs.DeviceID, vs.Name, vs.SiteID, vs.Serial, vs.AppVersion,
			),
			prometheus.MustNewConstMetric(
				collector.viewingStationOnline, prometheus.GaugeValue, boolToFloat(vs.IsOnline()), labels...,
			),
		)

		if lastSeen, ok := vs.LastSeen(); ok && lastSeen > 0 {
			ms = append(ms, prometheus.MustNewConstMetric(
				collector.viewingStationLastSeen, prometheus.GaugeValue, lastSeen, labels...,
			))
		}
	}

	return ms, nil
}

func (collector *Collector) fetchSensors(ctx context.Context, sem chan struct{}) ([]prometheus.Metric, error) {
	var (
		ms          []prometheus.Metric
		firstErr    error
		sensorsMeta = map[string]verkada.Sensor{}
		needDataIDs []string
		seenIDs     = map[string]bool{}
	)

	if collector.options.AutoDiscoverSensors {
		discovered, err := withSemaphore(ctx, sem, func() ([]verkada.Sensor, error) {
			return collector.api.ListSensors(ctx)
		})
		if err != nil {
			firstErr = err
		} else {
			for _, s := range discovered {
				if s.DeviceID == "" || seenIDs[s.DeviceID] {
					continue
				}
				seenIDs[s.DeviceID] = true
				sensorsMeta[s.DeviceID] = s

				ms = append(ms, prometheus.MustNewConstMetric(
					collector.sensorInfo, prometheus.GaugeValue, 1,
					s.DeviceID, s.Name, s.Site, s.Model, s.Serial,
				))

				if s.HasState {
					ms = append(ms, prometheus.MustNewConstMetric(
						collector.sensorOnline, prometheus.GaugeValue, boolToFloat(s.Online),
						s.DeviceID, s.Name, s.Site,
					))
				}

				// Use inline V2 readings when present to avoid extra per-sensor HTTP calls.
				// Only sensor_reading is emitted here (sensor_reporting requires a reading timestamp).
				if len(s.Readings) > 0 {
					for readingName, val := range s.Readings {
						ms = append(ms, prometheus.MustNewConstMetric(
							collector.sensorReading, prometheus.GaugeValue, val,
							s.DeviceID, s.Name, s.Site, readingName,
						))
					}
				} else {
					needDataIDs = append(needDataIDs, s.DeviceID)
				}
			}
		}
	}

	for _, id := range collector.options.SensorIDs {
		if id == "" || seenIDs[id] {
			continue
		}
		seenIDs[id] = true
		needDataIDs = append(needDataIDs, id)
	}

	if len(needDataIDs) == 0 {
		return ms, firstErr
	}

	var (
		resMu sync.Mutex
		wg    sync.WaitGroup
	)

	for _, sensorID := range needDataIDs {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()

			reading, err := withSemaphore(ctx, sem, func() (*verkada.SensorReading, error) {
				return collector.api.GetLatestSensorReading(ctx, id)
			})

			resMu.Lock()
			defer resMu.Unlock()

			if err != nil {
				log.Printf("Verkada sensor %s scrape failed: %v", id, err)
				if firstErr == nil {
					firstErr = err
				}
				return
			}

			name := reading.Name
			site := reading.Site
			if meta, ok := sensorsMeta[id]; ok {
				if name == "" {
					name = meta.Name
				}
				if site == "" {
					site = meta.Site
				}
			}

			labels := []string{reading.SensorID, name, site}
			reporting := reading.Time > 0

			ms = append(ms, prometheus.MustNewConstMetric(
				collector.sensorReporting, prometheus.GaugeValue, boolToFloat(reporting), labels...,
			))

			if !reporting {
				return
			}

			ms = append(ms, prometheus.MustNewConstMetric(
				collector.sensorLastReading, prometheus.GaugeValue, reading.Time, labels...,
			))

			for readingName, val := range reading.Values {
				ms = append(ms, prometheus.MustNewConstMetric(
					collector.sensorReading, prometheus.GaugeValue, val,
					reading.SensorID, name, site, readingName,
				))
			}
		}(sensorID)
	}

	wg.Wait()
	return ms, firstErr
}

func (collector *Collector) fetchCameraAnalytics(
	ctx context.Context,
	sem chan struct{},
	cameras []verkada.Camera,
	camErr error,
) ([]prometheus.Metric, error) {
	if len(collector.options.AnalyticsCameraIDs) == 0 && camErr != nil {
		return nil, errors.New("cameras list failed; cannot discover analytics-enabled cameras")
	}

	camByID := make(map[string]verkada.Camera, len(cameras))
	for _, c := range cameras {
		camByID[c.CameraID] = c
	}

	var targetIDs []string
	if len(collector.options.AnalyticsCameraIDs) > 0 {
		targetIDs = collector.options.AnalyticsCameraIDs
	} else {
		for _, c := range cameras {
			if c.IsOnline() && (c.PeopleHistoryEnabled || c.VehicleHistoryEnabled) {
				targetIDs = append(targetIDs, c.CameraID)
			}
		}
	}

	if len(targetIDs) == 0 {
		return nil, nil
	}

	var (
		resMu    sync.Mutex
		ms       []prometheus.Metric
		firstErr error
		wg       sync.WaitGroup
	)

	for _, camID := range targetIDs {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()

			sample, err := withSemaphore(ctx, sem, func() (*verkada.ObjectCountSample, error) {
				return collector.api.GetLatestObjectCounts(ctx, id)
			})

			resMu.Lock()
			defer resMu.Unlock()

			if err != nil {
				log.Printf("Verkada camera analytics %s scrape failed: %v", id, err)
				if firstErr == nil {
					firstErr = err
				}
				return
			}

			if !sample.HasData {
				return
			}

			cam := camByID[id]
			labels := []string{id, cam.Name, cam.Site}

			if sample.HasPersonCount {
				ms = append(ms, prometheus.MustNewConstMetric(
					collector.cameraDetectedPeople, prometheus.GaugeValue, sample.PersonCount, labels...,
				))
			}
			if sample.HasVehicleCount {
				ms = append(ms, prometheus.MustNewConstMetric(
					collector.cameraDetectedVehicles, prometheus.GaugeValue, sample.VehicleCount, labels...,
				))
			}
			ms = append(ms, prometheus.MustNewConstMetric(
				collector.cameraAnalyticsTime, prometheus.GaugeValue, sample.Timestamp, labels...,
			))
		}(camID)
	}

	wg.Wait()
	return ms, firstErr
}

func boolToFloat(value bool) float64 {
	if value {
		return 1
	}

	return 0
}
