package delivery

import (
	"bytes"
	"github.com/luxipha/heyGo_backend/shared/geo"
	"math"
	"testing"
	"time"
)

func TestDeliveryValidationAndBoundSecrets(t *testing.T) {
	now := time.Now()
	base := Draft{Pickup: Place{Coordinate: geo.Coordinate{Latitude: 6.4, Longitude: 3.4}, Address: "Pickup"}, Dropoff: Place{Coordinate: geo.Coordinate{Latitude: 6.5, Longitude: 3.5}, Address: "Dropoff"}, SenderName: "Sender", SenderPhone: "08031234567", RecipientName: "Recipient", RecipientPhone: "08039876543", Size: "small", WeightGrams: 1000, Contents: "Books", Service: "express", PaymentMethod: "prepaid", Permitted: true}
	if e := base.Validate(now); e != nil {
		t.Fatal(e)
	}
	for _, mutate := range []func(*Draft){func(d *Draft) { d.Pickup.Latitude = math.NaN() }, func(d *Draft) { d.Permitted = false }, func(d *Draft) { d.WeightGrams = 0 }, func(d *Draft) { d.RecipientPhone = "not a phone" }, func(d *Draft) { d.PaymentMethod = "wallet" }, func(d *Draft) { d.Service = "interstate" }, func(d *Draft) { d.Service = "scheduled"; d.PickupAt = now.Add(-time.Hour) }} {
		d := base
		mutate(&d)
		if e := d.Validate(now); e == nil {
			t.Fatal("invalid draft accepted")
		}
	}
	key := bytes.Repeat([]byte{7}, 32)
	cipher, e := seal(key, "delivery-one", "pickup", "123456")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = open(key, "delivery-two", "pickup", cipher); e == nil {
		t.Fatal("cross-delivery secret accepted")
	}
	if _, e = open(key, "delivery-one", "delivery", cipher); e == nil {
		t.Fatal("cross-phase secret accepted")
	}
	if _, e = seal(nil, "id", "pickup", "123456"); e == nil {
		t.Fatal("missing key accepted")
	}
}

func TestDeliveryRejectsUnusableProviderRoutes(t *testing.T) {
	for _, route := range []*geo.RouteResponse{nil, {}, {Routes: []geo.Route{{Distance: 1000, Duration: 300}}}, {Routes: []geo.Route{{Distance: 1000, Duration: math.NaN(), Geometry: geo.Geometry{Coordinates: [][]float64{{3, 6}, {3.1, 6.1}}}}}}, {Routes: []geo.Route{{Distance: 1000, Duration: 300, Geometry: geo.Geometry{Coordinates: [][]float64{{3, 6}, {200, 6.1}}}}}}} {
		if validRoute(route) {
			t.Fatal("unusable provider route accepted")
		}
	}
}
