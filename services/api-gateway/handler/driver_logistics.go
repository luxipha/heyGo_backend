package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/luxipha/heyGo_backend/shared/contracts"
	"github.com/luxipha/heyGo_backend/shared/logistics"
	"github.com/luxipha/heyGo_backend/shared/messaging"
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
	// Serialize creation as well as updates for this account. Changing the
	// vehicle type sends the application back for review (see
	// applyPartnerChoiceChange); other choices leave the approval alone.
	var owner string
	err = tx.QueryRow(ctx, `SELECT id::text FROM users WHERE id=$1::uuid FOR UPDATE`, driverID(c)).Scan(&owner)
	if err != nil {
		driverError(c, 503, "logistics_profile_unavailable", "Partner choices could not be saved")
		return
	}
	var current int64
	// No saved choice means the partner has been treated as a car doing rides.
	previousWheel, previousPurpose := "car", "rides"
	err = tx.QueryRow(ctx, `SELECT version,wheel_type,purpose FROM logistics_partner_profiles WHERE driver_id=$1::uuid`, owner).Scan(&current, &previousWheel, &previousPurpose)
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
	if err = applyPartnerChoiceChange(ctx, tx, owner, previousWheel, previousPurpose, p); err != nil {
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
// Delivery readiness follows the normal approval (migration 166); the old
// per-market policy is no longer consulted, so "policy" is always null.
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
	c.Header("Cache-Control", "no-store")
	if resolved == nil {
		c.JSON(200, contracts.APIResponse{Data: gin.H{"eligibleForDelivery": false, "policy": nil, "reason": "market_required"}})
		return
	}
	var ready bool
	if a.pool.QueryRow(ctx, `SELECT logistics_partner_ready($1::uuid,$2)`, driverID(c), *resolved).Scan(&ready) != nil {
		heroFailure(c)
		return
	}
	c.JSON(200, contracts.APIResponse{Data: gin.H{"eligibleForDelivery": ready, "policy": nil, "identityRequired": true}})
}

func (a *driverAPI) deliveryDispatchReady(c *gin.Context) bool {
	var ready bool
	e := a.pool.QueryRow(c.Request.Context(), `SELECT COALESCE(logistics_partner_ready($1::uuid,driver_market_at(l.location)),false) FROM users u LEFT JOIN driver_live_locations l ON l.driver_id=u.id WHERE u.id=$1::uuid`, driverID(c)).Scan(&ready)
	return e == nil && ready
}

// applyPartnerChoiceChange keeps the application in step with the partner's
// vehicle and service choices.
//
//   - A car partner who turns packages on (for the first time, or again after
//     turning it off) waits for staff to tick packages. Turning it off clears
//     the tick. Two-wheel partners carry packages only, so their normal approval
//     covers it.
//   - A new vehicle type means a different checklist, so the vehicle and the
//     application go back for review and the partner goes offline.
//
// The packages columns never touch driver_profiles.updated_at, which would
// invalidate the main approval.
func applyPartnerChoiceChange(ctx context.Context, tx pgx.Tx, owner, previousWheel, previousPurpose string, next logistics.Profile) error {
	if _, err := tx.Exec(ctx, `INSERT INTO driver_profiles(driver_id) VALUES($1::uuid) ON CONFLICT DO NOTHING`, owner); err != nil {
		return err
	}
	hadPackages := previousWheel == "car" && previousPurpose != "rides"
	wantsPackages := next.WheelType == "car" && next.Purpose != "rides"
	switch {
	case !wantsPackages:
		if _, err := tx.Exec(ctx, `UPDATE driver_profiles SET packages_status='none',packages_reason='',packages_reviewed_by=NULL,packages_reviewed_at=NULL WHERE driver_id=$1::uuid AND packages_status<>'none'`, owner); err != nil {
			return err
		}
	case !hadPackages || previousWheel != next.WheelType:
		if _, err := tx.Exec(ctx, `UPDATE driver_profiles SET packages_status='pending',packages_reason='',packages_reviewed_by=NULL,packages_reviewed_at=NULL WHERE driver_id=$1::uuid`, owner); err != nil {
			return err
		}
	}
	if previousWheel == next.WheelType {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE driver_vehicles SET inspection_revision=inspection_revision+1,review_status='pending',approval_status='pending',approved_at=NULL,review_reason='',reviewed_at=NULL,updated_at=NOW() WHERE driver_id=$1::uuid`, owner); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE driver_profiles SET admin_status='pending',admin_reason='',admin_reviewed_at=NULL,updated_at=NOW() WHERE driver_id=$1::uuid AND admin_status<>'pending'`, owner); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE drivers SET status=CASE WHEN status='on_trip' THEN status ELSE 'offline' END,available=FALSE,online_requested=FALSE,updated_at=NOW() WHERE id=$1::uuid`, owner); err != nil {
		return err
	}
	raw, err := json.Marshal(map[string]string{"from": previousWheel, "to": next.WheelType})
	if err != nil {
		return err
	}
	_, err = messaging.AppendEventTx(ctx, tx, owner, uuid.NewString(), "driver.vehicle_type.changed", raw)
	return err
}
