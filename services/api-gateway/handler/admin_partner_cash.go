package handler

import (
	"encoding/json"
	"github.com/gin-gonic/gin"
	"github.com/luxipha/heyGo_backend/shared/contracts"
	"net/http"
	"time"
)

// Cash earnings are direct settlement assertions, not completion accruals or
// operating-account credits. No-show debt collected for someone else is excluded.
func (a *adminAPI) partnerCashEarnings(c *gin.Context) {
	if !adminHasPermission(c, permissionFinanceRead) {
		driverError(c, 403, "permission_denied", "Finance read permission is required")
		return
	}
	id, ok := reviewDriverID(c)
	if !ok {
		return
	}
	asOf := time.Now().UTC()
	var exists bool
	if err := a.pool.QueryRow(c.Request.Context(), `SELECT EXISTS(SELECT 1 FROM driver_profiles WHERE driver_id=$1::uuid)`, id).Scan(&exists); err != nil {
		reviewFailure(c)
		return
	}
	if !exists {
		driverError(c, 404, "driver_not_found", "Partner was not found")
		return
	}
	rows, err := a.pool.Query(c.Request.Context(), `WITH records AS (
 SELECT t.id,t.completed_at,s.resolved_at,ROUND(f.total_fare_minor)::bigint AS quoted_fare,s.status,s.collection_method,
 GREATEST(s.expected_amount_kobo-s.no_show_debt_kobo,0) AS collected_fare,s.no_show_debt_kobo AS debt
 FROM trips t JOIN ride_fares f ON f.id=t.ride_fare_id LEFT JOIN trip_settlements s ON s.trip_id=t.id AND s.driver_id=t.assigned_driver_id
 WHERE t.assigned_driver_id=$1::uuid AND NOT EXISTS(SELECT 1 FROM logistics_trip_requirements delivery WHERE delivery.trip_id=t.id) AND t.status='completed' AND t.completed_at<=$2 AND (t.completed_at>=$2::timestamptz-INTERVAL '30 days' OR s.resolved_at BETWEEN $2::timestamptz-INTERVAL '30 days' AND $2))
 SELECT days,COUNT(r.id) FILTER(WHERE r.completed_at>=$2::timestamptz-make_interval(days=>days)),COALESCE(SUM(r.quoted_fare) FILTER(WHERE r.completed_at>=$2::timestamptz-make_interval(days=>days)),0)::bigint,
 COUNT(r.id) FILTER(WHERE r.status='confirmed' AND r.collection_method='direct' AND r.resolved_at BETWEEN $2::timestamptz-make_interval(days=>days) AND $2),
 COALESCE(SUM(r.collected_fare) FILTER(WHERE r.status='confirmed' AND r.collection_method='direct' AND r.resolved_at BETWEEN $2::timestamptz-make_interval(days=>days) AND $2),0)::bigint,
 COALESCE(SUM(r.debt) FILTER(WHERE r.status='confirmed' AND r.collection_method='direct' AND r.resolved_at BETWEEN $2::timestamptz-make_interval(days=>days) AND $2),0)::bigint,
 COUNT(r.id) FILTER(WHERE r.status='pending' AND r.completed_at>=$2::timestamptz-make_interval(days=>days)),COUNT(r.id) FILTER(WHERE r.status='disputed' AND r.completed_at>=$2::timestamptz-make_interval(days=>days)),COUNT(r.id) FILTER(WHERE r.status IS NULL AND r.completed_at>=$2::timestamptz-make_interval(days=>days)),
 COUNT(r.id) FILTER(WHERE r.collection_method='monnify' AND r.completed_at>=$2::timestamptz-make_interval(days=>days))
 FROM (VALUES(1),(7),(30)) windows(days) LEFT JOIN records r ON (r.completed_at>=$2::timestamptz-make_interval(days=>days) OR r.resolved_at BETWEEN $2::timestamptz-make_interval(days=>days) AND $2)
 GROUP BY days ORDER BY days`, id, asOf)
	if err != nil {
		reviewFailure(c)
		return
	}
	defer rows.Close()
	windows := []gin.H{}
	for rows.Next() {
		var days int
		var completed, fare, confirmed, collected, debt, pending, disputed, missing, provider int64
		if rows.Scan(&days, &completed, &fare, &confirmed, &collected, &debt, &pending, &disputed, &missing, &provider) != nil {
			reviewFailure(c)
			return
		}
		windows = append(windows, gin.H{"days": days, "completedTrips": completed, "completedFareKobo": fare, "confirmedTrips": confirmed, "collectedFareKobo": collected, "collectedDebtKobo": debt, "pendingTrips": pending, "disputedTrips": disputed, "unrecordedTrips": missing, "providerTrips": provider})
	}
	if rows.Err() != nil {
		reviewFailure(c)
		return
	}
	rows.Close()
	var recent []byte
	err = a.pool.QueryRow(c.Request.Context(), `SELECT COALESCE(jsonb_agg(x ORDER BY x."completedAt" DESC,x."tripId" DESC),'[]'::jsonb) FROM (
 SELECT t.id AS "tripId",t.completed_at AS "completedAt",ROUND(f.total_fare_minor)::bigint AS "fareKobo",COALESCE(s.status,'unrecorded') AS status,s.collection_method AS "collectionMethod",s.resolved_at AS "confirmedAt",
 CASE WHEN s.status='confirmed' AND s.collection_method='direct' THEN GREATEST(s.expected_amount_kobo-s.no_show_debt_kobo,0) ELSE NULL END AS "collectedFareKobo"
 FROM trips t JOIN ride_fares f ON f.id=t.ride_fare_id LEFT JOIN trip_settlements s ON s.trip_id=t.id AND s.driver_id=t.assigned_driver_id
 WHERE t.assigned_driver_id=$1::uuid AND NOT EXISTS(SELECT 1 FROM logistics_trip_requirements delivery WHERE delivery.trip_id=t.id) AND t.status='completed' AND (t.completed_at>=$2::timestamptz-INTERVAL '30 days' OR s.resolved_at BETWEEN $2::timestamptz-INTERVAL '30 days' AND $2) AND t.completed_at<=$2
 ORDER BY t.completed_at DESC,t.id DESC LIMIT 20)x`, id, asOf).Scan(&recent)
	if err != nil {
		reviewFailure(c)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, contracts.APIResponse{Data: gin.H{"driverId": id, "asOf": asOf, "basis": "confirmation_time", "currency": "NGN", "windows": windows, "recent": json.RawMessage(recent)}})
}
