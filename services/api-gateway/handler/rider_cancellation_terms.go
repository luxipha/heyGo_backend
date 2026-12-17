package handler

import (
	"errors"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	gatewayauth "github.com/luxipha/heyGo_backend/services/api-gateway/auth"
	"github.com/luxipha/heyGo_backend/shared/contracts"
)

// cancellationTerms tells the Rider what cancelling now costs, before they
// confirm. It is the same rule the Driver's no-show claim uses
// (noShowEligibility): cancelling before the driver arrives, or before the
// market's approved no-show wait period has passed since arrival, is free;
// after it the driver may claim the policy fee, which becomes the Rider's
// debt once reviewed. Deliveries never take a no-show claim.
func (a *riderTripAPI) cancellationTerms(c *gin.Context) {
	tripID := c.Param("tripID")
	if _, err := uuid.Parse(tripID); err != nil {
		driverError(c, 400, "invalid_trip_id", "Valid trip ID is required")
		return
	}
	if a.pool == nil {
		driverError(c, 503, "cancellation_terms_unavailable", "Cancellation terms are unavailable")
		return
	}
	user, _ := gatewayauth.CurrentUser(c)
	ctx := c.Request.Context()
	var status, market string
	var arrivedAt, scheduledAt *time.Time
	var delivery bool
	var now time.Time
	err := a.pool.QueryRow(ctx, `SELECT status,COALESCE(market_code,''),arrived_at,
		(SELECT pickup_at FROM scheduled_rides WHERE trip_id=trips.id),
		EXISTS(SELECT 1 FROM logistics_trip_requirements WHERE trip_id=trips.id),NOW()
		FROM trips WHERE id=$1::UUID AND rider_id=$2::UUID`, tripID, user.ID).Scan(&status, &market, &arrivedAt, &scheduledAt, &delivery, &now)
	if errors.Is(err, pgx.ErrNoRows) {
		driverError(c, 404, "trip_not_found", "Trip was not found")
		return
	}
	if err != nil {
		driverError(c, 503, "cancellation_terms_unavailable", "Cancellation terms are unavailable")
		return
	}
	terms := gin.H{"tripId": tripID, "status": status, "cancellable": true, "free": true, "feeKobo": int64(0), "currency": "NGN"}
	reply := func(reason string) {
		terms["reason"] = reason
		c.JSON(200, contracts.APIResponse{Data: terms})
	}
	switch {
	case status != "pending" && status != "assigned" && status != "accepted" && status != "arrived":
		terms["cancellable"] = false
		reply("not_cancellable")
		return
	case delivery:
		reply("delivery")
		return
	case status != "arrived" || arrivedAt == nil:
		reply("driver_not_arrived")
		return
	}
	var waitMinutes int
	var fee int64
	err = a.pool.QueryRow(ctx, `SELECT wait_minutes,fee_kobo FROM no_show_policies
		WHERE market_code=$1 AND status='approved' AND effective_from<=$2 AND (effective_until IS NULL OR effective_until>$2)
		AND approved_at<=$2 ORDER BY version DESC LIMIT 1`, market, now).Scan(&waitMinutes, &fee)
	if errors.Is(err, pgx.ErrNoRows) {
		reply("market_policy_not_configured")
		return
	}
	if err != nil {
		driverError(c, 503, "cancellation_terms_unavailable", "Cancellation terms are unavailable")
		return
	}
	chargeableAt := scheduledNoShowDeadline(*arrivedAt, scheduledAt, waitMinutes)
	terms["policyFeeKobo"] = fee
	terms["waitMinutes"] = waitMinutes
	terms["arrivedAt"] = arrivedAt
	terms["chargeableAt"] = chargeableAt
	if now.Before(chargeableAt) {
		reply("within_wait_period")
		return
	}
	terms["free"] = false
	terms["feeKobo"] = fee
	reply("wait_period_elapsed")
}
