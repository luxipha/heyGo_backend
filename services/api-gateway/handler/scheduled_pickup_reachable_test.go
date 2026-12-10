package handler

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/luxipha/heyGo_backend/shared/geo"
)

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
