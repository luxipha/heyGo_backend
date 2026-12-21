package messaging

import (
	"encoding/json"
	"github.com/luxipha/heyGo_backend/shared/contracts"
	"strings"
	"testing"
)

func TestRiderNotificationsAllowlistTargetsAndSuppressSensitiveEvents(t *testing.T) {
	raw := json.RawMessage(`{"trip":{"id":"11111111-1111-4111-8111-111111111111","pickup":{"latitude":6.5},"riderPhone":"private"},"driver":{"phone":"private"},"amountKobo":12345}`)
	for _, kind := range []string{contracts.TripEventCreated, contracts.TripEventDriverAssigned, contracts.TripEventArrived, contracts.TripEventStarted, contracts.TripEventCompleted, contracts.TripEventCancelled, contracts.TripEventNoDriversFound, contracts.TripEventSettlementUpdated, contracts.TripEventNoShowClaimUpdated, contracts.TripEventReassigned} {
		n := riderNotificationForEvent(kind, raw)
		if n == nil {
			t.Fatalf("missing %s", kind)
		}
		if strings.Contains(string(n.Data), "private") || strings.Contains(string(n.Data), "latitude") || strings.Contains(string(n.Data), "amount") {
			t.Fatalf("sensitive notification %s", n.Data)
		}
	}
	for _, kind := range []string{contracts.DriverEventLocationUpdated, "driver.document.updated", "trip.message.read", "trip.event.command_result"} {
		if riderNotificationForEvent(kind, raw) != nil {
			t.Fatalf("unexpected event %s", kind)
		}
	}
	if riderNotificationForEvent(contracts.TripEventCompleted, json.RawMessage(`{"id":"invalid"}`)) != nil {
		t.Fatal("invalid target accepted")
	}
}

func TestDeliveryRiderNotificationStagesAndPrivateData(t *testing.T) {
	for _, stage := range []string{"searching", "scheduled", "assigned", "collected", "delivered", "returning", "returned", "cancelled", "expired", "awaiting_payment"} {
		raw, _ := json.Marshal(map[string]any{"deliveryId": "11111111-1111-4111-8111-111111111111", "stage": stage, "pickupCode": "private", "revision": 12})
		n := riderNotificationForEvent("delivery.updated", raw)
		if n == nil {
			t.Fatalf("missing delivery stage %s", stage)
		}
		if !strings.Contains(string(n.Data), `"kind":"delivery"`) || strings.Contains(string(n.Data), "private") || strings.Contains(string(n.Data), "revision") {
			t.Fatalf("unsafe delivery navigation: %s", n.Data)
		}
	}
	for _, raw := range []string{`{"deliveryId":"bad","stage":"collected"}`, `{"deliveryId":"11111111-1111-4111-8111-111111111111","stage":"unknown"}`} {
		if riderNotificationForEvent("delivery.updated", json.RawMessage(raw)) != nil {
			t.Fatal("invalid delivery accepted")
		}
	}
}

func TestDeliveryArrivalDoesNotAnnounceSearching(t *testing.T) {
	for _, tc := range []struct{ action, stage, title string }{
		{"arrive", "searching", "Rider arrived"},
		{"book", "searching", "Finding your delivery driver"},
		{"collect", "collected", "Package picked up"},
		{"arrive", "unknown", ""},
	} {
		raw, _ := json.Marshal(map[string]any{"deliveryId": "11111111-1111-4111-8111-111111111111", "stage": tc.stage, "action": tc.action})
		n := riderNotificationForEvent("delivery.updated", raw)
		if tc.title == "" {
			if n != nil {
				t.Fatal("unknown custody stage accepted")
			}
			continue
		}
		if n == nil || n.Title != tc.title {
			t.Fatalf("%s/%s: %+v", tc.action, tc.stage, n)
		}
	}
}
