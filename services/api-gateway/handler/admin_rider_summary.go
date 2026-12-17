package handler

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/luxipha/heyGo_backend/shared/contracts"
	"strings"
)

// Shared by list and summary so filters never apply only to a loaded page.
const staffRiderWhere = `u.roles @> ARRAY['rider']::TEXT[]
 AND ($4::TEXT IS NULL OR u.id::TEXT=$4 OR EXISTS(SELECT 1 FROM trips t WHERE t.id::TEXT=$4 AND t.rider_id=u.id) OR EXISTS(SELECT 1 FROM support_cases c WHERE c.id::TEXT=$4 AND c.opened_by=u.id AND c.audience='rider') OR EXISTS(SELECT 1 FROM rider_profiles p WHERE p.rider_id=u.id AND p.display_name ILIKE '%'||$4||'%'))
 AND ($5='all' OR ($5='unnamed' AND NOT EXISTS(SELECT 1 FROM rider_profiles p WHERE p.rider_id=u.id AND NULLIF(BTRIM(p.display_name),'') IS NOT NULL)) OR ($5='active' AND u.active AND NOT u.rider_trip_restricted) OR ($5='restricted' AND u.rider_trip_restricted) OR ($5='inactive' AND NOT u.active AND NOT u.rider_trip_restricted))
 AND ($6::TIMESTAMPTZ IS NULL OR u.created_at >= $6)
 AND ($7='' OR EXISTS(SELECT 1 FROM trips t WHERE t.rider_id=u.id AND t.market_code=$7))
 AND ($8::INT IS NULL OR (SELECT COUNT(*) FROM trips t WHERE t.rider_id=u.id)>=$8)
 AND ($9::INT IS NULL OR (SELECT COUNT(*) FROM trips t WHERE t.rider_id=u.id)<=$9)
 AND (NOT $10::BOOLEAN OR EXISTS(SELECT 1 FROM support_cases c WHERE c.opened_by=u.id AND c.audience='rider' AND c.status NOT IN ('resolved','closed')))`

type staffRiderFilters struct {
	status           string
	since            *time.Time
	market           string
	minimum, maximum *int
	support          bool
}

func parseStaffRiderFilters(c *gin.Context) (staffRiderFilters, bool) {
	f := staffRiderFilters{status: c.DefaultQuery("status", "all"), market: c.Query("marketCode"), support: c.Query("openSupport") == "true"}
	if f.status != "unnamed" && f.status != "all" && f.status != "active" && f.status != "restricted" && f.status != "inactive" {
		driverError(c, 400, "invalid_status", "Choose a supported account status")
		return f, false
	}
	if value := c.Query("createdSince"); value != "" {
		at, err := time.Parse(time.RFC3339, value)
		if err != nil {
			driverError(c, 400, "invalid_date", "Use an RFC3339 signup date")
			return f, false
		}
		f.since = &at
	}
	for name, target := range map[string]**int{"minTrips": &f.minimum, "maxTrips": &f.maximum} {
		if raw := c.Query(name); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 0 {
				driverError(c, 400, "invalid_trip_count", "Trip count must be a non-negative integer")
				return f, false
			}
			*target = &n
		}
	}
	if f.minimum != nil && f.maximum != nil && *f.minimum > *f.maximum {
		driverError(c, 400, "invalid_trip_count", "Maximum trips must be at least minimum trips")
		return f, false
	}
	if (f.market != "" || f.minimum != nil || f.maximum != nil) && !adminHasPermission(c, permissionTripRead) {
		driverError(c, 403, "admin_permission_denied", "Trip access is required for trip filters")
		return f, false
	}
	if f.support && !adminHasPermission(c, permissionSupportRead) {
		driverError(c, 403, "admin_permission_denied", "Support access is required for case filters")
		return f, false
	}
	return f, true
}
func (a *adminAPI) staffRiderSummary(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	f, ok := parseStaffRiderFilters(c)
	if !ok {
		return
	}
	var search any
	if raw := strings.TrimSpace(c.Query("q")); raw != "" {
		if len(raw) < 2 || len(raw) > 160 {
			driverError(c, 400, "invalid_search", "Enter at least two characters or a complete ID")
			return
		}
		search = raw
	}

	// Null cursor placeholders keep the shared predicate identical to the list query.
	var total, active, restricted, inactive, newRiders, unnamed int64
	err := a.pool.QueryRow(c.Request.Context(), `WITH selected AS (SELECT u.* FROM users u WHERE `+staffRiderWhere+` AND ($1::TIMESTAMPTZ IS NULL) AND ($2::UUID IS NULL) AND $3::INT=0)
 SELECT COUNT(*),COUNT(*) FILTER(WHERE active AND NOT rider_trip_restricted),COUNT(*) FILTER(WHERE rider_trip_restricted),COUNT(*) FILTER(WHERE NOT active AND NOT rider_trip_restricted),COUNT(*) FILTER(WHERE created_at>=NOW()-INTERVAL '7 days'),COUNT(*) FILTER(WHERE NOT EXISTS(SELECT 1 FROM rider_profiles p WHERE p.rider_id=selected.id AND NULLIF(BTRIM(p.display_name),'') IS NOT NULL)) FROM selected`, nil, nil, 0, search, f.status, f.since, f.market, f.minimum, f.maximum, f.support).Scan(&total, &active, &restricted, &inactive, &newRiders, &unnamed)
	if err != nil {
		driverError(c, 503, "riders_unavailable", "Rider summary is unavailable")
		return
	}
	data := gin.H{"unnamed": unnamed, "total": total, "active": active, "restricted": restricted, "inactive": inactive, "newLast7Days": newRiders, "asOf": time.Now().UTC()}
	if adminHasPermission(c, permissionTripRead) {
		var trips, completed, cancelled int64
		err = a.pool.QueryRow(c.Request.Context(), `WITH selected AS (SELECT u.id FROM users u WHERE `+staffRiderWhere+` AND ($1::TIMESTAMPTZ IS NULL) AND ($2::UUID IS NULL) AND $3::INT=0) SELECT COUNT(*),COUNT(*) FILTER(WHERE t.status='completed'),COUNT(*) FILTER(WHERE t.status='cancelled') FROM trips t JOIN selected s ON s.id=t.rider_id`, nil, nil, 0, search, f.status, f.since, f.market, f.minimum, f.maximum, f.support).Scan(&trips, &completed, &cancelled)
		if err != nil {
			driverError(c, 503, "riders_unavailable", "Rider trip summary is unavailable")
			return
		}
		data["trips"] = trips
		data["completedTrips"] = completed
		data["cancelledTrips"] = cancelled
	}
	c.JSON(http.StatusOK, contracts.APIResponse{Data: data})
}
