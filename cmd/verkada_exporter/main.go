package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tdotmich/verkada_exporter/internal/collector"
	"github.com/tdotmich/verkada_exporter/internal/events"
	"github.com/tdotmich/verkada_exporter/internal/otlp"
	"github.com/tdotmich/verkada_exporter/internal/verkada"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/exporter-toolkit/web"
)

// version is set at build time by the release pipeline (-ldflags "-X main.version=...").
var version = "dev"

func main() {
	var apiURL string
	var listenAddress string
	var webConfigFilePath string
	var timeout time.Duration
	var concurrency int
	var cacheTTL time.Duration
	var viewingStations bool
	var autoSensors bool
	var sensorIDList string
	var cameraAnalytics bool
	var analyticsCameraIDList string
	var enableEvents bool
	var eventsProductList string
	var eventsInterval time.Duration
	var otlpEndpoint string
	var otlpMetricsInterval time.Duration
	var showVersion bool

	flag.StringVar(
		&apiURL,
		"verkada.api-url",
		"https://api.verkada.com",
		"Verkada API URL for your region",
	)

	flag.DurationVar(
		&timeout,
		"verkada.timeout",
		20*time.Second,
		"Time limit for the Verkada API calls in one scrape or event poll",
	)

	flag.IntVar(
		&concurrency,
		"verkada.concurrency",
		5,
		"Maximum concurrent Verkada API requests during a scrape",
	)

	flag.DurationVar(
		&cacheTTL,
		"verkada.cache-ttl",
		15*time.Second,
		"Cache scrape results for this duration to protect against duplicate/HA scrapes (0 disables caching)",
	)

	// Viewing stations are off by default. The API key needs extra access for them, and
	// without it every scrape would fail.
	flag.BoolVar(
		&viewingStations,
		"verkada.viewing-stations",
		false,
		"Also export viewing station status",
	)

	flag.BoolVar(
		&autoSensors,
		"verkada.sensors",
		false,
		"Auto-discover environmental sensors via Verkada V2 API (GET /v2/environment/sensors)",
	)

	flag.StringVar(
		&sensorIDList,
		"verkada.sensor-ids",
		"",
		"Comma-separated environmental sensor IDs to export (for V1-only API keys or explicit subsets)",
	)

	flag.BoolVar(
		&cameraAnalytics,
		"verkada.camera-analytics",
		false,
		"Also export camera people/vehicle object counts (GET /cameras/v1/analytics/object_counts)",
	)

	flag.StringVar(
		&analyticsCameraIDList,
		"verkada.analytics-camera-ids",
		"",
		"Optional comma-separated camera IDs for object counts (defaults to live cameras with people/vehicle history enabled)",
	)

	flag.BoolVar(
		&enableEvents,
		"verkada.events",
		false,
		"Poll unified Verkada V2 events (Access Control, Cameras, Sensors) for event counters and OTLP logs",
	)

	flag.StringVar(
		&eventsProductList,
		"verkada.events-products",
		"camera,access_control,sensor",
		"Comma-separated product_types to request from GET /v2/events",
	)

	flag.DurationVar(
		&eventsInterval,
		"verkada.events-interval",
		60*time.Second,
		"How often to poll GET /v2/events when -verkada.events is enabled",
	)

	// Explicit opt-in so ambient OTEL_EXPORTER_OTLP_ENDPOINT injected by Kubernetes operators
	// does not silently double Verkada API scrape traffic unless intended.
	flag.StringVar(
		&otlpEndpoint,
		"otlp.endpoint",
		"",
		"Optional OTLP/HTTP base endpoint (for example http://localhost:4318) to enable OTLP logs/metrics push",
	)

	flag.DurationVar(
		&otlpMetricsInterval,
		"otlp.metrics-interval",
		0,
		"Optional interval to push metrics over OTLP/HTTP when -otlp.endpoint is set (0 keeps /metrics pull and logs-only OTLP)",
	)

	flag.StringVar(
		&listenAddress,
		"web.listen-address",
		":10061",
		"Address for the Prometheus metrics server",
	)

	flag.StringVar(
		&webConfigFilePath,
		"web.config.file",
		"",
		"Optional path to a web config file that turns on TLS or basic auth for /metrics",
	)

	flag.BoolVar(
		&showVersion,
		"version",
		false,
		"Print the version and exit",
	)

	flag.Parse()

	if showVersion {
		fmt.Println("verkada_exporter", version)
		return
	}

	// The API key comes from an environment variable, so it is never in a file or in the process list.
	apiKey, exists := os.LookupEnv("VERKADA_API_KEY")
	if !exists || apiKey == "" {
		log.Fatal("VERKADA_API_KEY is required")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	sensorIDs := parseCSVList(sensorIDList)
	analyticsCameraIDs := parseCSVList(analyticsCameraIDList)
	eventsProducts := parseCSVList(eventsProductList)

	log.Printf("Starting verkada_exporter %s", version)
	log.Printf("Verkada API URL: %s", apiURL)
	log.Printf("Exporter listening address: %s", listenAddress)
	log.Printf(
		"Collectors: cameras=true viewing_stations=%t sensors_v2=%t explicit_sensors=%d camera_analytics=%t events=%t",
		viewingStations,
		autoSensors,
		len(sensorIDs),
		cameraAnalytics || len(analyticsCameraIDs) > 0,
		enableEvents,
	)

	verkadaClient := verkada.NewClient(apiURL, apiKey, timeout)

	// We use our own registry, so /metrics and OTLP push export only the metrics registered here.
	registry := prometheus.NewRegistry()
	registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		collector.New(verkadaClient, collector.Options{
			Timeout:             timeout,
			ViewingStations:     viewingStations,
			AutoDiscoverSensors: autoSensors,
			SensorIDs:           sensorIDs,
			CameraAnalytics:     cameraAnalytics,
			AnalyticsCameraIDs:  analyticsCameraIDs,
			Concurrency:         concurrency,
			CacheTTL:            cacheTTL,
		}),
	)

	var otlpExporter *otlp.Exporter
	if strings.TrimSpace(otlpEndpoint) != "" {
		otlpExporter = otlp.NewExporter(otlp.Config{
			Endpoint:           strings.TrimSpace(otlpEndpoint),
			LogsEndpoint:       strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT")),
			MetricsEndpoint:    strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT")),
			Headers:            otlp.ParseHeaders(os.Getenv("OTEL_EXPORTER_OTLP_HEADERS")),
			ResourceAttributes: otlp.ParseResourceAttributes(os.Getenv("OTEL_RESOURCE_ATTRIBUTES")),
			ServiceName:        strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAME")),
			ServiceVersion:     version,
			Timeout:            timeout,
		})
		log.Printf(
			"OTLP/HTTP export enabled: endpoint=%s metrics_interval=%s",
			otlp.RedactEndpoint(otlpEndpoint),
			otlpMetricsInterval,
		)
	}

	var bgWG sync.WaitGroup

	if enableEvents {
		var sink events.LogSink
		if otlpExporter != nil {
			sink = otlpExporter
		}
		poller := events.NewPoller(registry, verkadaClient, sink, events.Options{
			ProductTypes: eventsProducts,
			Interval:     eventsInterval,
			Timeout:      timeout,
		})
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			poller.Run(ctx)
		}()
	}

	if otlpExporter != nil && otlpMetricsInterval > 0 {
		otlpMetricPushes := prometheus.NewCounter(prometheus.CounterOpts{
			Name: "verkada_otlp_metrics_pushes_total",
			Help: "Number of successful OTLP metrics push batches.",
		})
		otlpMetricErrors := prometheus.NewCounter(prometheus.CounterOpts{
			Name: "verkada_otlp_metrics_push_errors_total",
			Help: "Number of failed OTLP metrics push batches.",
		})
		registry.MustRegister(otlpMetricPushes, otlpMetricErrors)

		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			runOTLPMetricsPusher(ctx, registry, otlpExporter, otlpMetricsInterval, timeout, otlpMetricPushes, otlpMetricErrors)
		}()
	}

	landingPage, err := web.NewLandingPage(web.LandingConfig{
		Name:        "Verkada Exporter",
		Description: "Prometheus & OpenTelemetry exporter for Verkada devices, sensors, analytics, and events",
		Version:     version,
		Links: []web.LandingLinks{
			{Address: "/metrics", Text: "Metrics"},
		},
	})
	if err != nil {
		log.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
	mux.Handle("/", landingPage)

	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	// The exporter toolkit is the standard Prometheus web server. With -web.config.file
	// it adds TLS and basic auth. Without it, it serves plain HTTP.
	webFlags := &web.FlagConfig{
		WebListenAddresses: &[]string{listenAddress},
		WebSystemdSocket:   new(bool),
		WebConfigFile:      &webConfigFilePath,
	}

	serverErr := make(chan error, 1)
	go func() {
		err := web.ListenAndServe(server, webFlags, slog.Default())
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
		close(serverErr)
	}()

	select {
	case err := <-serverErr:
		if err != nil {
			log.Fatalf("metrics server: %v", err)
		}
	case <-ctx.Done():
		log.Printf("Shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			log.Printf("shut down metrics server: %v", err)
		}
		bgWG.Wait()
	}
}

func runOTLPMetricsPusher(
	ctx context.Context,
	gatherer prometheus.Gatherer,
	exporter *otlp.Exporter,
	interval time.Duration,
	timeout time.Duration,
	pushes prometheus.Counter,
	pushErrors prometheus.Counter,
) {
	startTime := time.Now().UTC()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	push := func() {
		// Gather uses the collector's own scrape timeout; give ExportMetrics a fresh
		// deadline afterwards so a slow Verkada scrape does not starve the OTLP POST.
		families, err := gatherer.Gather()
		if err != nil {
			log.Printf("Gather metrics for OTLP push failed: %v", err)
			pushErrors.Inc()
			return
		}

		exportCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		if err := exporter.ExportMetrics(exportCtx, startTime, families); err != nil {
			log.Printf("OTLP metrics push failed: %v", err)
			pushErrors.Inc()
			return
		}
		pushes.Inc()
	}

	push()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			push()
		}
	}
}

// parseCSVList splits "id1, id2,id1" into ["id1", "id2"]. It removes spaces, empty
// entries and repeats.
func parseCSVList(raw string) []string {
	var items []string
	seen := map[string]bool{}

	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" || seen[item] {
			continue
		}
		seen[item] = true
		items = append(items, item)
	}

	return items
}
