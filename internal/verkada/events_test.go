package verkada

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestListEventsAndDoors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/token":
			fmt.Fprint(writer, `{"token":"token-1"}`)
		case "/v2/events":
			if request.URL.Query().Get("cursor") == "" {
				fmt.Fprint(writer, `{"items":[{"event_id":"ev-1","device_id":"door-1","product_type":"access_control","event_type":"door_forced_open","created_at":1737104400}],"cursor":"p2"}`)
				return
			}
			fmt.Fprint(writer, `{"items":[{"event_id":"ev-2","device_id":"cam-1","product_type":"camera","event_type":"tamper","created_at":"2026-01-17T10:00:00Z"}],"cursor":null}`)
		case "/access/v1/doors":
			fmt.Fprint(writer, `{"doors":[{"door_id":"door-1","name":"Main Door","site":{"site_id":"site-1","name":"HQ"}}]}`)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()

	client := NewClient(server.URL, "test-api-key", 5*time.Second)

	evts, err := client.ListEvents(context.Background(), EventsQuery{ProductTypes: []string{"camera", "access_control"}})
	if err != nil || len(evts) != 2 {
		t.Fatalf("expected 2 events, got %d (err=%v)", len(evts), err)
	}
	if evts[0].EventID != "ev-1" || evts[1].EventType != "tamper" || evts[1].Timestamp.IsZero() {
		t.Errorf("unexpected events: %+v", evts)
	}

	doors, err := client.ListDoors(context.Background())
	if err != nil || len(doors) != 1 || doors[0].Site.Name != "HQ" {
		t.Fatalf("unexpected doors: %+v (err=%v)", doors, err)
	}
}
