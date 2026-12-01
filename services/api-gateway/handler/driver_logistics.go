package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/luxipha/heyGo_backend/shared/contracts"
	"github.com/luxipha/heyGo_backend/shared/logistics"
)

func (a *driverAPI) logisticsProfile(c *gin.Context) {
	var p logistics.Profile
	err := a.pool.QueryRow(c.Request.Context(), `SELECT wheel_type,purpose,carrier,max_weight_grams,package_slots,sizes,with_passengers,version FROM logistics_partner_profiles WHERE driver_id=$1::uuid`, driverID(c)).Scan(&p.WheelType, &p.Purpose, &p.Carrier, &p.MaxWeightGrams, &p.PackageSlots, &p.Sizes, &p.WithPassengers, &p.Version)
	c.Header("Cache-Control", "no-store")
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(200, contracts.APIResponse{Data: gin.H{"profile": nil, "dispatchEnabled": false}})
		return
	}
	if err != nil {
		driverError(c, 503, "logistics_profile_unavailable", "Partner choices are unavailable")
		return
	}
	c.JSON(200, contracts.APIResponse{Data: gin.H{"profile": p, "dispatchEnabled": a.deliveryDispatchReady(c)}})
}

func (a *driverAPI) putLogisticsProfile(c *gin.Context) {
	var p logistics.Profile
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 8192)
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&p) != nil {
		driverError(c, 400, "invalid_logistics_profile", "Supply supported partner choices only")
		return
	}
	if decoder.Decode(new(any)) != io.EOF {
		driverError(c, 400, "invalid_logistics_profile", "Supply one partner profile")
		return
	}
	if err := p.Validate(); err != nil {
		driverError(c, 400, "invalid_logistics_profile", err.Error())
		return
	}
	if p.Sizes == nil {
		p.Sizes = []string{}
	}
	ctx := c.Request.Context()
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		driverError(c, 503, "logistics_profile_unavailable", "Partner choices could not be saved")
		return
	}
	defer tx.Rollback(ctx)
	// Serialize creation as well as updates for this account. It does not change
	// driver online state, passenger approval, selected vehicle or active jobs.
	var owner string
	err = tx.QueryRow(ctx, `SELECT id::text FROM users WHERE id=$1::uuid FOR UPDATE`, driverID(c)).Scan(&owner)
	if err != nil {
		driverError(c, 503, "logistics_profile_unavailable", "Partner choices could not be saved")
		return
	}
	var current int64
	err = tx.QueryRow(ctx, `SELECT version FROM logistics_partner_profiles WHERE driver_id=$1::uuid`, owner).Scan(&current)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		driverError(c, 503, "logistics_profile_unavailable", "Partner choices could not be saved")
		return
	}
	if current != p.Version {
		driverError(c, 409, "logistics_profile_changed", "Partner choices changed. Refresh before saving again.")
		return
	}
	err = tx.QueryRow(ctx, `INSERT INTO logistics_partner_profiles(driver_id,wheel_type,purpose,carrier,max_weight_grams,package_slots,sizes,with_passengers)
 VALUES($1::uuid,$2,$3,$4,$5,$6,$7,$8)
 ON CONFLICT(driver_id) DO UPDATE SET wheel_type=EXCLUDED.wheel_type,purpose=EXCLUDED.purpose,carrier=EXCLUDED.carrier,max_weight_grams=EXCLUDED.max_weight_grams,package_slots=EXCLUDED.package_slots,sizes=EXCLUDED.sizes,with_passengers=EXCLUDED.with_passengers,version=logistics_partner_profiles.version+1,updated_at=NOW()
 RETURNING version`, owner, p.WheelType, p.Purpose, p.Carrier, p.MaxWeightGrams, p.PackageSlots, p.Sizes, p.WithPassengers).Scan(&p.Version)
	if err != nil {
		driverError(c, 503, "logistics_profile_unavailable", "Partner choices could not be saved")
		return
	}
	if tx.Commit(ctx) != nil {
		driverError(c, 503, "logistics_profile_unavailable", "Refresh partner choices to confirm whether they were saved")
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(200, contracts.APIResponse{Data: gin.H{"profile": p, "dispatchEnabled": a.deliveryDispatchReady(c)}})
}

// This read supports onboarding before going online. A requested market is
// presentation context only; dispatch always resolves the persisted trip market.
func (a *driverAPI) logisticsEligibility(c *gin.Context) {
	market := c.Query("marketCode")
	if len(market) > 64 {
		driverError(c, 400, "invalid_market", "Supply a valid market code")
		return
	}
	ctx := c.Request.Context()
	var resolved *string
	err := a.pool.QueryRow(ctx, `SELECT COALESCE(NULLIF($2,''),driver_market_at(l.location)) FROM users u LEFT JOIN driver_live_locations l ON l.driver_id=u.id WHERE u.id=$1::uuid`, driverID(c), market).Scan(&resolved)
	if err != nil {
		heroFailure(c)
		return
	}
	if resolved == nil {
		c.JSON(200, contracts.APIResponse{Data: gin.H{"eligibleForDelivery": false, "policy": nil, "reason": "market_required"}})
		return
	}
	var policy logisticsPolicy
	err = a.pool.QueryRow(ctx, `SELECT q.version,q.market_code,q.wheel_type,q.purpose,q.enabled,q.required_documents FROM logistics_requirement_policies q JOIN logistics_partner_profiles p ON p.wheel_type=q.wheel_type AND p.purpose=q.purpose WHERE p.driver_id=$1::uuid AND q.market_code=$2 ORDER BY q.version DESC LIMIT 1`, driverID(c), *resolved).Scan(&policy.Version, &policy.MarketCode, &policy.WheelType, &policy.Purpose, &policy.Enabled, &policy.RequiredDocuments)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(200, contracts.APIResponse{Data: gin.H{"eligibleForDelivery": false, "policy": nil, "reason": "policy_not_configured"}})
		return
	}
	if err != nil {
		heroFailure(c)
		return
	}
	var ready bool
	if a.pool.QueryRow(ctx, `SELECT logistics_partner_ready($1::uuid,$2)`, driverID(c), *resolved).Scan(&ready) != nil {
		heroFailure(c)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(200, contracts.APIResponse{Data: gin.H{"eligibleForDelivery": ready, "policy": policy, "identityRequired": true}})
}

func (a *driverAPI) deliveryDispatchReady(c *gin.Context) bool {
	var ready bool
	e := a.pool.QueryRow(c.Request.Context(), `SELECT COALESCE(logistics_partner_ready($1::uuid,driver_market_at(l.location)),false) FROM users u LEFT JOIN driver_live_locations l ON l.driver_id=u.id WHERE u.id=$1::uuid`, driverID(c)).Scan(&ready)
	return e == nil && ready
}
