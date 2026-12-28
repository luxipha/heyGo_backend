package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	gatewayauth "github.com/luxipha/heyGo_backend/services/api-gateway/auth"
	"github.com/luxipha/heyGo_backend/shared/contracts"
	"github.com/luxipha/heyGo_backend/shared/driverstate"
	"github.com/luxipha/heyGo_backend/shared/geo"
	"github.com/luxipha/heyGo_backend/shared/storage"
	"github.com/luxipha/heyGo_backend/shared/tripstate"
)

type riderHomeDB interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}
type riderHomeAPI struct {
	pool   riderHomeDB
	router geo.RouteService
	files  storage.ObjectStore
}

type riderTripSnapshot struct {
	BookingReference    string              `json:"bookingReference"`
	VehiclePhoto        gin.H               `json:"vehiclePhoto"`
	OfferDiscountKobo   int64               `json:"offerDiscountKobo"`
	DestinationETA      riderDestinationETA `json:"destinationEta"`
	ScheduledBookingID  *string             `json:"scheduledBookingId"`
	ScheduledPickupAt   *time.Time          `json:"scheduledPickupAt"`
	GoCoinsEarned       int64               `json:"goCoinsEarned"`
	GoCoinsPromised     int64               `json:"goCoinsPromised"`
	RidePreferences     json.RawMessage     `json:"ridePreferences"`
	PreferencesRevision int64               `json:"preferencesRevision"`
	GuestName           string              `json:"guestName"`
	GuestPhone          string              `json:"guestPhone"`
	PickupNote          string              `json:"pickupNote"`
	Stops               json.RawMessage     `json:"stops"`
	RouteRevision       int64               `json:"routeRevision"`
	ID                  string              `json:"id"`
	Status              string              `json:"status"`
	Version             int64               `json:"version"`
	PackageSlug         string              `json:"packageSlug"`
	PackageName         string              `json:"packageName"`
	FareKobo            int64               `json:"fareKobo"`
	NoShowDebtKobo      int64               `json:"noShowDebtKobo"`
	AmountDueKobo       int64               `json:"amountDueKobo"`
	RideCreditKobo      int64               `json:"rideCreditKobo"`
	Currency            string              `json:"currency"`
	Route               json.RawMessage     `json:"route"`
	Pickup              json.RawMessage     `json:"pickup"`
	Destination         json.RawMessage     `json:"destination"`
	PickupPlace         json.RawMessage     `json:"pickupPlace"`
	DestinationPlace    json.RawMessage     `json:"destinationPlace"`

	MatchingDeadline *time.Time      `json:"matchingDeadline"`
	MatchingOutcome  *string         `json:"matchingOutcome"`
	Assignment       json.RawMessage `json:"assignment"`

	Driver             json.RawMessage `json:"driver"`
	SettlementStatus   *string         `json:"settlementStatus"`
	CreatedAt          time.Time       `json:"createdAt"`
	UpdatedAt          time.Time       `json:"updatedAt"`
	ArrivedAt          *time.Time      `json:"arrivedAt"`
	StartedAt          *time.Time      `json:"startedAt"`
	CompletedAt        *time.Time      `json:"completedAt"`
	CancelledAt        *time.Time      `json:"cancelledAt"`
	CancellationReason *string         `json:"cancellationReason"`
	CancellationActor  *string         `json:"cancellationActor"`
}

func registerRiderHomeRoutes(authenticated *gin.RouterGroup, pool *pgxpool.Pool, stores ...storage.ObjectStore) {
	a := &riderHomeAPI{}
	if len(stores) > 0 {
		a.files = stores[0]
	}
	if pool != nil {
		a.pool = pool
	}
	rider := authenticated.Group("/rider", gatewayauth.RequireRole("rider"))
	rider.GET("/trips/active", a.activeTrip)
	rider.GET("/emergency-contacts", a.emergencyContacts)
	rider.GET("/trips/:tripID", a.tripDetail)
	rider.GET("/trips/:tripID/driver-contact", a.driverContact)
	rider.GET("/availability", a.availability)
	rider.GET("/fares/:fareID/trip", a.fareTrip)
}

// Recover unfinished transport. Completed settlement is available in Activity.
// Driver assertions are exposed as settlement status, never provider payment proof.
func (a *riderHomeAPI) readTrip(ctx *gin.Context, id string, active bool) (*riderTripSnapshot, error) {
	if a.pool == nil {
		return nil, errors.New("database unavailable")
	}
	user, _ := gatewayauth.CurrentUser(ctx)
	where := `t.id=$2::UUID`
	args := []any{user.ID, id}
	if active {
		where = tripstate.RiderRecoverableSQL
		args = args[:1]
	}
	var t riderTripSnapshot
	err := a.pool.QueryRow(ctx.Request.Context(), `SELECT t.booking_reference,t.id::TEXT,t.status,t.version,f.package_slug,COALESCE((SELECT name FROM ride_categories WHERE slug=f.package_slug),''),
 ROUND(f.total_fare_minor)::BIGINT,t.no_show_debt_kobo,ROUND(f.total_fare_minor)::BIGINT+t.no_show_debt_kobo-t.ride_credit_kobo-CASE WHEN t.status='completed' THEN 0 ELSE LEAST(t.offer_discount_kobo,ROUND(f.total_fare_minor)::bigint) END,t.ride_credit_kobo,f.route,f.pickup_metadata,f.destination_metadata,t.matching_deadline,t.matching_outcome,
 (SELECT jsonb_build_object('id',a.trip_id::TEXT||':'||a.attempt::TEXT,'attempt',a.attempt,'status',a.status,'expiresAt',a.expires_at,'pickupEtaSeconds',NULL,'pickupEtaStatus','unavailable','vehicle',CASE WHEN a.status='accepted' THEN COALESCE(t.accepted_vehicle_snapshot,jsonb_build_object('vehicleId',v.id,'make',v.make,'model',v.model,'color',v.color,'plate',v.plate,'packageSlug',v.package_slug)) WHEN a.status='completed' THEN t.accepted_vehicle_snapshot ELSE NULL END) FROM driver_assignments a LEFT JOIN driver_vehicles v ON v.driver_id=a.driver_id WHERE a.trip_id=t.id AND a.driver_id=t.assigned_driver_id AND (a.status IN ('offered','accepted') OR (t.status='completed' AND a.status='completed')) ORDER BY a.attempt DESC LIMIT 1),
 CASE WHEN f.pickup IS NULL THEN 'null'::jsonb ELSE jsonb_build_object('latitude',ST_Y(f.pickup::geometry),'longitude',ST_X(f.pickup::geometry)) END,
 CASE WHEN f.destination IS NULL THEN 'null'::jsonb ELSE jsonb_build_object('latitude',ST_Y(f.destination::geometry),'longitude',ST_X(f.destination::geometry)) END,
 CASE WHEN t.status IN ('accepted','arrived','started','completed') AND d.id IS NOT NULL
 THEN jsonb_build_object('id',d.id,'name',COALESCE(NULLIF(BTRIM(d.name),''),
 (SELECT NULLIF(BTRIM(CONCAT_WS(' ',ip.first_name,ip.last_name)),'') FROM driver_identity_profiles ip JOIN driver_profiles p ON p.driver_id=ip.driver_id WHERE ip.driver_id=d.id AND p.manual_verification_status='approved'),
 (SELECT NULLIF(BTRIM(p.display_name),'') FROM driver_profiles p WHERE p.driver_id=d.id),''),'profilePic',d.profile_pic,'carPlate',COALESCE(t.accepted_vehicle_snapshot->>'plate',d.car_plate),
 'verified',COALESCE((SELECT eligible_to_drive FROM driver_eligibility WHERE driver_id=d.id),FALSE),
 'joinedAt',d.created_at,'joinedAtBasis','driver_registration',
 'ratingAverage',(SELECT ROUND(AVG(r.rating),2) FROM trip_ratings r JOIN trips rated ON rated.id=r.trip_id WHERE r.subject_id=d.id AND r.actor_id=rated.rider_id AND rated.assigned_driver_id=d.id AND rated.status='completed'),
 'ratingCount',(SELECT COUNT(*) FROM trip_ratings r JOIN trips rated ON rated.id=r.trip_id WHERE r.subject_id=d.id AND r.actor_id=rated.rider_id AND rated.assigned_driver_id=d.id AND rated.status='completed'),
 'location',CASE WHEN t.status IN ('accepted','arrived','started') AND l.recorded_at>=NOW()-INTERVAL '2 minutes' THEN jsonb_build_object('latitude',ST_Y(l.location::geometry),'longitude',ST_X(l.location::geometry),'recordedAt',l.recorded_at) ELSE NULL END)
 ELSE 'null'::jsonb END,s.status,t.created_at,t.updated_at,t.arrived_at,t.started_at,t.completed_at,t.cancelled_at,t.cancellation_reason,
 CASE WHEN t.status<>'cancelled' THEN NULL WHEN t.cancellation_actor_id=t.rider_id THEN 'rider' WHEN t.cancellation_actor_id=t.assigned_driver_id THEN 'driver' WHEN t.cancellation_actor_id IS NULL THEN 'system' ELSE 'unknown' END,t.ride_preferences,t.preferences_revision,t.guest_name,t.guest_phone,t.pickup_note,t.stops,t.route_revision,LEAST(t.offer_discount_kobo,ROUND(f.total_fare_minor)::bigint)
 FROM trips t JOIN ride_fares f ON f.id=t.ride_fare_id
 LEFT JOIN drivers d ON d.id=t.assigned_driver_id
 LEFT JOIN driver_live_locations l ON l.driver_id=d.id
 LEFT JOIN trip_settlements s ON s.trip_id=t.id
 WHERE t.rider_id=$1::UUID AND `+where+` ORDER BY t.created_at DESC,t.id DESC LIMIT 1`, args...).Scan(
		&t.BookingReference, &t.ID, &t.Status, &t.Version, &t.PackageSlug, &t.PackageName, &t.FareKobo, &t.NoShowDebtKobo, &t.AmountDueKobo, &t.RideCreditKobo, &t.Route, &t.PickupPlace, &t.DestinationPlace, &t.MatchingDeadline, &t.MatchingOutcome, &t.Assignment, &t.Pickup, &t.Destination, &t.Driver, &t.SettlementStatus, &t.CreatedAt, &t.UpdatedAt, &t.ArrivedAt, &t.StartedAt, &t.CompletedAt, &t.CancelledAt, &t.CancellationReason, &t.CancellationActor, &t.RidePreferences, &t.PreferencesRevision, &t.GuestName, &t.GuestPhone, &t.PickupNote, &t.Stops, &t.RouteRevision, &t.OfferDiscountKobo)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t.Currency = "NGN"
	// Only active pickup/in-trip reads incur routing; terminal history does not.
	router := a.router
	if pool, ok := a.pool.(*pgxpool.Pool); ok {
		if router == nil {
			router = geo.DatabaseRoutes{Pool: pool}
		}
		if err := pool.QueryRow(ctx.Request.Context(), `SELECT (SELECT id::text FROM scheduled_rides WHERE trip_id=$1::uuid),(SELECT pickup_at FROM scheduled_rides WHERE trip_id=$1::uuid)`, t.ID).Scan(&t.ScheduledBookingID, &t.ScheduledPickupAt); err != nil {
			return nil, err
		}
		if err := pool.QueryRow(ctx.Request.Context(), `SELECT t.gocoin_earn_coins,COALESCE((SELECT delta FROM gocoin_entries WHERE trip_id=t.id AND kind='ride_reward'),0) FROM trips t WHERE t.id=$1::uuid AND t.rider_id=$2::uuid`, t.ID, user.ID).Scan(&t.GoCoinsPromised, &t.GoCoinsEarned); err != nil {
			return nil, err
		}
		enrichAssignedPickupETA(ctx.Request.Context(), a.pool, router, &t)
	}
	enrichDestinationETA(ctx.Request.Context(), a.pool, router, &t)
	t.VehiclePhoto = a.tripVehiclePhoto(ctx, t.ID)
	return &t, nil
}
func (a *riderHomeAPI) activeTrip(ctx *gin.Context) {
	if a.pool == nil {
		driverError(ctx, 503, "trip_unavailable", "Your current trip is unavailable")
		return
	}
	user, _ := gatewayauth.CurrentUser(ctx)
	// Tail first, then snapshot: concurrent changes may be replayed twice, but
	// events committed between these reads cannot be skipped by subscription.
	var cursor int64
	if err := a.pool.QueryRow(ctx.Request.Context(), `SELECT COALESCE(MAX(id),0) FROM user_events WHERE recipient_id=$1::UUID`, user.ID).Scan(&cursor); err != nil {
		driverError(ctx, 503, "trip_unavailable", "Your current trip is unavailable")
		return
	}

	t, err := a.readTrip(ctx, "", true)
	if err != nil {
		driverError(ctx, 503, "trip_unavailable", "Your current trip is unavailable")
		return
	}
	ctx.Header("Cache-Control", "private, no-store")
	ctx.JSON(200, contracts.APIResponse{Data: gin.H{"trip": t, "afterEventId": fmt.Sprintf("evt_%d", cursor)}})
}
func (a *riderHomeAPI) tripDetail(ctx *gin.Context) {
	id := ctx.Param("tripID")
	if _, err := uuid.Parse(id); err != nil {
		driverError(ctx, 400, "invalid_trip_id", "Valid trip ID is required")
		return
	}
	t, err := a.readTrip(ctx, id, false)
	if err != nil {
		driverError(ctx, 503, "trip_unavailable", "Trip is unavailable")
		return
	}
	if t == nil {
		driverError(ctx, 404, "trip_not_found", "Trip was not found")
		return
	}
	ctx.Header("Cache-Control", "private, no-store")
	ctx.JSON(200, contracts.APIResponse{Data: t})
}
func (a *riderHomeAPI) availability(ctx *gin.Context) {
	lat, errLat := strconv.ParseFloat(ctx.Query("latitude"), 64)
	lng, errLng := strconv.ParseFloat(ctx.Query("longitude"), 64)
	// packageSlug is optional: without it Home counts drivers available for
	// any active ride type in the market (ride types are Admin-configured).
	slug := ctx.Query("packageSlug")
	if errLat != nil || errLng != nil || !validCoordinate(lat, lng) {
		driverError(ctx, 400, "invalid_availability_query", "Coordinates are required")
		return
	}
	if a.pool == nil {
		driverError(ctx, 503, "availability_unavailable", "Nearby availability is unavailable")
		return
	}
	var market *string
	err := a.pool.QueryRow(ctx.Request.Context(), `SELECT driver_market_at(ST_SetSRID(ST_MakePoint($1,$2),4326)::geography)`, lng, lat).Scan(&market)
	if err != nil {
		driverError(ctx, 503, "availability_unavailable", "Nearby availability is unavailable")
		return
	}
	if market == nil || *market == "" {
		driverError(ctx, 409, "market_unavailable", "Pickup is outside an unambiguous active service market")
		return
	}
	activeRates := `SELECT r.package_slug FROM pricing_package_rates r JOIN pricing_versions v ON v.id=r.pricing_id WHERE v.market_code=$1 AND v.status='approved' AND v.effective_from<=NOW() AND (v.effective_until IS NULL OR v.effective_until>NOW()) AND EXISTS(SELECT 1 FROM ride_categories c WHERE c.slug=r.package_slug AND c.status='active')`
	if slug == "" {
		var count int64
		err = a.pool.QueryRow(ctx.Request.Context(), `SELECT COUNT(DISTINCT d.id) FROM drivers d JOIN driver_eligibility e ON e.driver_id=d.id JOIN driver_live_locations l ON l.driver_id=d.id JOIN (`+activeRates+`) pk ON TRUE WHERE `+driverstate.AvailabilityPredicate("$1", "pk.package_slug", "ST_SetSRID(ST_MakePoint($3,$2),4326)::geography", "$4"), *market, lat, lng, driverstate.MatchingRadiusMeters).Scan(&count)
		if err != nil {
			driverError(ctx, 503, "availability_unavailable", "Nearby availability is unavailable")
			return
		}
		ctx.JSON(http.StatusOK, contracts.APIResponse{Data: gin.H{"count": count, "packageSlug": nil, "marketCode": *market, "radiusMeters": driverstate.MatchingRadiusMeters, "observedAt": time.Now().UTC(), "locationFreshnessSeconds": 1800}})
		return
	}
	var validPackage bool
	err = a.pool.QueryRow(ctx.Request.Context(), `SELECT COUNT(*)=1 FROM pricing_package_rates r JOIN pricing_versions v ON v.id=r.pricing_id WHERE v.market_code=$1 AND v.status='approved' AND v.effective_from<=NOW() AND (v.effective_until IS NULL OR v.effective_until>NOW()) AND r.package_slug=$2 AND EXISTS(SELECT 1 FROM ride_categories c WHERE c.slug=r.package_slug AND c.status='active')`, *market, slug).Scan(&validPackage)
	if err != nil {
		driverError(ctx, 503, "availability_unavailable", "Nearby availability is unavailable")
		return
	}
	if !validPackage {
		driverError(ctx, 400, "package_unavailable", "Package is unavailable for this market")
		return
	}
	var count int64
	err = a.pool.QueryRow(ctx.Request.Context(), `SELECT COUNT(*) FROM drivers d JOIN driver_eligibility e ON e.driver_id=d.id JOIN driver_live_locations l ON l.driver_id=d.id WHERE `+driverstate.AvailabilityPredicate("$1", "$2", "ST_SetSRID(ST_MakePoint($4,$3),4326)::geography", "$5"), *market, slug, lat, lng, driverstate.MatchingRadiusMeters).Scan(&count)
	if err != nil {
		driverError(ctx, 503, "availability_unavailable", "Nearby availability is unavailable")
		return
	}
	ctx.JSON(http.StatusOK, contracts.APIResponse{Data: gin.H{"count": count, "packageSlug": slug, "marketCode": *market, "radiusMeters": driverstate.MatchingRadiusMeters, "observedAt": time.Now().UTC(), "locationFreshnessSeconds": 1800}})
}

// An owned read recovers a confirmed request after a lost start response.
func (a *riderHomeAPI) fareTrip(ctx *gin.Context) {
	id := ctx.Param("fareID")
	if _, err := uuid.Parse(id); err != nil {
		driverError(ctx, 400, "fare_invalid", "Valid fare ID is required")
		return
	}
	if a.pool == nil {
		driverError(ctx, 503, "trip_unavailable", "Trip is unavailable")
		return
	}
	user, _ := gatewayauth.CurrentUser(ctx)
	var tripID *string
	err := a.pool.QueryRow(ctx.Request.Context(), `SELECT consumed_trip_id::TEXT FROM ride_fares WHERE id=$1::UUID AND rider_id=$2::UUID`, id, user.ID).Scan(&tripID)
	if errors.Is(err, pgx.ErrNoRows) {
		driverError(ctx, 404, "fare_invalid", "Fare was not found")
		return
	}
	if err != nil {
		driverError(ctx, 503, "trip_unavailable", "Trip is unavailable")
		return
	}
	var trip *riderTripSnapshot
	if tripID != nil {
		trip, err = a.readTrip(ctx, *tripID, false)
		if err == nil && trip == nil {
			driverError(ctx, 404, "fare_invalid", "Fare was not found")
			return
		}
	}
	if err != nil {
		driverError(ctx, 503, "trip_unavailable", "Trip is unavailable")
		return
	}
	ctx.JSON(200, contracts.APIResponse{Data: gin.H{"trip": trip}})
}

// emergencyContacts is the Admin-managed emergency directory (Settings →
// Emergency contacts), read-only for Riders outside a trip.
func (a *riderHomeAPI) emergencyContacts(ctx *gin.Context) {
	if a.pool == nil {
		driverError(ctx, 503, "directory_unavailable", "Emergency contacts unavailable")
		return
	}
	var raw []byte
	if err := a.pool.QueryRow(ctx.Request.Context(), `SELECT COALESCE((SELECT contacts FROM admin_emergency_directory WHERE id=1),'[]'::JSONB)`).Scan(&raw); err != nil {
		driverError(ctx, 503, "directory_unavailable", "Emergency contacts unavailable")
		return
	}
	ctx.Header("Cache-Control", "private, max-age=300")
	ctx.JSON(http.StatusOK, contracts.APIResponse{Data: gin.H{"contacts": json.RawMessage(raw)}})
}
