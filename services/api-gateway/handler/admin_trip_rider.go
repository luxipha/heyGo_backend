package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/luxipha/heyGo_backend/shared/contracts"
)

type staffTrip struct {
	ID          string     `json:"id"`
	RiderID     string     `json:"riderId"`
	DriverID    *string    `json:"driverId"`
	RideFareID  string     `json:"rideFareId"`
	Status      string     `json:"status"`
	MarketCode  *string    `json:"marketCode"`
	FareKobo    int64      `json:"fareKobo"`
	CreatedAt   time.Time  `json:"createdAt"`
	UpdatedAt   time.Time  `json:"updatedAt"`
	StartedAt   *time.Time `json:"startedAt,omitempty"`
	CompletedAt *time.Time `json:"completedAt,omitempty"`
	CancelledAt *time.Time `json:"cancelledAt,omitempty"`
	Links       gin.H      `json:"links,omitempty"`
}

type staffRider struct {
	CompletedFareKobo *int64     `json:"completedFareKobo,omitempty"`
	TripCount         *int64     `json:"tripCount,omitempty"`
	CancelledTrips    *int64     `json:"cancelledTrips,omitempty"`
	LastTripAt        *time.Time `json:"lastTripAt,omitempty"`
	ID                string     `json:"id"`
	DisplayName       *string    `json:"displayName"`
	Active            bool       `json:"active"`
	TripRestricted    bool       `json:"tripRestricted"`
	CreatedAt         time.Time  `json:"createdAt"`
	UpdatedAt         time.Time  `json:"updatedAt"`
	AverageRating     *float64   `json:"averageRating"`
	RatingCount       *int64     `json:"ratingCount,omitempty"`
	Links             gin.H      `json:"links,omitempty"`
}

func registerAdminTripRiderRoutes(group *gin.RouterGroup, a *adminAPI) {
	group.GET("/trip-workspace", a.tripWorkspace)
	group.GET("/trip-workspace/:tripID/interstate", a.staffInterstateTrip)
	group.GET("/trip-workspace/:tripID/notes", a.tripStaffNotes)
	group.POST("/trip-workspace/:tripID/notes", a.requireCSRF, a.addTripStaffNote)
	group.GET("/trips", a.listStaffTrips)
	group.GET("/trips/:tripID/receipt", a.staffTripReceipt)
	group.GET("/trips/:tripID", a.staffTripDetail)
	group.GET("/riders", a.listStaffRiders)
	group.GET("/riders/summary", a.staffRiderSummary)
	group.GET("/riders/:riderID/notes", a.staffRiderNotes)
	group.POST("/riders/:riderID/notes", a.requireCSRF, a.createStaffRiderNote)
	group.GET("/riders/:riderID/contact", a.staffRiderContact)
	group.GET("/riders/:riderID", a.staffRiderDetail)
}

func staffPage(ctx *gin.Context) (int, any, any, bool) {
	limit, err := parseDriverTripHistoryLimit(ctx.Query("limit"))
	if err != nil {
		driverError(ctx, http.StatusBadRequest, "invalid_limit", err.Error())
		return 0, nil, nil, false
	}
	if ctx.Query("cursor") == "" {
		return limit, nil, nil, true
	}
	cursor, err := decodeDriverTripHistoryCursor(ctx.Query("cursor"))
	if err != nil {
		driverError(ctx, http.StatusBadRequest, "invalid_cursor", "Cursor is invalid")
		return 0, nil, nil, false
	}
	return limit, cursor.OccurredAt, cursor.ID, true
}

func staffTripStatus(ctx *gin.Context) (string, bool) {
	status := ctx.DefaultQuery("status", "all")
	switch status {
	case "all", "pending", "assigned", "accepted", "arrived", "started", "completed", "cancelled":
		return status, true
	default:
		driverError(ctx, http.StatusBadRequest, "invalid_status", "Trip status is invalid")
		return "", false
	}
}

const staffTripFields = `t.id::TEXT,t.rider_id::TEXT,t.assigned_driver_id::TEXT,t.ride_fare_id::TEXT,t.status,t.market_code,ROUND(f.total_fare_minor)::BIGINT,t.created_at,t.updated_at,t.started_at,t.completed_at,t.cancelled_at`
const staffTripFrom = ` FROM trips t JOIN ride_fares f ON f.id=t.ride_fare_id `

func scanStaffTrip(row pgx.Row) (staffTrip, error) {
	var item staffTrip
	err := row.Scan(&item.ID, &item.RiderID, &item.DriverID, &item.RideFareID, &item.Status, &item.MarketCode, &item.FareKobo, &item.CreatedAt, &item.UpdatedAt, &item.StartedAt, &item.CompletedAt, &item.CancelledAt)
	return item, err
}

func (a *adminAPI) listStaffTrips(ctx *gin.Context) {
	status, ok := staffTripStatus(ctx)
	if !ok {
		return
	}
	var riderID, driverID any
	if raw := ctx.Query("riderId"); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			driverError(ctx, http.StatusBadRequest, "invalid_rider_id", "Valid rider ID is required")
			return
		}
		riderID = id
	}
	if raw := ctx.Query("driverId"); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			driverError(ctx, http.StatusBadRequest, "invalid_driver_id", "Valid driver ID is required")
			return
		}
		driverID = id
	}
	limit, at, id, ok := staffPage(ctx)
	if !ok {
		return
	}
	rows, err := a.pool.Query(ctx.Request.Context(), `SELECT `+staffTripFields+staffTripFrom+`WHERE ($1='all' OR t.status=$1) AND ($2::TIMESTAMPTZ IS NULL OR (t.created_at,t.id)<($2,$3::UUID)) AND ($5::UUID IS NULL OR t.rider_id=$5) AND ($6::UUID IS NULL OR t.assigned_driver_id=$6) ORDER BY t.created_at DESC,t.id DESC LIMIT $4`, status, at, id, limit+1, riderID, driverID)
	if err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "trips_unavailable", "Trips are unavailable")
		return
	}
	defer rows.Close()
	items := make([]staffTrip, 0, limit+1)
	for rows.Next() {
		item, err := scanStaffTrip(rows)
		if err != nil {
			driverError(ctx, http.StatusServiceUnavailable, "trips_unavailable", "Trips are unavailable")
			return
		}
		items = append(items, item)
	}
	if rows.Err() != nil {
		driverError(ctx, http.StatusServiceUnavailable, "trips_unavailable", "Trips are unavailable")
		return
	}
	var next *string
	if len(items) > limit {
		items = items[:limit]
		encoded := encodeDriverTripHistoryCursor(driverTripHistoryCursor{OccurredAt: items[len(items)-1].CreatedAt, ID: items[len(items)-1].ID})
		next = &encoded
	}
	ctx.JSON(http.StatusOK, contracts.APIResponse{Data: items, Meta: contracts.APIMeta{NextCursor: next}})
}

func (a *adminAPI) staffTripDetail(ctx *gin.Context) {
	id, err := uuid.Parse(ctx.Param("tripID"))
	if err != nil {
		driverError(ctx, http.StatusBadRequest, "invalid_trip_id", "Valid trip ID is required")
		return
	}
	item, err := scanStaffTrip(a.pool.QueryRow(ctx.Request.Context(), `SELECT `+staffTripFields+staffTripFrom+`WHERE t.id=$1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		driverError(ctx, http.StatusNotFound, "trip_not_found", "Trip was not found")
		return
	}
	if err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "trips_unavailable", "Trip is unavailable")
		return
	}
	detail, err := a.staffTripLinks(ctx, id)
	if err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "trips_unavailable", "Trip links are unavailable")
		return
	}
	item.Links = detail
	ctx.JSON(http.StatusOK, contracts.APIResponse{Data: item})
}

func (a *adminAPI) listStaffRiders(ctx *gin.Context) {
	ctx.Header("Cache-Control", "no-store")
	// Search uses saved names or exact internal IDs. Contact lookup needs a separate
	// permission and explicit product decision.
	var searchID any
	if raw := strings.TrimSpace(ctx.Query("q")); raw != "" {
		if len(raw) < 2 || len(raw) > 160 {
			driverError(ctx, 400, "invalid_search", "Enter at least two characters or a complete ID")
			return
		}
		searchID = raw
	}

	filters, ok := parseStaffRiderFilters(ctx)
	if !ok {
		return
	}
	limit, at, id, ok := staffPage(ctx)
	if !ok {
		return
	}
	rows, err := a.pool.Query(ctx.Request.Context(), `SELECT u.id::TEXT,u.active,u.rider_trip_restricted,u.created_at,u.updated_at,NULLIF(BTRIM(p.display_name),''),CASE WHEN $11 THEN (SELECT COUNT(*) FROM trips t WHERE t.rider_id=u.id) END,CASE WHEN $11 THEN (SELECT COUNT(*) FROM trips t WHERE t.rider_id=u.id AND t.status='cancelled') END,CASE WHEN $11 THEN (SELECT MAX(t.created_at) FROM trips t WHERE t.rider_id=u.id) END,CASE WHEN $11 THEN (SELECT COALESCE(SUM(ROUND(f.total_fare_minor)),0)::BIGINT FROM trips t JOIN ride_fares f ON f.id=t.ride_fare_id WHERE t.rider_id=u.id AND t.status='completed') END FROM users u LEFT JOIN rider_profiles p ON p.rider_id=u.id WHERE `+staffRiderWhere+` AND ($1::TIMESTAMPTZ IS NULL OR (u.created_at,u.id)<($1,$2::UUID)) ORDER BY u.created_at DESC,u.id DESC LIMIT $3`, at, id, limit+1, searchID, filters.status, filters.since, filters.market, filters.minimum, filters.maximum, filters.support, adminHasPermission(ctx, permissionTripRead))
	if err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "riders_unavailable", "Riders are unavailable")
		return
	}
	defer rows.Close()
	items := make([]staffRider, 0, limit+1)
	for rows.Next() {
		var item staffRider
		if rows.Scan(&item.ID, &item.Active, &item.TripRestricted, &item.CreatedAt, &item.UpdatedAt, &item.DisplayName, &item.TripCount, &item.CancelledTrips, &item.LastTripAt, &item.CompletedFareKobo) != nil {
			driverError(ctx, http.StatusServiceUnavailable, "riders_unavailable", "Riders are unavailable")
			return
		}
		items = append(items, item)
	}
	if rows.Err() != nil {
		driverError(ctx, http.StatusServiceUnavailable, "riders_unavailable", "Riders are unavailable")
		return
	}
	var next *string
	if len(items) > limit {
		items = items[:limit]
		encoded := encodeDriverTripHistoryCursor(driverTripHistoryCursor{OccurredAt: items[len(items)-1].CreatedAt, ID: items[len(items)-1].ID})
		next = &encoded
	}
	ctx.JSON(http.StatusOK, contracts.APIResponse{Data: items, Meta: contracts.APIMeta{NextCursor: next}})
}

func (a *adminAPI) staffRiderDetail(ctx *gin.Context) {
	ctx.Header("Cache-Control", "no-store")
	id, err := uuid.Parse(ctx.Param("riderID"))
	if err != nil {
		driverError(ctx, http.StatusBadRequest, "invalid_rider_id", "Valid rider ID is required")
		return
	}
	var item staffRider
	err = a.pool.QueryRow(ctx.Request.Context(), `SELECT u.id::TEXT,u.active,u.rider_trip_restricted,u.created_at,u.updated_at,NULLIF(BTRIM(p.display_name),'') FROM users u LEFT JOIN rider_profiles p ON p.rider_id=u.id WHERE u.id=$1 AND u.roles @> ARRAY['rider']::TEXT[]`, id).Scan(&item.ID, &item.Active, &item.TripRestricted, &item.CreatedAt, &item.UpdatedAt, &item.DisplayName)
	if errors.Is(err, pgx.ErrNoRows) {
		driverError(ctx, http.StatusNotFound, "rider_not_found", "Rider was not found")
		return
	}
	if err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "riders_unavailable", "Rider is unavailable")
		return
	}
	if adminHasPermission(ctx, permissionTripRead) {
		average, count, ratingErr := a.staffRiderRating(ctx.Request.Context(), id)
		if ratingErr != nil {
			driverError(ctx, http.StatusServiceUnavailable, "riders_unavailable", "Rider rating is unavailable")
			return
		}
		item.AverageRating, item.RatingCount = average, &count
	}
	detail, err := a.staffRiderLinks(ctx, id)
	if err != nil {
		driverError(ctx, http.StatusServiceUnavailable, "riders_unavailable", "Rider links are unavailable")
		return
	}
	item.Links = detail
	ctx.JSON(http.StatusOK, contracts.APIResponse{Data: item})
}

// Matches the Driver trip rating population: this Rider rated by the assigned Partner.
func (a *adminAPI) staffRiderRating(ctx context.Context, id uuid.UUID) (*float64, int64, error) {
	var average *float64
	var count int64
	err := a.pool.QueryRow(ctx, `SELECT ROUND(AVG(r.rating)::NUMERIC,1)::DOUBLE PRECISION,COUNT(*)::BIGINT FROM trip_ratings r JOIN trips t ON t.id=r.trip_id WHERE t.rider_id=$1 AND r.subject_id=$1 AND r.actor_id=t.assigned_driver_id`, id).Scan(&average, &count)
	return average, count, err
}
