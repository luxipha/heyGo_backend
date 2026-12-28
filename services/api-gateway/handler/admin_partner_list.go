package handler

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/luxipha/heyGo_backend/shared/contracts"
	"github.com/luxipha/heyGo_backend/shared/driverstate"
)

// "Missing" is a distinct band: an absent account is not a zero balance,
// and a missing/unapproved required document is not a valid expiry.
func partnerBand(raw string, allowed ...string) bool {
	if raw == "" || raw == "all" {
		return true
	}
	for _, value := range allowed {
		if raw == value {
			return true
		}
	}
	return false
}

// partnerSummary deliberately reports only aggregate operational counts. It
// does not expose individual locations, contacts, or financial balances.
func (a *adminAPI) partnerSummary(ctx *gin.Context) {
	asOf := time.Now().UTC()
	var total, active, online, pending, restricted, suspended, lowBalance, documentsExpiring, awaitingReview int
	err := a.pool.QueryRow(ctx.Request.Context(), `WITH state AS (
		SELECT CASE WHEN p.suspended THEN 'suspended' ELSE p.admin_status END AS admin_status,p.packages_status,a.balance_kobo,
			EXISTS(SELECT 1 FROM driver_vehicle_records fleet WHERE fleet.driver_id=p.driver_id AND fleet.approval_status='pending') AS pending_vehicle,
			COALESCE(d.online_requested,FALSE)
			AND EXISTS(SELECT 1 FROM driver_socket_sessions s WHERE s.driver_id=p.driver_id AND s.expires_at>$1)
			AND COALESCE(l.recorded_at>$1::TIMESTAMPTZ-INTERVAL '30 seconds',FALSE) AS online_current,
			CASE WHEN docs.approved_count<docs.required_count THEN 'missing' WHEN docs.next_expiry<=$1 THEN 'expired'
				WHEN docs.next_expiry<=$1::TIMESTAMPTZ+INTERVAL '30 days' THEN 'within_30_days' ELSE 'valid' END AS expiry_band
		FROM driver_profiles p JOIN users u ON u.id=p.driver_id AND u.active AND 'driver'=ANY(u.roles)
		LEFT JOIN drivers d ON d.id=p.driver_id
		LEFT JOIN driver_live_locations l ON l.driver_id=p.driver_id
		LEFT JOIN driver_operating_accounts a ON a.driver_id=p.driver_id
		CROSS JOIN LATERAL (SELECT COUNT(*) AS required_count,COUNT(*) FILTER(WHERE latest.status='approved') AS approved_count,
 MIN(latest.expires_at) FILTER(WHERE latest.status='approved') AS next_expiry
 FROM (VALUES('driver_license'),('vehicle_license'),('roadworthiness'),('auto_insurance'),('hackney_permit')) required(type)
 LEFT JOIN LATERAL(SELECT status,expires_at FROM driver_documents WHERE driver_id=p.driver_id AND type=required.type ORDER BY submitted_at DESC,id DESC LIMIT 1)latest ON TRUE
 WHERE (required.type='driver_license' AND driver_vehicle_kind(p.driver_id)<>'bicycle') OR requirement_enforced(p.driver_id,required.type)) docs
	)
	SELECT COUNT(*),
		COUNT(*) FILTER(WHERE admin_status='approved'),
		COUNT(*) FILTER(WHERE online_current),
		COUNT(*) FILTER(WHERE admin_status='pending'),
		COUNT(*) FILTER(WHERE admin_status='rejected'),
 COUNT(*) FILTER(WHERE admin_status='suspended'),
		COUNT(*) FILTER(WHERE balance_kobo<0),
		COUNT(*) FILTER(WHERE expiry_band='within_30_days'),
		COUNT(*) FILTER(WHERE admin_status='pending' OR pending_vehicle OR packages_status='pending')
	FROM state`, asOf).Scan(&total, &active, &online, &pending, &restricted, &suspended, &lowBalance, &documentsExpiring, &awaitingReview)
	if err != nil {
		reviewFailure(ctx)
		return
	}
	ctx.Header("Cache-Control", "no-store")
	ctx.Header("X-As-Of", asOf.Format(time.RFC3339Nano))
	ctx.JSON(http.StatusOK, contracts.APIResponse{Data: gin.H{
		"total": total, "active": active, "online": online,
		"pending": pending, "restricted": restricted, "suspended": suspended, "lowBalance": lowBalance,
		"documentsExpiring": documentsExpiring, "awaitingReview": awaitingReview,
	}})
}

func (a *adminAPI) listPartners(ctx *gin.Context) {
	status := ctx.DefaultQuery("status", "pending")
	// awaiting_review is the verification queue: a pending driver, or an approved
	// driver with a newly added vehicle still waiting for review.
	if !partnerBand(status, "pending", "approved", "rejected", "suspended", "awaiting_review") {
		driverError(ctx, http.StatusBadRequest, "invalid_status", "Status is invalid")
		return
	}
	online := ctx.DefaultQuery("online", "all")
	if !partnerBand(online, "current", "not_current") {
		driverError(ctx, http.StatusBadRequest, "invalid_online", "Online filter is invalid")
		return
	}
	balance := ctx.DefaultQuery("balance", "all")
	if !partnerBand(balance, "negative", "zero", "positive", "missing") {
		driverError(ctx, http.StatusBadRequest, "invalid_balance", "Balance band is invalid")
		return
	}
	expiry := ctx.DefaultQuery("expiry", "all")
	if !partnerBand(expiry, "expired", "within_30_days", "valid", "missing") {
		driverError(ctx, http.StatusBadRequest, "invalid_expiry", "Expiry band is invalid")
		return
	}
	market := strings.TrimSpace(ctx.Query("zone"))
	if len(market) > 64 {
		driverError(ctx, http.StatusBadRequest, "invalid_zone", "Operating market is invalid")
		return
	}
	quality := ctx.Query("quality")
	if quality != "" && quality != "rating" && quality != "completion" {
		driverError(ctx, 400, "invalid_quality", "Quality filter is invalid")
		return
	}
	vehicle := strings.TrimSpace(ctx.Query("vehicle"))
	if len(vehicle) > 100 {
		driverError(ctx, http.StatusBadRequest, "invalid_vehicle", "Vehicle filter is invalid")
		return
	}
	vehicleType := ctx.DefaultQuery("vehicleType", "all")
	if vehicleType != "all" && !validVehicleType(vehicleType) {
		driverError(ctx, http.StatusBadRequest, "invalid_vehicle_type", "Vehicle type must be car, motorcycle or bicycle")
		return
	}
	search := strings.TrimSpace(ctx.Query("q"))
	if len(search) > 100 {
		driverError(ctx, http.StatusBadRequest, "invalid_search", "Partner search is too long")
		return
	}
	var searchID any
	searchName := search
	if parsed, err := uuid.Parse(search); err == nil {
		searchID = parsed
		searchName = ""
	}
	limit, err := parseDriverTripHistoryLimit(ctx.DefaultQuery("limit", "100"))
	if err != nil {
		driverError(ctx, http.StatusBadRequest, "invalid_limit", err.Error())
		return
	}
	// "recent" (default) pages by last update, newest first; "oldest" pages by
	// application time, oldest first, so the longest-waiting driver is on top.
	sort := ctx.DefaultQuery("sort", "recent")
	if sort != "recent" && sort != "oldest" && sort != "newest" {
		driverError(ctx, http.StatusBadRequest, "invalid_sort", "Sort must be recent, oldest or newest")
		return
	}
	withProgress := ctx.Query("progress") == "1"
	var cursorTime any
	var cursorID any
	if raw := ctx.Query("cursor"); raw != "" {
		cursor, err := decodeDriverTripHistoryCursor(raw)
		if err != nil {
			driverError(ctx, http.StatusBadRequest, "invalid_cursor", "Partner cursor is invalid")
			return
		}
		cursorTime, cursorID = cursor.OccurredAt, cursor.ID
	}
	asOf := time.Now().UTC()
	rows, err := a.pool.Query(ctx.Request.Context(), `WITH partner_state AS (
		SELECT p.driver_id,COALESCE(NULLIF((SELECT BTRIM(CONCAT_WS(' ',ip.first_name,ip.last_name)) FROM driver_identity_profiles ip WHERE ip.driver_id=p.driver_id),''),NULLIF(BTRIM(p.display_name),''),'') AS display_name,p.application_number,u.phone_e164,u.email,CASE WHEN p.suspended THEN 'suspended' ELSE p.admin_status END AS admin_status,p.manual_verification_status,GREATEST(p.updated_at,COALESCE(p.suspension_updated_at,p.updated_at)) AS updated_at,p.created_at AS applied_at,
			d.online_market_code,v.make,v.model,v.plate,driver_vehicle_kind(p.driver_id) AS vehicle_type,COALESCE(lp.purpose,'rides') AS purpose,p.packages_status,(SELECT AVG(r.rating)::DOUBLE PRECISION FROM trip_ratings r JOIN trips rt ON rt.id=r.trip_id WHERE rt.assigned_driver_id=p.driver_id AND rt.status='completed' AND r.actor_id=rt.rider_id AND r.subject_id=p.driver_id) AS rating_average,(SELECT COUNT(*) FROM trips mt WHERE mt.assigned_driver_id=p.driver_id) AS trip_count,(SELECT ROUND(100.0*COUNT(*) FILTER(WHERE mt.status='completed')/NULLIF(COUNT(*),0),1)::DOUBLE PRECISION FROM trips mt WHERE mt.assigned_driver_id=p.driver_id) AS completion_rate,(SELECT count(*) FROM driver_vehicle_records fleet WHERE fleet.driver_id=p.driver_id AND fleet.approval_status='pending') AS pending_vehicles,
			COALESCE(d.online_requested,FALSE) AND EXISTS(SELECT 1 FROM driver_socket_sessions s WHERE s.driver_id=p.driver_id AND s.expires_at>$1)
			AND COALESCE(l.recorded_at>$1::TIMESTAMPTZ-INTERVAL '30 seconds',FALSE) AS online_current,
			a.balance_kobo,docs.next_expiry,
			CASE WHEN a.driver_id IS NULL THEN 'missing' WHEN a.balance_kobo<0 THEN 'negative' WHEN a.balance_kobo=0 THEN 'zero' ELSE 'positive' END AS balance_band,
			CASE WHEN docs.approved_count<docs.required_count THEN 'missing' WHEN docs.next_expiry<=$1 THEN 'expired'
				WHEN docs.next_expiry<=$1::TIMESTAMPTZ+INTERVAL '30 days' THEN 'within_30_days' ELSE 'valid' END AS expiry_band
		FROM driver_profiles p JOIN users u ON u.id=p.driver_id AND u.active AND 'driver'=ANY(u.roles)
			LEFT JOIN drivers d ON d.id=p.driver_id
			LEFT JOIN driver_vehicles v ON v.driver_id=p.driver_id
			LEFT JOIN logistics_partner_profiles lp ON lp.driver_id=p.driver_id
		LEFT JOIN driver_live_locations l ON l.driver_id=p.driver_id
		LEFT JOIN driver_operating_accounts a ON a.driver_id=p.driver_id
		CROSS JOIN LATERAL (SELECT COUNT(*) AS required_count,COUNT(*) FILTER(WHERE latest.status='approved') AS approved_count,
 MIN(latest.expires_at) FILTER(WHERE latest.status='approved') AS next_expiry
 FROM (VALUES('driver_license'),('vehicle_license'),('roadworthiness'),('auto_insurance'),('hackney_permit')) required(type)
 LEFT JOIN LATERAL(SELECT status,expires_at FROM driver_documents WHERE driver_id=p.driver_id AND type=required.type ORDER BY submitted_at DESC,id DESC LIMIT 1)latest ON TRUE
 WHERE (required.type='driver_license' AND driver_vehicle_kind(p.driver_id)<>'bicycle') OR requirement_enforced(p.driver_id,required.type)) docs
	)
	SELECT driver_id::TEXT,display_name,COALESCE(phone_e164,''),COALESCE(email,''),admin_status,manual_verification_status,
		updated_at,online_market_code,online_current,balance_kobo,balance_band,next_expiry,expiry_band,
		COALESCE(make,''),COALESCE(model,''),COALESCE(plate,''),application_number,pending_vehicles,applied_at,vehicle_type,purpose,packages_status,rating_average,trip_count,completion_rate
	FROM partner_state
	WHERE ($2='all' OR admin_status=$2 OR ($2='awaiting_review' AND (admin_status='pending' OR pending_vehicles>0 OR packages_status='pending')))
	AND ($14='all' OR vehicle_type=$14)
	AND ($3::UUID IS NULL OR driver_id=$3)
	AND ($4='' OR left(lower(display_name),char_length($4))=lower($4) OR ($16 AND phone_e164=$4))
 AND ($15='' OR ($15='rating' AND rating_average>=4.8) OR ($15='completion' AND completion_rate>=90))
	AND ($5='all' OR ($5='current' AND online_current) OR ($5='not_current' AND NOT online_current))
	AND ($6='' OR online_market_code=$6)
	AND ($7='all' OR balance_band=$7)
	AND ($8='all' OR expiry_band=$8)
	AND ($9='' OR lower(make)=lower($9))
	AND ($10::TIMESTAMPTZ IS NULL OR ($13='recent' AND (updated_at,driver_id)<($10,$11::UUID)) OR ($13='oldest' AND (applied_at,driver_id)>($10,$11::UUID)) OR ($13='newest' AND (applied_at,driver_id)<($10,$11::UUID)))
	ORDER BY CASE WHEN $13='newest' THEN applied_at END DESC,CASE WHEN $13='newest' THEN driver_id END DESC,
		CASE WHEN $13='oldest' THEN applied_at END ASC,CASE WHEN $13='oldest' THEN driver_id END ASC,
		CASE WHEN $13='recent' THEN updated_at END DESC,CASE WHEN $13='recent' THEN driver_id END DESC LIMIT $12`, asOf, status, searchID, searchName, online, market, balance, expiry, vehicle, cursorTime, cursorID, limit+1, sort, vehicleType, quality, adminHasPermission(ctx, permissionDriverContact))
	if err != nil {
		reviewFailure(ctx)
		return
	}
	defer rows.Close()
	items := make([]gin.H, 0, limit+1)
	for rows.Next() {
		var id, name, phone, email, state, manual, balanceBand, expiryBand, make, model, plate, applicationNumber, kind, purpose, packages string
		var updated, applied time.Time
		var marketCode *string
		var current bool
		var pendingVehicles int
		var ratingAverage, completionRate *float64
		var tripCount int64
		var balanceKobo *int64
		var nextExpiry *time.Time
		if err := rows.Scan(&id, &name, &phone, &email, &state, &manual, &updated, &marketCode, &current, &balanceKobo, &balanceBand, &nextExpiry, &expiryBand, &make, &model, &plate, &applicationNumber, &pendingVehicles, &applied, &kind, &purpose, &packages, &ratingAverage, &tripCount, &completionRate); err != nil {
			reviewFailure(ctx)
			return
		}
		item := gin.H{"driverId": id, "displayName": name, "applicationNumber": applicationNumber, "adminStatus": state,
			"manualVerificationStatus": manual, "pendingVehicleCount": pendingVehicles, "updatedAt": updated, "appliedAt": applied, "onlineCurrent": current,
			"zone": marketCode, "balanceBand": balanceBand, "expiryBand": expiryBand, "nextDocumentExpiryAt": nextExpiry,
			"vehicle":       gin.H{"make": make, "model": model, "plate": plate},
			"ratingAverage": ratingAverage, "tripCount": tripCount, "completionRate": completionRate, "vehicleType": kind, "purpose": purpose, "packagesStatus": packages}
		if adminHasPermission(ctx, permissionDriverContact) {
			item["phone"], item["email"] = phone, email
		}
		if adminHasPermission(ctx, permissionFinanceRead) {
			item["balanceKobo"] = balanceKobo
		}
		items = append(items, item)
	}
	if rows.Err() != nil {
		reviewFailure(ctx)
		return
	}
	var next *string
	if len(items) > limit {
		items = items[:limit]
		last := items[len(items)-1]
		key := last["updatedAt"].(time.Time)
		if sort == "oldest" || sort == "newest" {
			key = last["appliedAt"].(time.Time)
		}
		value := encodeDriverTripHistoryCursor(driverTripHistoryCursor{OccurredAt: key, ID: last["driverId"].(string)})
		next = &value
	}
	if withProgress {
		// The same requirements the review page shows, per listed driver.
		for _, item := range items {
			state, err := driverstate.Read(ctx.Request.Context(), a.pool, item["driverId"].(string))
			if err != nil {
				reviewFailure(ctx)
				return
			}
			item["requirementsCompleted"], item["requirementsRequired"] = state.Completed, state.Required
		}
	}
	ctx.Header("Cache-Control", "no-store")
	ctx.Header("X-As-Of", asOf.Format(time.RFC3339Nano))
	ctx.JSON(http.StatusOK, contracts.APIResponse{Data: items, Meta: contracts.APIMeta{NextCursor: next}})
}
