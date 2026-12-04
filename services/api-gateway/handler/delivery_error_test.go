package handler

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/luxipha/heyGo_backend/shared/delivery"
)

func TestDeliveryPolicyRejectionMessages(t *testing.T) {
	for code, message := range map[string]string{
		"delivery_change_after_pickup":        "This package has already been picked up. Contact support to request a change.",
		"delivery_route_not_supported":        "We can’t deliver on this route. Try a different pickup or drop-off.",
		"delivery_commission_policy_required": "Package delivery is temporarily unavailable. Please try again later.",
		"delivery_advance_required":           "Choose a pickup time at least 24 hours ahead.",
		"delivery_payment_not_started":        "Start payment with Pay before checking its status.",
		"delivery_payment_method_unavailable": "That payment method isn't available for this delivery.",
		"delivery_package_not_supported":      "This package exceeds the delivery service's supported weight.",
	} {
		t.Run(code, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			context, _ := gin.CreateTestContext(recorder)
			deliveryResult(context, nil, &delivery.Problem{Status: 409, Code: code, MinimumAdvanceHours: 24})
			if recorder.Code != 409 || !strings.Contains(recorder.Body.String(), message) ||
				strings.Contains(recorder.Body.String(), "This delivery has changed") {
				t.Fatalf("unexpected policy rejection: %d %s", recorder.Code, recorder.Body.String())
			}
		})
	}
}
