package handler

import (
	"errors"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/luxipha/heyGo_backend/shared/contracts"
)

func (a *adminAPI) staffPartnerContact(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !adminHasPermission(c, permissionDriverRead) || !adminHasPermission(c, permissionDriverContact) {
		driverError(c, 403, "admin_permission_denied", "Partner and contact access are required")
		return
	}
	id, e := uuid.Parse(c.Param("driverID"))
	if e != nil {
		driverError(c, 400, "invalid_partner_id", "Valid Partner ID is required")
		return
	}
	var phone, email *string
	e = a.pool.QueryRow(c.Request.Context(), `SELECT phone_e164,email FROM users WHERE id=$1 AND roles @> ARRAY['driver']::TEXT[]`, id).Scan(&phone, &email)
	if errors.Is(e, pgx.ErrNoRows) {
		driverError(c, 404, "partner_not_found", "Partner was not found")
		return
	}
	if e != nil {
		driverError(c, 503, "partner_contact_unavailable", "Partner contact is unavailable")
		return
	}
	_, e = a.pool.Exec(c.Request.Context(), `INSERT INTO admin_audit(id,admin_id,action,target_driver_id,target_type,target_id,details,before_state,after_state) VALUES($1,$2::UUID,'driver.contact_viewed',$3::UUID,'driver',$3,'{}','{}','{}')`, uuid.New(), currentAdmin(c).ID, id.String())
	if e != nil {
		driverError(c, 503, "partner_contact_unavailable", "Contact access could not be recorded")
		return
	}
	c.JSON(200, contracts.APIResponse{Data: gin.H{"driverId": id.String(), "phone": phone, "email": email}})
}
