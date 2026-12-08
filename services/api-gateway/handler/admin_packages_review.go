package handler

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/luxipha/heyGo_backend/shared/contracts"
)

// reviewPackages is the packages tick on a car partner's application. The
// partner chooses rides, packages or both; staff can approve packages or
// untick it (rejected, with a reason) while the rest of the application stands.
// Motorbikes and bicycles carry packages only, so their normal approval covers
// it and there is nothing to tick.
//
// It deliberately leaves driver_profiles.updated_at alone: ticking packages
// must never invalidate the main approval.
func (a *adminAPI) reviewPackages(ctx *gin.Context) {
	driver, ok := reviewDriverID(ctx)
	if !ok {
		return
	}
	var body struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	}
	if ctx.ShouldBindJSON(&body) != nil || (body.Status != "approved" && body.Status != "rejected") ||
		(body.Status == "rejected" && strings.TrimSpace(body.Reason) == "") || len(body.Reason) > 1000 {
		driverError(ctx, http.StatusBadRequest, "invalid_review", "Valid decision and rejection reason are required")
		return
	}
	reason := strings.TrimSpace(body.Reason)
	if body.Status == "approved" {
		reason = ""
	}
	c := ctx.Request.Context()
	tx, err := a.pool.Begin(c)
	if err != nil {
		reviewFailure(ctx)
		return
	}
	defer tx.Rollback(c)
	var current string
	err = tx.QueryRow(c, `SELECT packages_status FROM driver_profiles WHERE driver_id=$1::uuid FOR UPDATE`, driver).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		driverError(ctx, http.StatusNotFound, "driver_not_found", "Driver was not found")
		return
	}
	if err != nil {
		reviewFailure(ctx)
		return
	}
	if current == "none" {
		driverError(ctx, http.StatusConflict, "packages_not_requested", "This partner has not chosen packages on a car")
		return
	}
	if _, err = tx.Exec(c, `UPDATE driver_profiles SET packages_status=$2,packages_reason=$3,packages_reviewed_by=$4::uuid,packages_reviewed_at=NOW() WHERE driver_id=$1::uuid`, driver, body.Status, reason, currentAdmin(ctx).ID); err != nil {
		reviewFailure(ctx)
		return
	}
	if err = adminAudit(ctx, tx, "driver.packages.review", driver, gin.H{"oldStatus": current, "newStatus": body.Status, "reason": reason}); err != nil {
		reviewFailure(ctx)
		return
	}
	if _, err = insertDriverEvent(ctx, tx, driver, "driver.onboarding.updated", gin.H{"packagesStatus": body.Status, "reason": reason}); err != nil {
		reviewFailure(ctx)
		return
	}
	if err = tx.Commit(c); err != nil {
		reviewFailure(ctx)
		return
	}
	ctx.JSON(http.StatusOK, contracts.APIResponse{Data: gin.H{"driverId": driver, "packagesStatus": body.Status, "packagesReason": reason}})
}
