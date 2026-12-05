# How it works

## Data flow

`verkada_exporter` supports both **Prometheus pull** (`/metrics`) and opt-in **OpenTelemetry OTLP/HTTP push** (`/v1/logs` and optional `/v1/metrics`):

```
 Prometheus / OTel Collector  <---- GET /metrics (singleflight + short-TTL cache)
                                      |
                                  Exporter -----> POST /v1/logs    (when -otlp.endpoint + -verkada.events are set)
                                      |    \----> POST /v1/metrics (when -otlp.endpoint + -otlp.metrics-interval > 0)
                                      |
                                      | 1. POST /token                     (cached 25m; 401/429 retry)
                                      | 2. GET  /cameras/v1/devices        (paginated)
                                      | 3. GET  /viewing_station/v1/devices (opt-in, concurrent)
                                      | 4. GET  /v2/environment/sensors    (opt-in V2 auto-discovery)
                                      |    + GET /environment/v1/data      (fallback/explicit IDs, bounded pool)
                                      | 5. GET  /cameras/v1/analytics/object_counts (opt-in, bounded pool)
                                      | 6. GET  /v2/events + /access/v1/doors (opt-in background poller)
                                      v
                                 Verkada API
```

## Code layout

| File | What it does |
|---|---|
| `cmd/verkada_exporter/main.go` | Flags, env vars, collector registration, background event poller, optional OTLP metrics pusher, graceful `SIGINT`/`SIGTERM` shutdown. |
| `internal/verkada/client.go` | HTTP client with 25m token cache, no-redirect protection, safe 401 token refresh, and HTTP 429 `Retry-After` backoff. |
| `internal/verkada/cameras.go` | Paginated camera inventory (`GET /cameras/v1/devices`) with resilient timestamp/number decoding. |
| `internal/verkada/viewing_stations.go` | Viewing station inventory (`GET /viewing_station/v1/devices`). |
| `internal/verkada/sensors.go` | V2 sensor auto-discovery (`GET /v2/environment/sensors`) plus V1 sensor readings (`GET /environment/v1/data`). |
| `internal/verkada/analytics.go` | Paginated camera people/vehicle counts (`GET /cameras/v1/analytics/object_counts`). |
| `internal/verkada/events.go` | Unified V2 events (`GET /v2/events`) and Access Control doors (`GET /access/v1/doors`) for site/name enrichment. |
| `internal/collector/collector.go` | Concurrent Prometheus collector with bounded semaphore, singleflight + TTL cache, and per-subsystem health metrics. |
| `internal/events/poller.go` | Background `/v2/events` poller with 5-minute overlap window, 1-hour outage lookback cap, watermark clamping, deduplication, and OTLP log export. |
| `internal/otlp/otlp.go` | Zero-dependency OTLP/HTTP JSON exporter for `/v1/logs` and `/v1/metrics` (Gauges and monotonic Counters; histograms/summaries omitted). |

## Design & security decisions

- **Token reuse & API key isolation.** A Verkada API token is valid for 30 minutes and cached for 25 minutes under a mutex. The long-lived `VERKADA_API_KEY` is sent only to `POST /token`; all other calls use `x-verkada-auth`. On HTTP 401, only the failing token is cleared so concurrent goroutines do not discard a freshly refreshed token.
- **No redirects.** Both the Verkada client and the OTLP client refuse HTTP redirects (`http.ErrUseLastResponse`), so custom headers (`x-api-key`, `Authorization`) can never be forwarded to another host.
- **No IP addresses, map locations, or personal data.** Device IPs, coordinates, and Access Control user/badge identities are never exported. `GET /access/v1/doors` is used strictly to resolve `door_id` to door/site names.
- **Bounded concurrency, singleflight & short-TTL cache.** Sensor readings and camera analytics run concurrently under a semaphore (`-verkada.concurrency`, default 5). Concurrent scrapes coalesce via singleflight, and `-verkada.cache-ttl` (default 15s) prevents HA Prometheus deployments or overlapping scrapes from doubling API calls.
- **Rate-limit math.** Verkada allows 300 requests per minute per organization. Each scrape uses 1 call per 200 cameras, 1 for viewing stations, 1 per 200 V2 sensors (plus 1 per sensor if inline readings are absent), and 1 per camera for `-verkada.camera-analytics`. With `-verkada.events`, the background poller uses 1+ calls per interval plus an inventory refresh every 15 minutes. Keep scrape intervals at 60s+ and size `-verkada.cache-ttl` appropriately if enabling both Prometheus scraping and OTLP metrics push.
- **Explicit OTLP opt-in.** OTLP export activates only when `-otlp.endpoint` is explicitly set (and OTLP metrics push requires `-otlp.metrics-interval > 0`), preventing Kubernetes operators injecting `OTEL_EXPORTER_OTLP_ENDPOINT` from silently doubling Verkada API traffic. Each exporter generates a unique `service.instance.id` and honors `OTEL_RESOURCE_ATTRIBUTES`, `OTEL_EXPORTER_OTLP_HEADERS`, and per-signal endpoint env overrides.
- **Stable labels & per-subsystem health.** `verkada_camera_info` and `verkada_viewing_station_*` keep their existing label sets unchanged for full backward compatibility. `verkada_collector_up{collector}` surfaces subsystem failures individually alongside global `verkada_up`.

## Port

The default port is 10061.
