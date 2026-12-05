package verkada

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Event represents one unified Verkada event from GET /v2/events.
type Event struct {
	EventID     string
	DeviceID    string
	DeviceName  string
	Site        string
	ProductType string
	EventType   string
	Timestamp   time.Time
}

// EventsQuery filters GET /v2/events.
type EventsQuery struct {
	ProductTypes []string
	StartTime    time.Time
	EndTime      time.Time
}

type rawEvent struct {
	EventID     string          `json:"event_id"`
	ID          string          `json:"id"`
	DeviceID    string          `json:"device_id"`
	DeviceName  string          `json:"device_name"`
	Site        string          `json:"site"`
	SiteName    string          `json:"site_name"`
	ProductType string          `json:"product_type"`
	EventType   string          `json:"event_type"`
	CreatedAt   json.RawMessage `json:"created_at"`
	Timestamp   json.RawMessage `json:"timestamp"`
}

type eventsResponse struct {
	Items         []rawEvent `json:"items"`
	Events        []rawEvent `json:"events"`
	Cursor        string     `json:"cursor"`
	NextPageToken string     `json:"next_page_token"`
}

// ListEvents retrieves unified events across cameras, access control, and environmental sensors
// using GET /v2/events with cursor pagination.
func (client *Client) ListEvents(ctx context.Context, opts EventsQuery) ([]Event, error) {
	var allEvents []Event
	cursor := ""

	for page := 1; page <= maxPages; page++ {
		query := url.Values{}
		query.Set("limit", fmt.Sprint(itemsPerPage))

		if len(opts.ProductTypes) > 0 {
			query.Set("product_types", strings.Join(opts.ProductTypes, ","))
		}
		if !opts.StartTime.IsZero() {
			query.Set("start_time", opts.StartTime.UTC().Format(time.RFC3339))
		}
		if !opts.EndTime.IsZero() {
			query.Set("end_time", opts.EndTime.UTC().Format(time.RFC3339))
		}
		if cursor != "" {
			query.Set("cursor", cursor)
		}

		requestURL := client.baseURL + "/v2/events?" + query.Encode()

		var resp eventsResponse
		if err := client.getJSON(ctx, requestURL, &resp); err != nil {
			return nil, fmt.Errorf("list events: %w", err)
		}

		rawItems := resp.Items
		if len(rawItems) == 0 {
			rawItems = resp.Events
		}

		for _, raw := range rawItems {
			allEvents = append(allEvents, normalizeEvent(raw))
		}

		next := resp.Cursor
		if next == "" {
			next = resp.NextPageToken
		}
		if next == "" {
			return allEvents, nil
		}
		cursor = next
	}

	return nil, fmt.Errorf("list events: more than %d pages", maxPages)
}

func normalizeEvent(raw rawEvent) Event {
	eventID := raw.EventID
	if eventID == "" {
		eventID = raw.ID
	}

	site := raw.Site
	if site == "" {
		site = raw.SiteName
	}

	var ts time.Time
	for _, candidate := range []json.RawMessage{raw.CreatedAt, raw.Timestamp} {
		if secs, ok := parseTimestamp(candidate); ok {
			secInt := int64(secs)
			nsec := int64((secs - float64(secInt)) * float64(time.Second))
			ts = time.Unix(secInt, nsec).UTC()
			break
		}
	}

	return Event{
		EventID:     eventID,
		DeviceID:    raw.DeviceID,
		DeviceName:  raw.DeviceName,
		Site:        site,
		ProductType: raw.ProductType,
		EventType:   raw.EventType,
		Timestamp:   ts,
	}
}

// Door holds static Access Control door metadata from GET /access/v1/doors,
// used to enrich Access Control events with human-readable door and site names.
type Door struct {
	DoorID string `json:"door_id"`
	Name   string `json:"name"`
	Site   struct {
		SiteID string `json:"site_id"`
		Name   string `json:"name"`
	} `json:"site"`
}

type doorsResponse struct {
	Doors         []Door `json:"doors"`
	PageToken     string `json:"page_token"`
	NextPageToken string `json:"next_page_token"`
}

// ListDoors returns Access Control doors to enrich door_id -> name/site on /v2/events.
func (client *Client) ListDoors(ctx context.Context) ([]Door, error) {
	var allDoors []Door
	pageToken := ""

	for page := 1; page <= maxPages; page++ {
		query := url.Values{}
		query.Set("page_size", fmt.Sprint(itemsPerPage))
		if pageToken != "" {
			query.Set("page_token", pageToken)
		}

		requestURL := client.baseURL + "/access/v1/doors?" + query.Encode()

		var resp doorsResponse
		if err := client.getJSON(ctx, requestURL, &resp); err != nil {
			return nil, fmt.Errorf("list doors: %w", err)
		}

		allDoors = append(allDoors, resp.Doors...)

		next := resp.NextPageToken
		if next == "" {
			next = resp.PageToken
		}
		if next == "" {
			return allDoors, nil
		}
		pageToken = next
	}

	return nil, fmt.Errorf("list doors: more than %d pages", maxPages)
}
