package handler

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/luxipha/heyGo_backend/shared/geo"
)

func TestScheduledReadinessAcceptsValidatedZeroRoadRoute(t *testing.T) {
	payload := `{"code":"Ok","routes":[{"distance":0,"duration":0,"geometry":{"coordinates":[[3.351816,6.601958],[3.351816,6.601958]]}}],"waypoints":[{"location":[3.351816,6.601958]},{"location":[3.351816,6.601958]}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(payload)) }))
	defer server.Close()
	router := &geo.OSRM{Endpoint: server.URL, Client: server.Client()}
	point := geo.Coordinate{Latitude: 6.6018, Longitude: 3.3515}
	now := time.Now()
	route, err := scheduledReadinessRoute(context.Background(), router, point, point)
	if !scheduledPickupReachable(route, err, now, now.Add(time.Hour)) {
		t.Fatalf("driver already at pickup was rejected: %v", err)
	}
	// A routing failure still blocks check-in; proximity does not invent a route.
	payload = `{"code":"NoRoute","routes":[]}`
	route, err = scheduledReadinessRoute(context.Background(), router, point, point)
	if scheduledPickupReachable(route, err, now, now.Add(time.Hour)) {
		t.Fatal("provider failure was treated as a reachable pickup")
	}
}

func TestScheduledPickupReachable(t *testing.T) {
	now := time.Date(2026, 12, 9, 13, 0, 0, 0, time.UTC)
	pickup := now.Add(11 * time.Minute)
	route := func(seconds float64) *geo.RouteResponse {
		return &geo.RouteResponse{Routes: []geo.Route{{Duration: seconds}}}
	}
	for _, c := range []struct {
		name  string
		route *geo.RouteResponse
		err   error
		want  bool
	}{
		{"already at the pickup (zero-length route)", route(0), nil, true},
		{"two minutes away", route(120), nil, true},
		{"exactly 5 minutes spare", route(6 * 60), nil, true},
		{"less than 5 minutes spare", route(6*60 + 1), nil, false},
		{"routing failed", nil, errors.New("timeout"), false},
		{"no route", &geo.RouteResponse{}, nil, false},
		{"negative estimate", route(-1), nil, false},
		{"non-finite estimate", route(math.NaN()), nil, false},
	} {
		if got := scheduledPickupReachable(c.route, c.err, now, pickup); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
