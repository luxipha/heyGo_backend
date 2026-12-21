package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestNormalizeInterstatePhone(t *testing.T) {
	for in, want := range map[string]string{
		"08031234567":       "+2348031234567",
		"0803 123 4567":     "+2348031234567",
		"+234 803-123-4567": "+2348031234567",
		"2347011112222":     "+2347011112222",
		"09012345678":       "+2349012345678",
	} {
		if got, ok := normalizeInterstatePhone(in); !ok || got != want {
			t.Errorf("normalizeInterstatePhone(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "12345", "08231234567", "0803123456", "+1 202 555 0101"} {
		if got, ok := normalizeInterstatePhone(in); ok {
			t.Errorf("normalizeInterstatePhone(%q) accepted as %q", in, got)
		}
	}
	if got := maskInterstatePhone("+2348031234567"); got != "0803 *** 4567" {
		t.Fatalf("mask = %q", got)
	}
}

func TestInterstateShareCodes(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		code, err := newInterstateShareCode("Tunde")
		if err != nil {
			t.Fatal(err)
		}
		if len(code) != 6 || !strings.HasPrefix(code, "TUN") || !isInterstateShareCode(code) {
			t.Fatalf("bad code %q", code)
		}
		seen[code] = true
	}
	if len(seen) < 150 {
		t.Fatalf("codes repeat too often: %d distinct of 200", len(seen))
	}
	if code, _ := newInterstateShareCode(""); len(code) != 6 {
		t.Fatalf("nameless code %q", code)
	}
	// Delivery tracking codes keep their route.
	for _, tracking := range []string{"ABCDEFGHJKMNPQR", "abcDEF123_-x"} {
		if isInterstateShareCode(tracking) {
			t.Fatalf("%q taken for an interstate code", tracking)
		}
	}
}

func TestInterstateRidersWaitingIsSteadyForADay(t *testing.T) {
	morning := time.Date(2026, 12, 17, 7, 0, 0, 0, lagosTime)
	evening := time.Date(2026, 12, 17, 22, 59, 0, 0, lagosTime)
	differs := false
	for _, w := range interstateDemandWindows {
		for _, r := range w.Routes {
			n := interstateRidersWaiting(r.From, r.To, morning)
			if n < 12 || n > 64 {
				t.Fatalf("%s → %s: %d out of range", r.From, r.To, n)
			}
			if interstateRidersWaiting(r.From, r.To, evening) != n {
				t.Fatalf("%s → %s changed within the day", r.From, r.To)
			}
			differs = differs || interstateRidersWaiting(r.From, r.To, morning.AddDate(0, 0, 1)) != n
		}
	}
	if !differs {
		t.Fatal("counts never change from one day to the next")
	}
}

func TestInterstateRoutesAndFormatting(t *testing.T) {
	if city, ok := interstateCity(" enugu "); !ok || city != "Enugu" {
		t.Fatalf("city = %q %v", city, ok)
	}
	if _, ok := interstateCity("Kano"); !ok {
		t.Fatal("custom Nigerian city syntax rejected")
	}
	if !interstateRouteAllowed("Lagos", "Enugu") || !interstateRouteAllowed("Benin", "Lagos") || interstateRouteAllowed("Enugu", "Benin") || interstateRouteAllowed("Lagos", "Lagos") {
		t.Fatal("route rules")
	}
	at := time.Date(2026, 12, 23, 5, 0, 0, 0, time.UTC) // 6:00 AM in Lagos
	if got := formatInterstateDeparture(at); got != "Wed 23 Dec, 6:00 AM" {
		t.Fatalf("departure = %q", got)
	}
	if formatNairaGrouped(25000) != "₦25,000" || formatNairaGrouped(1000000) != "₦1,000,000" || formatNairaGrouped(900) != "₦900" {
		t.Fatal("naira format")
	}
	if !validInterstatePrice(25000) || validInterstatePrice(25250) || validInterstatePrice(500) {
		t.Fatal("price rules")
	}
}

func TestInterstateDemandEndpoint(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	a := &interstateAPI{now: func() time.Time { return time.Date(2026, 12, 17, 9, 0, 0, 0, lagosTime) }}
	r.GET("/demand", a.demand)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/demand", nil))
	var body struct {
		Data struct {
			Windows []struct {
				Label  string
				Routes []struct {
					Route         string
					RidersWaiting int
					SeatNaira     int
				}
			}
		}
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Data.Windows) != 3 {
		t.Fatalf("demand %d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), "sample") || strings.Contains(w.Body.String(), "estimate") {
		t.Fatal("demand carries a label")
	}
	for _, win := range body.Data.Windows {
		for i := 1; i < len(win.Routes); i++ {
			if win.Routes[i].RidersWaiting > win.Routes[i-1].RidersWaiting {
				t.Fatalf("%s not ranked", win.Label)
			}
		}
	}
}

type fakeInterstateShares struct {
	share *interstateShare
	err   error
}

func (f fakeInterstateShares) FindShare(context.Context, string) (*interstateShare, error) {
	return f.share, f.err
}

func TestInterstateSharePageOnTrackingRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	get := func(shares interstateShareFinder, path string) *httptest.ResponseRecorder {
		r := gin.New()
		registerDeliveryTrackingWeb(r, fakeDeliveryTracker{}, shares)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w
	}
	open := &interstateShare{Status: "open", Route: "Lagos → Enugu", Departure: "Wed 23 Dec, 6:00 AM", Driver: "Tunde", Vehicle: "Toyota Sienna",
		FromPoint: "Ojota park gate", FromCity: "Lagos", FromArea: "Ikorodu Road, Kosofe, Lagos 101233, Nigeria", ToPoint: "Holy Ghost junction, Enugu", ToCity: "Enugu", PriceNaira: 25000, SeatsLeft: 2, TakingBookings: true}
	w := get(fakeInterstateShares{share: open}, "/t/TUN23A")
	for _, want := range []string{"Lagos → Enugu", "Wed 23 Dec, 6:00 AM", "Toyota Sienna", "₦25,000", "2 seats left", "Get heyGo to request", "Number of seats", "Your trip:", "referrer=interstate%3DTUN23A%26seats%3D1"} {
		if w.Code != 200 || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("share page missing %q (%d)", want, w.Code)
		}
	}
	if !strings.Contains(w.Body.String(), "<b>Meet</b> Ojota park gate, Lagos</p>") || !strings.Contains(w.Body.String(), "<b>Drop</b> Holy Ghost junction, Enugu</p>") {
		t.Fatal("meeting points are not compact or duplicate their city")
	}
	if strings.Contains(w.Body.String(), "+234") || strings.Contains(w.Body.String(), "tel:") {
		t.Fatal("share page shows a phone number")
	}
	w = get(fakeInterstateShares{share: open}, "/t/TUN23A?seats=99")
	if !strings.Contains(w.Body.String(), `data-selected="2"`) {
		t.Fatal("seat quantity not clamped")
	}
	for _, asset := range []string{"style.css", "page.js", "figtree.woff2", "outfit.woff2"} {
		if assetResponse := get(fakeInterstateShares{}, "/delivery-web/assets/interstate/"+asset); assetResponse.Code != 200 || assetResponse.Body.Len() == 0 {
			t.Fatalf("asset %s unavailable", asset)
		}
	}
	full := *open
	full.SeatsLeft = 0
	if w = get(fakeInterstateShares{share: &full}, "/t/TUN23A"); !strings.Contains(w.Body.String(), "This car is full.") {
		t.Fatal("full car")
	}
	cancelled := *open
	cancelled.Status = "cancelled"
	if w = get(fakeInterstateShares{share: &cancelled}, "/t/TUN23A"); w.Code != 200 || !strings.Contains(w.Body.String(), "This trip was cancelled.") {
		t.Fatal("cancelled trip")
	}
	if w = get(fakeInterstateShares{}, "/t/NOPE22"); w.Code != 404 {
		t.Fatalf("unknown code %d", w.Code)
	}
	if w = get(fakeInterstateShares{err: errors.New("down")}, "/t/TUN23A"); w.Code != 503 {
		t.Fatalf("lookup failure %d", w.Code)
	}
	// A 15-character tracking code still reaches delivery tracking.
	if w = get(fakeInterstateShares{share: open}, "/t/ABCDEFGHJKMNPQR"); strings.Contains(w.Body.String(), "Lagos → Enugu") {
		t.Fatal("tracking code served as a trip")
	}
}

func TestSchedulePolicyInterstateValidation(t *testing.T) {
	base := schedulePolicy{Version: 1, MinAdvance: 60, MaxAdvance: 10080, Dispatch: 30, Readiness: 45, FreeCancellation: 30, RiderReminder: 30}
	if !validSchedulePolicy(base) {
		t.Fatal("base policy")
	}
	ok := base
	ok.Interstate = &interstatePolicy{Enabled: true, MinNotice: 720, RequestAnswer: 120, RequestConfirm: 120}
	if !validSchedulePolicy(ok) {
		t.Fatal("default interstate settings rejected")
	}
	for _, bad := range []interstatePolicy{{MinNotice: 30, RequestAnswer: 120, RequestConfirm: 120}, {MinNotice: 720, RequestAnswer: 5, RequestConfirm: 120}, {MinNotice: 720, RequestAnswer: 120, RequestConfirm: 2000}} {
		p := base
		p.Interstate = &bad
		if validSchedulePolicy(p) {
			t.Fatalf("accepted %+v", bad)
		}
	}
}
