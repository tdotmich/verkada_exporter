package verkada

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"time"
)

const analyticsLookback = 10 * time.Minute

// ObjectCountSample is the latest people/vehicle count for one camera from
// GET /cameras/v1/analytics/object_counts.
type ObjectCountSample struct {
	CameraID        string
	Timestamp       float64
	PersonCount     float64
	HasPersonCount  bool
	VehicleCount    float64
	HasVehicleCount bool
	HasData         bool
}

type rawObjectCount struct {
	CameraID     string          `json:"camera_id"`
	Timestamp    json.RawMessage `json:"timestamp"`
	PersonCount  json.RawMessage `json:"person_count"`
	VehicleCount json.RawMessage `json:"vehicle_count"`
}

type objectCountsResponse struct {
	ObjectCounts  []rawObjectCount `json:"object_counts"`
	Cursor        string           `json:"cursor"`
	NextPageToken string           `json:"next_page_token"`
}

// GetLatestObjectCounts returns the newest people and vehicle detection counts
// recorded by a camera in the last 10 minutes, following pagination if needed.
func (client *Client) GetLatestObjectCounts(ctx context.Context, cameraID string) (*ObjectCountSample, error) {
	endTime := time.Now()
	startTime := endTime.Add(-analyticsLookback)

	sample := &ObjectCountSample{CameraID: cameraID}
	pageToken := ""

	for page := 1; page <= maxPages; page++ {
		query := url.Values{}
		query.Set("camera_id", cameraID)
		query.Set("start_time", fmt.Sprint(startTime.Unix()))
		query.Set("end_time", fmt.Sprint(endTime.Unix()))
		if pageToken != "" {
			query.Set("page_token", pageToken)
		}

		requestURL := client.baseURL + "/cameras/v1/analytics/object_counts?" + query.Encode()

		var resp objectCountsResponse
		if err := client.getJSON(ctx, requestURL, &resp); err != nil {
			return nil, fmt.Errorf("get camera %s object counts: %w", cameraID, err)
		}

		for _, row := range resp.ObjectCounts {
			ts, ok := parseTimestamp(row.Timestamp)
			if !ok || ts < sample.Timestamp {
				continue
			}

			people, hasPeople := parseNumber(row.PersonCount)
			vehicles, hasVehicles := parseNumber(row.VehicleCount)
			if !hasPeople && !hasVehicles {
				continue
			}

			sample.Timestamp = ts
			sample.PersonCount = people
			sample.HasPersonCount = hasPeople
			sample.VehicleCount = vehicles
			sample.HasVehicleCount = hasVehicles
			sample.HasData = true
		}

		next := resp.NextPageToken
		if next == "" {
			next = resp.Cursor
		}
		if next == "" {
			return sample, nil
		}
		pageToken = next
	}

	return nil, fmt.Errorf("get camera %s object counts: more than %d pages", cameraID, maxPages)
}
