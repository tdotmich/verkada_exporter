# Verkada Exporter

[![CI](https://github.com/tdotmich/verkada_exporter/actions/workflows/ci.yml/badge.svg)](https://github.com/tdotmich/verkada_exporter/actions/workflows/ci.yml)

A Prometheus & native OpenTelemetry (OTLP/HTTP) exporter for [Verkada](https://www.verkada.com).
It exports metrics on `/metrics` and can also push **OTLP Metrics and Event Logs** directly to
an OpenTelemetry Collector or OTLP backend:

- **Cameras:** online/offline, status, last online time, device & cloud retention, firmware, people/vehicle history flags.
- **Camera Analytics** *(opt-in, experimental)*: latest detected people and vehicle counts (`GET /cameras/v1/analytics/object_counts`).
- **Environmental Sensors** (SV11, SV21, SV23, SV25): explicit `-verkada.sensor-ids` (V1) plus auto-discovery *(opt-in, experimental)* via Verkada V2 (`GET /v2/environment/sensors`) with online status, info, and sensor readings.
- **Viewing Stations** (opt-in): online/offline, last seen time, app version.
- **Unified V2 Events** *(opt-in, experimental, `GET /v2/events`)*: **Access Control** (`door_offline`, `door_forced_open`, `door_held_open`, `door_tamper`, `door_tailgating`, `door_granted`/`door_rejected`), **Camera**, and **Sensor** event counters—plus structured **OTLP Logs** (`/v1/logs`) when an OTLP endpoint is configured.

> **Note:** The opt-in V2 sensor discovery (`-verkada.sensors`), unified events (`-verkada.events`), and camera object counts (`-verkada.camera-analytics`) are implemented from Verkada API documentation and fake-server tests, and have not yet been smoke-tested against a live Verkada organization.

Verkada does not supply a Prometheus or OpenTelemetry exporter. This project fills that gap.

> This is a community project. It is not made, supported or endorsed by Verkada.

## How it works

- **Metrics (`/metrics` and optional OTLP push):** Subsystems run concurrently using a bounded worker pool (`-verkada.concurrency`), singleflight deduplication, and an optional short-TTL scrape cache (`-verkada.cache-ttl`) to protect against HA Prometheus scrape doubling and Verkada's 300 req/min rate limit.
- **Unified Events (`-verkada.events`):** A background poller queries `GET /v2/events` with watermark + deduplication, enriches `device_id` to device/site names (including Access Control doors via `GET /access/v1/doors`), increments `verkada_events_total`, and forwards structured OTLP logs when `-otlp.endpoint` / `OTEL_EXPORTER_OTLP_ENDPOINT` is set.
- **Authentication:** Swaps your API key at `POST /token` for a 30-minute token (cached 25 minutes), retries on 401 and HTTP 429 (`Retry-After`), and never sends the API key to other endpoints or across redirects.

More detail: [docs/how-it-works.md](docs/how-it-works.md).

## What you need

1. A Verkada organization and a Command user who can create API keys.
2. A **read-only** API key scoped to **Cameras**, plus the scopes for any optional collectors you enable (Viewing Stations, Environmental Sensors, Access Control / Events).
3. Your region's API URL:

   | Region | `-verkada.api-url` |
   |---|---|
   | US (default) | `https://api.verkada.com` |
   | EU | `https://api.eu.verkada.com` |
   | Australia | `https://api.au.verkada.com` |

## Install

**Binary.** Download a release for Linux, macOS or Windows from the
[releases page](https://github.com/tdotmich/verkada_exporter/releases).

**Docker.**

```bash
docker run -d -p 10061:10061 -e VERKADA_API_KEY ghcr.io/tdotmich/verkada_exporter:latest
```

**From source** (Go 1.27.3 or later).

```bash
go install github.com/tdotmich/verkada_exporter/cmd/verkada_exporter@latest
```

## Run

Set the API key as an environment variable (never pass it on the command line):

```bash
export VERKADA_API_KEY=...
```

**Prometheus pull mode (cameras + V2 sensors + viewing stations + events):**

```bash
verkada_exporter \
  -verkada.api-url https://api.verkada.com \
  -verkada.viewing-stations \
  -verkada.sensors \
  -verkada.camera-analytics \
  -verkada.events
```

**Native OpenTelemetry OTLP push mode (Metrics + Event Logs directly to OTel Collector):**

```bash
# Optional auth headers & resource attributes:
# export OTEL_EXPORTER_OTLP_HEADERS="Authorization=Bearer%20..."
# export OTEL_RESOURCE_ATTRIBUTES="deployment.environment=production"

verkada_exporter \
  -verkada.sensors \
  -verkada.viewing-stations \
  -verkada.events \
  -otlp.endpoint http://localhost:4318 \
  -otlp.metrics-interval 60s
```

| Flag | Default | Description |
|---|---|---|
| `-verkada.api-url` | `https://api.verkada.com` | Verkada API URL for your region. |
| `-verkada.timeout` | `20s` | Time limit for Verkada API calls in one scrape or event poll. |
| `-verkada.concurrency` | `5` | Maximum concurrent Verkada API requests per scrape. |
| `-verkada.cache-ttl` | `15s` | Scrape snapshot cache duration (`0` disables caching). |
| `-verkada.viewing-stations` | off | Also export viewing station status. |
| `-verkada.sensors` | off | Auto-discover environmental sensors via Verkada V2 (`GET /v2/environment/sensors`). |
| `-verkada.sensor-ids` | (none) | Comma-separated sensor IDs (for V1-only API keys or explicit subsets). |
| `-verkada.camera-analytics` | off | Export camera people/vehicle object counts. |
| `-verkada.analytics-camera-ids` | (none) | Optional comma-separated camera IDs for analytics (defaults to live cameras with people/vehicle history enabled). |
| `-verkada.events` | off | Poll unified Verkada V2 events (`GET /v2/events`) for Access Control, Camera, and Sensor event counters & OTLP logs. |
| `-verkada.events-products` | `camera,access_control,sensor` | Comma-separated `product_types` for `/v2/events`. |
| `-verkada.events-interval` | `60s` | Poll interval for `/v2/events`. |
| `-otlp.endpoint` | (none) | Explicit opt-in OTLP/HTTP base endpoint (for example `http://localhost:4318`) for `/v1/logs` and optional `/v1/metrics`. |
| `-otlp.metrics-interval` | `0` | Optional push interval for OTLP `/v1/metrics` (Gauges & Counters; `0` keeps `/metrics` pull and logs-only OTLP). |
| `-web.listen-address` | `:10061` | Address for `/metrics`. |
| `-web.config.file` | (none) | Turns on TLS and basic auth. See [examples/web-config.yml](examples/web-config.yml). |
| `-version` | | Prints the version. |

## Metrics

**Exporter & Subsystem Health:**

| Metric | Type | Description |
|---|---|---|
| `verkada_up` | gauge | 1 when all enabled collectors in the last scrape worked, 0 when one or more failed. |
| `verkada_scrape_duration_seconds` | gauge | Total scrape duration. |
| `verkada_collector_up{collector}` | gauge | Per-subsystem health (`cameras`, `viewing_stations`, `sensors`, `analytics`). |
| `verkada_collector_duration_seconds{collector}` | gauge | Per-subsystem duration. |

**Cameras** (labels: `camera_id`, `name`, `site`):

| Metric | Type | Description |
|---|---|---|
| `verkada_camera_online` | gauge | 1 when status is `Live`, 0 otherwise. |
| `verkada_camera_last_online_timestamp_seconds` | gauge | Unix time when last online. |
| `verkada_camera_device_retention_days` | gauge | Local retention in days. |
| `verkada_camera_cloud_retention_days` | gauge | Cloud retention in days (omitted if no cloud backup). |
| `verkada_camera_people_history_enabled` | gauge | 1 when people history is enabled. |
| `verkada_camera_vehicle_history_enabled` | gauge | 1 when vehicle history is enabled. |
| `verkada_camera_info` | gauge | Always 1. Extra labels: `model`, `serial`, `firmware`. |
| `verkada_camera_detected_people` | gauge | Newest detected people count (with `-verkada.camera-analytics`). |
| `verkada_camera_detected_vehicles` | gauge | Newest detected vehicle count (with `-verkada.camera-analytics`). |
| `verkada_camera_analytics_last_timestamp_seconds` | gauge | Unix time of newest analytics sample. |

**Viewing Stations** (`-verkada.viewing-stations`; labels: `device_id`, `name`, `site_id`):

| Metric | Type | Description |
|---|---|---|
| `verkada_viewing_station_online` | gauge | 1 when status is `online`, 0 otherwise. |
| `verkada_viewing_station_last_seen_timestamp_seconds` | gauge | Unix time when last seen. |
| `verkada_viewing_station_info` | gauge | Always 1. Extra labels: `serial`, `app_version`. |

**Environmental Sensors** (`-verkada.sensors` or `-verkada.sensor-ids`; labels: `sensor_id`, `name`, `site`):

| Metric | Type | Description |
|---|---|---|
| `verkada_sensor_info` | gauge | Always 1. Extra labels: `model`, `serial` (from V2 auto-discovery). |
| `verkada_sensor_online` | gauge | 1 when V2 API reports online, 0 when offline. |
| `verkada_sensor_reading{..., reading}` | gauge | Newest sensor reading (`temperature`, `humidity`, `carbon_dioxide`, `pm_2_5`, `vape_index`, etc.). |
| `verkada_sensor_reporting` | gauge | 1 when sensor reported a reading in the last 10 minutes. |
| `verkada_sensor_last_reading_timestamp_seconds` | gauge | Unix time of newest reading. |

**Unified Events & OTLP** (`-verkada.events` / `-otlp.endpoint`):

| Metric | Type | Description |
|---|---|---|
| `verkada_events_total{product, event_type, site}` | counter | Unified Verkada V2 events observed (Access Control, Camera, Sensor). |
| `verkada_events_poll_up` | gauge | 1 when the last `/v2/events` poll succeeded. |
| `verkada_events_last_poll_timestamp_seconds` | gauge | Unix time of the last successful event poll. |
| `verkada_otlp_exported_logs_total` | counter | Event log records pushed via OTLP `/v1/logs`. |
| `verkada_otlp_log_export_errors_total` | counter | Failed OTLP log export batches. |
| `verkada_otlp_metrics_pushes_total` | counter | Successful OTLP `/v1/metrics` push batches. |
| `verkada_otlp_metrics_push_errors_total` | counter | Failed OTLP metrics push batches. |

## Use with OpenTelemetry & Prometheus

- [examples/otel-collector.yaml](examples/otel-collector.yaml) — receive native OTLP metrics + logs (or scrape `/metrics`)
- [examples/prometheus.yml](examples/prometheus.yml)
- [examples/alerts.yml](examples/alerts.yml)
- [examples/docker-compose.yml](examples/docker-compose.yml)

## Security

- `VERKADA_API_KEY` comes only from an environment variable, is sent only to `POST /token`, and is never logged.
- Both the Verkada client and OTLP client refuse HTTP redirects so credentials/headers cannot leak across hosts.
- Device IP addresses, map locations, and personal event details (badge/user identities) are never exported.
- Use `-web.config.file` for TLS and basic auth on `/metrics`, or keep port `10061` on a private network.
- The Docker image is distroless and runs as a non-root user.

To report a vulnerability, see [SECURITY.md](SECURITY.md).

## Development

```bash
go test -race ./...
```

The tests use fake Verkada and OTLP servers. They do not need a Verkada account.

## License

[MIT](LICENSE)
