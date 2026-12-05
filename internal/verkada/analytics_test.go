package verkada

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestGetLatestObjectCountsPaginated(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/token":
			fmt.Fprint(writer, `{"token":"token-1"}`)
		case "/cameras/v1/analytics/object_counts":
			if request.URL.Query().Get("page_token") == "" {
				fmt.Fprint(writer, `{"object_counts":[{"camera_id":"cam-1","timestamp":1737104400,"person_count":2,"vehicle_count":0}],"next_page_token":"p2"}`)
				return
			}
			fmt.Fprint(writer, `{"object_counts":[{"camera_id":"cam-1","timestamp":1737104420,"person_count":5}],"next_page_token":""}`)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()

	counts, err := NewClient(server.URL, "test-api-key", 5*time.Second).GetLatestObjectCounts(context.Background(), "cam-1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !counts.HasData || !counts.HasPersonCount || counts.PersonCount != 5 || counts.HasVehicleCount {
		t.Fatalf("unexpected object counts: %+v", counts)
	}
}
