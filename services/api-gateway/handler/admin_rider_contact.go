package handler

import (
	"errors"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/luxipha/heyGo_backend/shared/contracts"
)

func (a *adminAPI) staffRiderContact(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !adminHasPermission(c, permissionRiderRead) || !adminHasPermission(c, permissionSupportContact) {
		driverError(c, 403, "admin_permission_denied", "Rider and contact access are required")
		return
	}
	id, e := uuid.Parse(c.Param("riderID"))
	if e != nil {
		driverError(c, 400, "invalid_rider_id", "Valid Rider ID is required")
		return
	}
	var phone, email *string
	e = a.pool.QueryRow(c.Request.Context(), `SELECT phone_e164,email FROM users WHERE id=$1 AND roles @> ARRAY['rider']::TEXT[]`, id).Scan(&phone, &email)
	if errors.Is(e, pgx.ErrNoRows) {
		driverError(c, 404, "rider_not_found", "Rider was not found")
		return
	}
	if e != nil {
		driverError(c, 503, "rider_contact_unavailable", "Rider contact is unavailable")
		return
	}
	_, e = a.pool.Exec(c.Request.Context(), `INSERT INTO admin_audit(id,admin_id,action,target_type,target_id,details,before_state,after_state) VALUES($1,$2::UUID,'rider.contact_viewed','rider',$3,'{}','{}','{}')`, uuid.New(), currentAdmin(c).ID, id.String())
	if e != nil {
		driverError(c, 503, "rider_contact_unavailable", "Contact access could not be recorded")
		return
	}
	c.JSON(200, contracts.APIResponse{Data: gin.H{"requesterId": id.String(), "phone": phone, "email": email}})
}
