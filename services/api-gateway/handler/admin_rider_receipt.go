package handler

import (
	"errors"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/luxipha/heyGo_backend/shared/contracts"
)

func (a *adminAPI) staffTripReceipt(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	id, e := uuid.Parse(c.Param("tripID"))
	if e != nil {
		driverError(c, 400, "invalid_trip_id", "Valid Trip ID is required")
		return
	}
	t, e := scanStaffTrip(a.pool.QueryRow(c.Request.Context(), `SELECT `+staffTripFields+staffTripFrom+`WHERE t.id=$1`, id))
	if errors.Is(e, pgx.ErrNoRows) {
		driverError(c, 404, "trip_not_found", "Trip was not found")
		return
	}
	if e != nil {
		driverError(c, 503, "receipt_unavailable", "Trip receipt could not be loaded")
		return
	}
	if t.Status != "completed" {
		driverError(c, 409, "receipt_unavailable", "Receipts are available for completed trips")
		return
	}
	links, e := a.staffTripLinks(c, id)
	if e != nil {
		driverError(c, 503, "receipt_unavailable", "Trip receipt could not be loaded")
		return
	}
	var ref string
	e = a.pool.QueryRow(c.Request.Context(), `SELECT COALESCE(booking_reference,id::TEXT) FROM trips WHERE id=$1`, id).Scan(&ref)
	if e != nil {
		driverError(c, 503, "receipt_unavailable", "Trip receipt could not be loaded")
		return
	}
	_, e = a.pool.Exec(c.Request.Context(), `INSERT INTO admin_audit(id,admin_id,action,target_type,target_id,details,before_state,after_state)VALUES($1,$2::UUID,'trip.receipt_viewed','trip',$3,'{}','{}','{}')`, uuid.New(), currentAdmin(c).ID, id.String())
	if e != nil {
		driverError(c, 503, "receipt_unavailable", "Receipt access could not be recorded")
		return
	}
	c.JSON(200, contracts.APIResponse{Data: gin.H{"reference": ref, "trip": t, "currency": "NGN", "fareSnapshot": links["fareSnapshot"], "settlement": links["settlement"], "notice": "Trip fare record. Partner-reported settlement is not proof of a provider payment."}})
}
