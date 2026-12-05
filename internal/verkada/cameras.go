package verkada

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// Camera is one camera from GET /cameras/v1/devices.
type Camera struct {
	CameraID              string          `json:"camera_id"`
	Name                  string          `json:"name"`
	Site                  string          `json:"site"`
	SiteID                string          `json:"site_id"`
	Model                 string          `json:"model"`
	Serial                string          `json:"serial"`
	Status                string          `json:"status"`
	Firmware              string          `json:"firmware"`
	LastOnlineRaw         json.RawMessage `json:"last_online"`
	DeviceRetentionRaw    json.RawMessage `json:"device_retention"`
	CloudRetentionRaw     json.RawMessage `json:"cloud_retention"`
	PeopleHistoryEnabled  bool            `json:"people_history_enabled"`
	VehicleHistoryEnabled bool            `json:"vehicle_history_enabled"`
}

// IsOnline is true when Verkada shows the camera as "Live".
func (camera Camera) IsOnline() bool {
	return strings.EqualFold(camera.Status, "Live")
}

// LastOnline returns the Unix time in seconds when the camera was last online.
func (camera Camera) LastOnline() (float64, bool) {
	return parseTimestamp(camera.LastOnlineRaw)
}

// DeviceRetentionDays returns the local device retention in days, if numeric.
func (camera Camera) DeviceRetentionDays() (float64, bool) {
	return parseNumber(camera.DeviceRetentionRaw)
}

// CloudRetentionDays returns the cloud retention in days, if configured and numeric.
func (camera Camera) CloudRetentionDays() (float64, bool) {
	return parseNumber(camera.CloudRetentionRaw)
}

type devicesResponse struct {
	Cameras       []Camera `json:"cameras"`
	NextPageToken string   `json:"next_page_token"`
}

// ListCameras returns all the cameras in the organization. It reads each page
// until Verkada returns no next page token.
func (client *Client) ListCameras(ctx context.Context) ([]Camera, error) {
	var allCameras []Camera

	pageToken := ""

	for page := 1; page <= maxCameraPages; page++ {
		query := url.Values{}
		query.Set("page_size", fmt.Sprint(camerasPerPage))

		if pageToken != "" {
			query.Set("page_token", pageToken)
		}

		requestURL := client.baseURL + "/cameras/v1/devices?" + query.Encode()

		var devices devicesResponse

		err := client.getJSON(ctx, requestURL, &devices)
		if err != nil {
			return nil, fmt.Errorf("list cameras: %w", err)
		}

		allCameras = append(allCameras, devices.Cameras...)

		if devices.NextPageToken == "" {
			return allCameras, nil
		}

		pageToken = devices.NextPageToken
	}

	return nil, fmt.Errorf("list cameras: more than %d pages", maxCameraPages)
}
