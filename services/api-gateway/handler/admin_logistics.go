package handler

import (
	"encoding/json"
	"errors"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/luxipha/heyGo_backend/shared/contracts"
)

// Delivery partners are approved through the one driver approval (migration
// 166); the separate delivery rules and review endpoints were deleted. The old
// logistics_requirement_policies and logistics_partner_reviews tables are no
// longer read and are dropped once production is confirmed.

// logisticsPartner is the staff read-back of a partner's declared vehicle type,
// services and package capacity. Existing /admin/drivers permissions protect it.
func (a *adminAPI) logisticsPartner(c *gin.Context) {
	owner, ok := reviewDriverID(c)
	if !ok {
		return
	}
	var raw []byte
	err := a.pool.QueryRow(c.Request.Context(), `SELECT jsonb_build_object(
 'profile',jsonb_build_object('wheelType',p.wheel_type,'purpose',p.purpose,'carrier',p.carrier,'maxWeightGrams',p.max_weight_grams,'packageSlots',p.package_slots,'sizes',p.sizes,'withPassengers',p.with_passengers,'version',p.version))
 FROM logistics_partner_profiles p WHERE p.driver_id=$1::uuid`, owner).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		driverError(c, 404, "logistics_profile_not_found", "Partner has not saved logistics choices")
		return
	}
	if err != nil {
		heroFailure(c)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(200, contracts.APIResponse{Data: json.RawMessage(raw)})
}
