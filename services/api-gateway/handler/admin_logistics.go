package handler

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/luxipha/heyGo_backend/shared/contracts"
)

type logisticsPolicy struct {
	Version           int64    `json:"version"`
	MarketCode        string   `json:"marketCode"`
	WheelType         string   `json:"wheelType"`
	Purpose           string   `json:"purpose"`
	Enabled           bool     `json:"enabled"`
	RequiredDocuments []string `json:"requiredDocuments"`
}

func validLogisticsPolicy(p logisticsPolicy) bool {
	if p.Version < 0 || len(p.MarketCode) > 64 || strings.TrimSpace(p.MarketCode) == "" || !slices.Contains([]string{"car", "motorcycle", "bicycle"}, p.WheelType) || !slices.Contains([]string{"packages", "rides_and_packages"}, p.Purpose) || (p.WheelType != "car" && p.Purpose != "packages") {
		return false
	}
	seen := map[string]bool{}
	for _, kind := range p.RequiredDocuments {
		if !slices.Contains([]string{"driver_license", "vehicle_license", "roadworthiness", "auto_insurance", "hackney_permit", "lasdri", "lasrra_lag_id", "vehicle_inspection"}, kind) || seen[kind] {
			return false
		}
		seen[kind] = true
	}
	return true
}
func (a *adminAPI) saveLogisticsPolicy(c *gin.Context) {
	var p logisticsPolicy
	if c.ShouldBindJSON(&p) != nil || !validLogisticsPolicy(p) {
		driverError(c, 400, "invalid_logistics_policy", "Supply valid market, wheel type, purpose, document requirements and current version")
		return
	}
	if p.RequiredDocuments == nil {
		p.RequiredDocuments = []string{}
	}
	ctx := c.Request.Context()
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		heroFailure(c)
		return
	}
	defer tx.Rollback(ctx)
	// Same policy key is serialized even before the first immutable revision.
	_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "logistics-policy:"+p.MarketCode+":"+p.WheelType+":"+p.Purpose)
	if err != nil {
		heroFailure(c)
		return
	}
	var current int64
	err = tx.QueryRow(ctx, `SELECT version FROM logistics_requirement_policies WHERE market_code=$1 AND wheel_type=$2 AND purpose=$3 ORDER BY version DESC LIMIT 1`, p.MarketCode, p.WheelType, p.Purpose).Scan(&current)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		heroFailure(c)
		return
	}
	if current != p.Version {
		driverError(c, 409, "logistics_policy_changed", "Refresh the policy before saving")
		return
	}
	// Enabling a policy requires an approved, currently effective operating market.
	if p.Enabled {
		var exists bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM trip_geofences WHERE code=$1 AND kind='market' AND status='approved' AND effective_from<=NOW() AND (effective_until IS NULL OR effective_until>NOW()))`, p.MarketCode).Scan(&exists)
		if err != nil {
			heroFailure(c)
			return
		}
		if !exists {
			driverError(c, 409, "logistics_market_unavailable", "An approved operating market is required")
			return
		}
	}
	err = tx.QueryRow(ctx, `INSERT INTO logistics_requirement_policies(market_code,wheel_type,purpose,enabled,required_documents) VALUES($1,$2,$3,$4,$5) RETURNING version`, p.MarketCode, p.WheelType, p.Purpose, p.Enabled, p.RequiredDocuments).Scan(&p.Version)
	if err != nil {
		heroFailure(c)
		return
	}
	if adminAudit(c, tx, "driver.requirement.logistics_policy", "", gin.H{"version": p.Version, "enabled": p.Enabled, "kind": "logistics"}) != nil {
		heroFailure(c)
		return
	}
	if tx.Commit(ctx) != nil {
		heroFailure(c)
		return
	}
	c.JSON(200, contracts.APIResponse{Data: p})
}
func (a *adminAPI) logisticsPolicies(c *gin.Context) {
	rows, err := a.pool.Query(c.Request.Context(), `SELECT DISTINCT ON(market_code,wheel_type,purpose) version,market_code,wheel_type,purpose,enabled,required_documents FROM logistics_requirement_policies ORDER BY market_code,wheel_type,purpose,version DESC`)
	if err != nil {
		heroFailure(c)
		return
	}
	defer rows.Close()
	items := []logisticsPolicy{}
	for rows.Next() {
		var p logisticsPolicy
		if rows.Scan(&p.Version, &p.MarketCode, &p.WheelType, &p.Purpose, &p.Enabled, &p.RequiredDocuments) != nil {
			heroFailure(c)
			return
		}
		items = append(items, p)
	}
	if rows.Err() != nil {
		heroFailure(c)
		return
	}
	c.JSON(200, contracts.APIResponse{Data: gin.H{"items": items}})
}

func (a *adminAPI) reviewLogisticsPartner(c *gin.Context) {
	owner, ok := reviewDriverID(c)
	if !ok {
		return
	}
	var b struct {
		PolicyVersion  int64  `json:"policyVersion"`
		ProfileVersion int64  `json:"profileVersion"`
		Version        int64  `json:"version"`
		Status         string `json:"status"`
		Reason         string `json:"reason"`
	}
	if c.ShouldBindJSON(&b) != nil || b.PolicyVersion < 1 || b.ProfileVersion < 1 || b.Version < 0 || !slices.Contains([]string{"approved", "rejected"}, b.Status) || len(strings.TrimSpace(b.Reason)) < 1 || len(b.Reason) > 500 {
		driverError(c, 400, "invalid_logistics_review", "Supply exact policy/profile versions, decision and review reason")
		return
	}
	ctx := c.Request.Context()
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		heroFailure(c)
		return
	}
	defer tx.Rollback(ctx)
	var id string
	err = tx.QueryRow(ctx, `SELECT id::text FROM users WHERE id=$1::uuid FOR UPDATE`, owner).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		driverError(c, 404, "driver_not_found", "Partner not found")
		return
	}
	if err != nil {
		heroFailure(c)
		return
	}
	var market string
	err = tx.QueryRow(ctx, `SELECT q.market_code FROM logistics_partner_profiles p JOIN logistics_requirement_policies q ON q.wheel_type=p.wheel_type AND q.purpose=p.purpose WHERE p.driver_id=$1::uuid AND p.version=$2 AND q.version=$3 AND q.enabled AND q.version=(SELECT MAX(latest.version) FROM logistics_requirement_policies latest WHERE latest.market_code=q.market_code AND latest.wheel_type=q.wheel_type AND latest.purpose=q.purpose)`, owner, b.ProfileVersion, b.PolicyVersion).Scan(&market)
	if errors.Is(err, pgx.ErrNoRows) {
		driverError(c, 409, "logistics_review_stale", "Refresh the partner choices and effective policy")
		return
	}
	if err != nil {
		heroFailure(c)
		return
	}
	var current int64
	err = tx.QueryRow(ctx, `SELECT version FROM logistics_partner_reviews WHERE driver_id=$1::uuid AND policy_version=$2`, owner, b.PolicyVersion).Scan(&current)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		heroFailure(c)
		return
	}
	if current != b.Version {
		driverError(c, 409, "logistics_review_changed", "Refresh the review before saving")
		return
	}
	_, err = tx.Exec(ctx, `INSERT INTO logistics_partner_reviews(driver_id,policy_version,profile_version,status,vehicle_id,reviewed_by,reason) VALUES($1::uuid,$2,$3,$4,selected_driver_vehicle($1::uuid),$5::uuid,$6) ON CONFLICT(driver_id,policy_version) DO UPDATE SET profile_version=EXCLUDED.profile_version,status=EXCLUDED.status,vehicle_id=EXCLUDED.vehicle_id,reviewed_by=EXCLUDED.reviewed_by,reason=EXCLUDED.reason,reviewed_at=NOW(),version=logistics_partner_reviews.version+1`, owner, b.PolicyVersion, b.ProfileVersion, b.Status, currentAdmin(c).ID, strings.TrimSpace(b.Reason))
	if err != nil {
		heroFailure(c)
		return
	}
	if b.Status == "approved" {
		var ready bool
		err = tx.QueryRow(ctx, `SELECT logistics_partner_ready($1::uuid,$2)`, owner, market).Scan(&ready)
		if err != nil {
			heroFailure(c)
			return
		}
		if !ready {
			driverError(c, 409, "logistics_requirements_incomplete", "Verified identity, current vehicle and approved policy documents are required")
			return
		}
	}
	if adminAudit(c, tx, "driver.logistics.review", owner, gin.H{"status": b.Status, "version": current + 1, "kind": "logistics"}) != nil {
		heroFailure(c)
		return
	}
	if tx.Commit(ctx) != nil {
		heroFailure(c)
		return
	}
	c.JSON(200, contracts.APIResponse{Data: gin.H{"status": b.Status, "version": current + 1}})
}

// Staff read-back exposes the declaration and exact review tokens needed to
// review it. Existing /admin/drivers permissions protect this route.
func (a *adminAPI) logisticsPartner(c *gin.Context) {
	owner, ok := reviewDriverID(c)
	if !ok {
		return
	}
	var raw []byte
	err := a.pool.QueryRow(c.Request.Context(), `SELECT jsonb_build_object(
 'profile',jsonb_build_object('wheelType',p.wheel_type,'purpose',p.purpose,'carrier',p.carrier,'maxWeightGrams',p.max_weight_grams,'packageSlots',p.package_slots,'sizes',p.sizes,'withPassengers',p.with_passengers,'version',p.version),
 'reviews',COALESCE((SELECT jsonb_agg(jsonb_build_object('policyVersion',r.policy_version,'profileVersion',r.profile_version,'status',r.status,'version',r.version,'reason',r.reason,'reviewedAt',r.reviewed_at) ORDER BY r.policy_version DESC) FROM logistics_partner_reviews r WHERE r.driver_id=p.driver_id),'[]'::jsonb))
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
