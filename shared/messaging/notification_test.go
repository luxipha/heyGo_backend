package messaging

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/luxipha/heyGo_backend/shared/contracts"
)

func TestNotificationForDriverBusinessEvents(t *testing.T) {
	got := notificationForDriverEvent(contracts.TripEventSettlementUpdated, json.RawMessage(`{"status":"confirmed","expectedAmountKobo":500025}`))
	if got == nil || got.Title != "Trip payment updated" || got.Message != "Trip payment status: Confirmed (₦5000.25)." {
		t.Fatalf("settlement notification=%+v", got)
	}
	got = notificationForDriverEvent("driver.document.updated", json.RawMessage(`{"type":"vehicle_license","status":"rejected","reason":"Upload a clearer photo"}`))
	if got == nil || got.Type != "verification" || got.Message != "Vehicle License status: Rejected. Upload a clearer photo" {
		t.Fatalf("document notification=%+v", got)
	}
	if notificationForDriverEvent(contracts.DriverEventLocationUpdated, json.RawMessage(`{"latitude":6.5,"longitude":3.4}`)) != nil {
		t.Fatal("location updates must not create inbox notifications")
	}
	if notificationForDriverEvent(contracts.DriverEventCommandAcknowledged, json.RawMessage(`{}`)) != nil {
		t.Fatal("command acknowledgements must not create inbox notifications")
	}
}

func TestDriverOfferNotificationDistinguishesPackageFromPassenger(t *testing.T) {
	for _, test := range []struct{ raw, title string }{
		{`{"trip":{"id":"package","delivery":{"status":"searching"}}}`, "New delivery request"},
		{`{"trip":{"id":"ride"}}`, "New ride request"},
		{`{"trip":{"id":"ride","delivery":null}}`, "New ride request"},
	} {
		got := notificationForDriverEvent(contracts.DriverCmdTripRequest, json.RawMessage(test.raw))
		if got == nil || got.Title != test.title || got.Type != "dispatch" {
			t.Fatalf("offer %s produced %+v", test.raw, got)
		}
	}
}

func TestNotificationForSupportReply(t *testing.T) {
	got := notificationForDriverEvent("support.message.created", json.RawMessage(`{"caseId":"c","senderKind":"staff","audience":"driver"}`))
	if got == nil || got.Type != "support" || got.Title != "New reply from HeyGo Support" {
		t.Fatalf("support reply notification=%+v", got)
	}
	for _, raw := range []string{`{"senderKind":"staff","audience":"rider"}`, `{"senderKind":"user","audience":"driver"}`} {
		if notificationForDriverEvent("support.message.created", json.RawMessage(raw)) != nil {
			t.Fatalf("%s must not notify the driver", raw)
		}
	}
}

func TestDriverVerificationDecisionsAndPrivateChat(t *testing.T) {
	for _, test := range []struct{ raw, title, body string }{
		{`{"packagesStatus":"rejected","reason":"Review package capacity"}`, "Package delivery approval updated", "Package delivery approval status: Rejected. Review package capacity"},
		{`{"packagesStatus":"approved"}`, "Package delivery approval updated", "Package delivery approval status: Approved."},
		{`{"manualVerificationStatus":"rejected","reason":"ID is unreadable"}`, "Identity verification updated", "Identity verification status: Rejected. ID is unreadable"},
		{`{"suspended":true,"reason":"Contact support"}`, "Driver account updated", "Driver account status: Suspended. Contact support"},
	} {
		n := notificationForDriverEvent("driver.onboarding.updated", json.RawMessage(test.raw))
		if n == nil || n.Title != test.title || n.Message != test.body {
			t.Fatalf("decision %s: %+v", test.raw, n)
		}
	}
	for _, audience := range []string{"driver", "rider"} {
		n := notificationForDriverEvent("trip.message.created", json.RawMessage(`{"tripId":"trip","audience":"`+audience+`","message":{"body":"private message"}}`))
		if audience == "driver" {
			if n == nil || n.Title != "New message from your rider" || strings.Contains(n.Message, "private message") {
				t.Fatalf("chat %+v", n)
			}
		} else if n != nil {
			t.Fatal("Rider chat event must not create Driver notification")
		}
	}
}
