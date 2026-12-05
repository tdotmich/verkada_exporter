package verkada

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"time"
)

// SensorReadingNames are the readings Verkada documents for its environmental sensors
// (SV11, SV21, SV23, SV25). A sensor only sends the readings its model supports.
// We only export names from this list, so the number of series stays fixed.
var SensorReadingNames = []string{
	"temperature",
	"humidity",
	"heat_index",
	"carbon_dioxide",
	"carbon_monoxide",
	"formaldehyde",
	"pm_1_0_0",
	"pm_2_5",
	"pm_4_0",
	"tvoc",
	"tvoc_index",
	"usa_air_quality_index",
	"vape_index",
	"noise_level",
	"barometric_pressure",
	"ambient_light",
	"motion",
	"tamper",
}

// sensorLookback is how far back we ask for readings. We only keep the newest one,
// but a short window makes sure there is at least one reading in the response.
const sensorLookback = 10 * time.Minute

// Sensor represents one environmental sensor returned by GET /v2/environment/sensors.
type Sensor struct {
	DeviceID string
	Name     string
	Site     string
	Model    string
	Serial   string
	Online   bool
	HasState bool
	Readings map[string]float64
}

// SensorReading is the newest reading of one environmental sensor.
type SensorReading struct {
	SensorID string
	Name     string
	Site     string
	Time     float64
	Values   map[string]float64
}

type rawSensor struct {
	DeviceID        string                     `json:"device_id"`
	Name            string                     `json:"name"`
	Site            string                     `json:"site"`
	SiteName        string                     `json:"site_name"`
	Model           string                     `json:"model"`
	Serial          string                     `json:"serial"`
	SerialNumber    string                     `json:"serial_number"`
	Online          json.RawMessage            `json:"online"`
	OnlineStatus    json.RawMessage            `json:"online_status"`
	Status          json.RawMessage            `json:"status"`
	Readings        map[string]json.RawMessage `json:"readings"`
	CurrentReadings map[string]json.RawMessage `json:"current_readings"`
}

type listSensorsResponse struct {
	Items         []rawSensor `json:"items"`
	Data          []rawSensor `json:"data"`
	Cursor        string      `json:"cursor"`
	NextPageToken string      `json:"next_page_token"`
}

// ListSensors auto-discovers all environmental sensors in the organization using the
// Verkada V2 API (GET /v2/environment/sensors).
func (client *Client) ListSensors(ctx context.Context) ([]Sensor, error) {
	var allSensors []Sensor
	cursor := ""

	for page := 1; page <= maxPages; page++ {
		query := url.Values{}
		query.Set("limit", fmt.Sprint(itemsPerPage))
		if cursor != "" {
			query.Set("cursor", cursor)
		}

		requestURL := client.baseURL + "/v2/environment/sensors?" + query.Encode()

		var resp listSensorsResponse
		if err := client.getJSON(ctx, requestURL, &resp); err != nil {
			return nil, fmt.Errorf("list sensors: %w", err)
		}

		rawItems := resp.Items
		if len(rawItems) == 0 {
			rawItems = resp.Data
		}

		for _, raw := range rawItems {
			allSensors = append(allSensors, normalizeSensor(raw))
		}

		next := resp.Cursor
		if next == "" {
			next = resp.NextPageToken
		}
		if next == "" {
			return allSensors, nil
		}
		cursor = next
	}

	return nil, fmt.Errorf("list sensors: more than %d pages", maxPages)
}

func normalizeSensor(raw rawSensor) Sensor {
	site := raw.Site
	if site == "" {
		site = raw.SiteName
	}

	serial := raw.SerialNumber
	if serial == "" {
		serial = raw.Serial
	}

	var online bool
	var hasState bool
	for _, candidate := range []json.RawMessage{raw.Online, raw.OnlineStatus, raw.Status} {
		if val, ok := parseOnlineStatus(candidate); ok {
			online = val
			hasState = true
			break
		}
	}

	rawReadings := raw.Readings
	if len(rawReadings) == 0 {
		rawReadings = raw.CurrentReadings
	}

	var values map[string]float64
	if len(rawReadings) > 0 {
		values = make(map[string]float64, len(rawReadings))
		for _, readingName := range SensorReadingNames {
			if v, ok := parseNumber(rawReadings[readingName]); ok {
				values[readingName] = v
			}
		}
	}

	return Sensor{
		DeviceID: raw.DeviceID,
		Name:     raw.Name,
		Site:     site,
		Model:    raw.Model,
		Serial:   serial,
		Online:   online,
		HasState: hasState,
		Readings: values,
	}
}

type sensorDataResponse struct {
	DeviceID       string                       `json:"device_id"`
	DeviceName     string                       `json:"device_name"`
	DeviceSiteName string                       `json:"device_site_name"`
	Data           []map[string]json.RawMessage `json:"data"`
}

// GetLatestSensorReading asks for the readings of the last 10 minutes, one row per
// minute, and returns the newest row.
func (client *Client) GetLatestSensorReading(ctx context.Context, sensorID string) (*SensorReading, error) {
	endTime := time.Now()
	startTime := endTime.Add(-sensorLookback)

	query := url.Values{}
	query.Set("device_id", sensorID)
	query.Set("start_time", fmt.Sprint(startTime.Unix()))
	query.Set("end_time", fmt.Sprint(endTime.Unix()))
	query.Set("interval", "1m")
	query.Set("page_size", "200")

	requestURL := client.baseURL + "/environment/v1/data?" + query.Encode()

	var sensorData sensorDataResponse

	err := client.getJSON(ctx, requestURL, &sensorData)
	if err != nil {
		return nil, fmt.Errorf("get sensor %s data: %w", sensorID, err)
	}

	reading := &SensorReading{
		SensorID: sensorID,
		Name:     sensorData.DeviceName,
		Site:     sensorData.DeviceSiteName,
		Values:   map[string]float64{},
	}

	// The docs do not say how the rows are sorted, so we look for the newest time.
	var newestRow map[string]json.RawMessage

	for _, row := range sensorData.Data {
		rowTime, ok := parseTimestamp(row["time"])
		if ok && rowTime > reading.Time {
			reading.Time = rowTime
			newestRow = row
		}
	}

	// No rows means the sensor sent nothing in the last 10 minutes.
	if newestRow == nil {
		return reading, nil
	}

	for _, readingName := range SensorReadingNames {
		value, ok := parseNumber(newestRow[readingName])
		if ok {
			reading.Values[readingName] = value
		}
	}

	return reading, nil
}
