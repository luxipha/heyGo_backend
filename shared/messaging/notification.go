package messaging

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/luxipha/heyGo_backend/shared/contracts"
)

type InboxNotification struct {
	Type    string
	Title   string
	Message string
	Data    json.RawMessage
}

func notificationForDriverEvent(kind string, raw json.RawMessage) *InboxNotification {
	var data map[string]any
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	_ = decoder.Decode(&data)
	str := func(key string) string { value, _ := data[key].(string); return strings.TrimSpace(value) }
	amount := func(key string) string {
		value, ok := data[key]
		if !ok {
			return ""
		}
		if number, ok := value.(json.Number); ok {
			kobo, err := strconv.ParseInt(number.String(), 10, 64)
			if err == nil {
				naira, remainder := kobo/100, kobo%100
				if remainder < 0 {
					remainder = -remainder
				}
				if kobo < 0 && naira == 0 {
					return fmt.Sprintf("-0.%02d", remainder)
				}
				return fmt.Sprintf("%d.%02d", naira, remainder)
			}
		}
		return fmt.Sprint(value)
	}
	makeMessage := func(typ, title, body string) *InboxNotification {
		payload := make(map[string]any, len(data)+1)
		for key, value := range data {
			payload[key] = value
		}
		payload["eventType"] = kind
		encoded, _ := json.Marshal(payload)
		return &InboxNotification{Type: typ, Title: title, Message: body, Data: encoded}
	}
	if strings.HasPrefix(kind, "interstate.event.") {
		if str("audience") != "driver" || str("title") == "" {
			return nil
		}
		return makeMessage("trip", str("title"), str("message"))
	}
	if strings.HasPrefix(kind, "scheduled.event.") && str("audience") == "driver" {
		if kind == "scheduled.event.offer" {
			return makeMessage("dispatch", "Scheduled ride available", "A future ride is available in your service area. Open Scheduled rides to accept or decline.")
		}
		if kind == "scheduled.event.reminder" {
			return makeMessage("dispatch", "Confirm readiness for your scheduled ride", "Go online and confirm you can reach the pickup on time.")
		}
		return makeMessage("dispatch", "Scheduled ride update", "A future ride offer or commitment has changed. Open Scheduled rides to review it.")
	}
	switch kind {
	case "driver.document.updated":
		label, status := humanizeNotificationValue(str("type")), humanizeNotificationValue(str("status"))
		if label == "" {
			label = "Document"
		}
		if status == "" {
			status = "updated"
		}
		if reupload, _ := data["reupload"].(bool); reupload {
			body := "Please upload a new " + strings.ToLower(label) + "."
			if reason := str("reason"); reason != "" {
				body += " " + reason
			}
			return makeMessage("verification", "Upload your "+strings.ToLower(label)+" again", body)
		}
		body := label + " status: " + status + "."
		if reason := str("reason"); reason != "" {
			body += " " + reason
		}
		return makeMessage("verification", "Document status updated", body)
	case "support.message.created":
		if str("audience") != "driver" || str("senderKind") != "staff" {
			return nil
		}
		return makeMessage("support", "New reply from HeyGo Support", "Open Support to read the reply.")
	case "driver.inspection.updated":
		status := humanizeNotificationValue(str("status"))
		if status == "" {
			status = "updated"
		}
		body := "Vehicle inspection status: " + status + "."
		if reason := str("reason"); reason != "" {
			body += " " + reason
		}
		return makeMessage("inspection", "Inspection status updated", body)
	case "driver.onboarding.updated":
		label := "Driver approval"
		status := humanizeNotificationValue(str("adminStatus"))
		if str("packagesStatus") != "" {
			label, status = "Package delivery approval", humanizeNotificationValue(str("packagesStatus"))
		} else if str("manualVerificationStatus") != "" {
			label, status = "Identity verification", humanizeNotificationValue(str("manualVerificationStatus"))
		} else if str("vehicleApprovalStatus") != "" {
			label, status = "Vehicle approval", humanizeNotificationValue(str("vehicleApprovalStatus"))
		} else if suspended, ok := data["suspended"].(bool); ok {
			label, status = "Driver account", "Active"
			if suspended {
				status = "Suspended"
			}
		}
		if status == "" {
			status = humanizeNotificationValue(str("status"))
		}
		if status == "" {
			status = "updated"
		}
		body := label + " status: " + status + "."
		if reason := str("reason"); reason != "" {
			body += " " + reason
		}
		return makeMessage("verification", label+" updated", body)
	case "trip.message.created":
		if str("tripId") == "" || str("audience") != "driver" {
			return nil
		}
		return makeMessage("trip", "New message from your rider", "Open your trip conversation to read the message.")
	case contracts.DriverCmdTripRequest:
		if trip, ok := data["trip"].(map[string]any); ok {
			if _, delivery := trip["delivery"].(map[string]any); delivery {
				return makeMessage("dispatch", "New delivery request", "A package is ready for pickup. Open HeyGo to review the offer.")
			}
		}
		return makeMessage("dispatch", "New ride request", "A rider has requested a trip. Open HeyGo to review the offer.")
	case contracts.TripEventDriverAssigned:
		return makeMessage("trip", "Trip assigned", "You have been assigned a trip.")
	case contracts.TripEventExpired:
		return makeMessage("trip", "Trip offer expired", "The trip offer is no longer available.")
	case contracts.TripEventReassigned:
		return makeMessage("trip", "Trip reassigned", "The trip offer is no longer assigned to you.")
	case contracts.TripEventCompleted:
		return makeMessage("trip", "Trip completed", "Your trip has been marked complete.")
	case contracts.TripEventCancelled:
		return makeMessage("trip", "Trip cancelled", "Your trip was cancelled.")
	case contracts.TripEventSettlementUpdated:
		status := humanizeNotificationValue(str("status"))
		if status == "" {
			status = "updated"
		}
		body := "Trip payment status: " + status + "."
		if value := amount("expectedAmountKobo"); value != "" {
			body = "Trip payment status: " + status + " (₦" + value + ")."
		}
		return makeMessage("earnings", "Trip payment updated", body)
	case contracts.TripEventNoShowClaimUpdated:
		status := humanizeNotificationValue(str("status"))
		if status == "" {
			status = "updated"
		}
		body := "Your no-show claim status: " + status + "."
		if value := amount("feeKobo"); value != "" {
			body += " Fee: ₦" + value + "."
		}
		return makeMessage("earnings", "No-show claim updated", body)
	case "driver.operating_balance.updated":
		updateKind := humanizeNotificationValue(str("kind"))
		if updateKind == "" {
			updateKind = "balance"
		}
		body := "Your Operating Balance has been updated."
		if value := amount("deltaKobo"); value != "" {
			body = "Operating Balance " + strings.ToLower(updateKind) + ": ₦" + value + "."
		}
		return makeMessage("balance", "Operating Balance updated", body)
	default:
		return nil
	}
}

func humanizeNotificationValue(value string) string {
	if value == "" {
		return ""
	}
	words := strings.Fields(strings.NewReplacer("_", " ", "-", " ").Replace(value))
	for i, word := range words {
		if word != "" {
			words[i] = strings.ToUpper(word[:1]) + word[1:]
		}
	}
	return strings.Join(words, " ")
}
