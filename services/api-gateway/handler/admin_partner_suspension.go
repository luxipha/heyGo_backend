package handler

import (
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/luxipha/heyGo_backend/shared/contracts"
	"net/http"
	"strings"
)

// Suspension does not revoke access to already accepted jobs or customer support.
// The revision prevents two staff members overwriting each other's decision.
func (a *adminAPI) setPartnerSuspension(c *gin.Context) {
	if !adminHasPermission(c, permissionDriverWrite) {
		driverError(c, 403, "permission_denied", "Partner review permission is required")
		return
	}
	id, ok := reviewDriverID(c)
	if !ok {
		return
	}
	var body struct {
		Suspended *bool  `json:"suspended"`
		Reason    string `json:"reason"`
		Revision  *int64 `json:"revision"`
	}
	if c.ShouldBindJSON(&body) != nil || body.Suspended == nil || body.Revision == nil || len(strings.TrimSpace(body.Reason)) < 3 || len(body.Reason) > 1000 {
		driverError(c, 400, "invalid_suspension", "Enter a reason between 3 and 1000 characters")
		return
	}
	tx, err := a.pool.Begin(c.Request.Context())
	if err != nil {
		reviewFailure(c)
		return
	}
	defer tx.Rollback(c.Request.Context())
	var before bool
	var revision int64
	err = tx.QueryRow(c.Request.Context(), `SELECT suspended,suspension_revision FROM driver_profiles WHERE driver_id=$1::uuid FOR UPDATE`, id).Scan(&before, &revision)
	if err == pgx.ErrNoRows {
		driverError(c, 404, "driver_not_found", "Partner was not found")
		return
	}
	if err != nil {
		reviewFailure(c)
		return
	}
	if revision != *body.Revision {
		driverError(c, 409, "suspension_changed", "Account status changed. Refresh before trying again")
		return
	}
	if before == *body.Suspended {
		driverError(c, 409, "suspension_unchanged", "This account already has the requested suspension status")
		return
	}
	_, err = tx.Exec(c.Request.Context(), `UPDATE driver_profiles SET suspended=$2,suspension_reason=$3,suspension_revision=suspension_revision+1,suspension_updated_at=NOW() WHERE driver_id=$1::uuid`, id, *body.Suspended, strings.TrimSpace(body.Reason))
	if err == nil && *body.Suspended {
		_, err = tx.Exec(c.Request.Context(), `UPDATE drivers SET online_requested=FALSE,available=FALSE,status=CASE WHEN status='on_trip' THEN status ELSE 'offline' END,updated_at=NOW() WHERE id=$1::uuid`, id)
	}
	if err == nil {
		err = adminAudit(c, tx, "driver.suspension.changed", id, gin.H{"before": gin.H{"suspended": before}, "after": gin.H{"suspended": *body.Suspended, "reason": strings.TrimSpace(body.Reason), "revision": revision + 1}})
	}
	if err == nil {
		_, err = insertDriverEvent(c, tx, id, "driver.onboarding.updated", gin.H{"suspended": *body.Suspended, "reason": strings.TrimSpace(body.Reason)})
	}
	if err != nil {
		reviewFailure(c)
		return
	}
	if tx.Commit(c.Request.Context()) != nil {
		reviewFailure(c)
		return
	}
	c.JSON(http.StatusOK, contracts.APIResponse{Data: gin.H{"driverId": id, "suspended": *body.Suspended, "revision": revision + 1}})
}
