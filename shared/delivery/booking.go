package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	triptypes "github.com/luxipha/heyGo_backend/services/trip-service/types"
	"github.com/luxipha/heyGo_backend/shared/contracts"
	"github.com/luxipha/heyGo_backend/shared/geo"
	"github.com/luxipha/heyGo_backend/shared/messaging"
	"math"
	"sort"
	"time"
)

type Quote struct {
	PaymentMethod    string    `json:"paymentMethod"`
	ReturnChargeKobo int64     `json:"returnChargeKobo"`
	PaymentMethods   []string  `json:"paymentMethods"`
	Currency         string    `json:"currency"`
	ReturnRefundKobo int64     `json:"returnRefundKobo"`
	PolicyVersion    int64     `json:"policyVersion"`
	ID               string    `json:"id"`
	FareKobo         int64     `json:"fareKobo"`
	ExpiresAt        time.Time `json:"expiresAt"`
	Service          string    `json:"service"`
}

func (s *Service) Quote(ctx context.Context, owner string, d Draft) (*Quote, error) {
	now := time.Now().UTC()
	if e := d.Validate(now); e != nil {
		return nil, e
	}
	if e := s.verifyPackagePhoto(ctx, owner, d.PhotoID); e != nil {
		return nil, e
	}
	if s.Routes == nil {
		return nil, ErrUnavailable
	}
	var market string
	e := s.Pool.QueryRow(ctx, `SELECT driver_market_at(ST_SetSRID(ST_MakePoint($1,$2),4326)::geography) WHERE driver_market_at(ST_SetSRID(ST_MakePoint($1,$2),4326)::geography)=driver_market_at(ST_SetSRID(ST_MakePoint($3,$4),4326)::geography)`, d.Pickup.Longitude, d.Pickup.Latitude, d.Dropoff.Longitude, d.Dropoff.Latitude).Scan(&market)
	if e != nil || market == "" {
		return nil, fail(409, "delivery_outside_local_market")
	}
	var p Policy
	var methods []string
	e = s.Pool.QueryRow(ctx, `SELECT version,enabled,base_kobo,per_km_kobo,max_weight_grams,max_distance_meters,minimum_advance_hours,return_earning_bps,payment_methods FROM delivery_rate_policies WHERE market_code=$1 AND service=$2 AND size=$3 ORDER BY version DESC LIMIT 1`, market, d.Service, d.Size).Scan(&p.Version, &p.Enabled, &p.BaseKobo, &p.PerKmKobo, &p.MaxWeightGrams, &p.MaxDistanceMeters, &p.MinimumAdvanceHours, &p.ReturnEarningBPS, &methods)
	if errors.Is(e, pgx.ErrNoRows) || e == nil && !p.Enabled {
		return nil, fail(409, "delivery_pricing_unavailable")
	}
	if e != nil {
		return nil, e
	}
	allowed := false
	for _, m := range methods {
		allowed = allowed || m == d.PaymentMethod
	}
	if !allowed {
		return nil, fail(409, "delivery_payment_method_unavailable")
	}
	if d.WeightGrams > p.MaxWeightGrams {
		return nil, fail(409, "delivery_package_not_supported")
	}
	if d.Service == "scheduled" && d.PickupAt.Before(now.Add(time.Duration(p.MinimumAdvanceHours)*time.Hour)) {
		return nil, &Problem{Status: 409, Code: "delivery_advance_required", MinimumAdvanceHours: p.MinimumAdvanceHours}
	}
	route, e := s.Routes.Route(ctx, d.Pickup.Coordinate, d.Dropoff.Coordinate)
	if e != nil {
		return nil, ErrUnavailable
	}
	if !validRoute(route) || route.Routes[0].Distance > float64(p.MaxDistanceMeters) {
		return nil, fail(409, "delivery_route_not_supported")
	}
	q := &Quote{ID: uuid.NewString(), FareKobo: p.BaseKobo + int64(math.Ceil(route.Routes[0].Distance*float64(p.PerKmKobo)/1000)), ExpiresAt: now.Add(10 * time.Minute), Service: d.Service, Currency: "NGN", PolicyVersion: p.Version}
	q.PaymentMethods = methods
	q.PaymentMethod = d.PaymentMethod
	q.ReturnRefundKobo = q.FareKobo - q.FareKobo*int64(p.ReturnEarningBPS)/10000
	if d.PaymentMethod != "prepaid" {
		q.ReturnRefundKobo = 0
	}
	if q.FareKobo > 100000000 {
		return nil, fail(409, "delivery_fare_limit")
	}
	var commissionPolicy *string
	{
		if e = s.Pool.QueryRow(ctx, `SELECT id::text FROM (SELECT * FROM service_commission_policies WHERE service=$1 AND market_code=$2 ORDER BY version DESC LIMIT 1) latest WHERE enabled`, "logistics."+d.Service, market).Scan(&commissionPolicy); e != nil {
			if errors.Is(e, pgx.ErrNoRows) {
				return nil, fail(409, "delivery_commission_policy_required")
			}
			return nil, e
		}
	}
	if commissionPolicy != nil {
		if e = s.Pool.QueryRow(ctx, `SELECT $2::bigint*return_fare_bps/10000 FROM service_commission_policies WHERE id=$1::uuid`, *commissionPolicy, q.FareKobo).Scan(&q.ReturnChargeKobo); e != nil {
			return nil, e
		}
	}
	if d.PaymentMethod == "prepaid" {
		q.ReturnRefundKobo = q.FareKobo - q.ReturnChargeKobo
	}
	draft, _ := json.Marshal(d)
	raw, _ := json.Marshal(route)
	tag, e := s.Pool.Exec(ctx, `INSERT INTO delivery_quotes(id,rider_id,policy_version,draft,route,fare_kobo,expires_at,commission_policy_id) SELECT $1::uuid,u.id,$3,$4::jsonb,$5::jsonb,$6,$7,$8::uuid FROM users u WHERE u.id=$2::uuid AND u.active AND NOT u.rider_trip_restricted AND 'rider'=ANY(u.roles) AND u.phone_verified_at IS NOT NULL AND COALESCE(u.phone_e164,'')<>'' AND EXISTS(SELECT 1 FROM rider_profiles p WHERE p.rider_id=u.id AND length(trim(p.display_name))>0)`, q.ID, owner, p.Version, draft, raw, q.FareKobo, q.ExpiresAt, commissionPolicy)
	if e != nil {
		return nil, e
	}
	if tag.RowsAffected() != 1 {
		return nil, fail(403, "verified_rider_required")
	}
	return q, nil
}
func (s *Service) Book(ctx context.Context, owner, quoteID string) (string, error) {
	if uuid.Validate(quoteID) != nil {
		return "", fail(400, "invalid_quote_id")
	}
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return "", e
	}
	defer tx.Rollback(ctx)
	var active bool
	if e = tx.QueryRow(ctx, `SELECT active AND NOT rider_trip_restricted AND 'rider'=ANY(roles) AND phone_verified_at IS NOT NULL AND COALESCE(phone_e164,'')<>'' AND EXISTS(SELECT 1 FROM rider_profiles p WHERE p.rider_id=users.id AND length(trim(p.display_name))>0) FROM users WHERE id=$1::uuid FOR UPDATE`, owner).Scan(&active); e != nil {
		return "", e
	}
	if !active {
		return "", fail(403, "verified_rider_required")
	}
	var d Draft
	var raw, route []byte
	var fare, policy int64
	var expires time.Time
	var existing, commissionPolicy *string
	var enabled bool
	var market string
	e = tx.QueryRow(ctx, `SELECT q.draft,q.route,q.fare_kobo,q.policy_version,q.expires_at,q.booked_trip_id::text,p.enabled,p.market_code,q.commission_policy_id::text FROM delivery_quotes q JOIN delivery_rate_policies p ON p.version=q.policy_version WHERE q.id=$1::uuid AND q.rider_id=$2::uuid FOR UPDATE OF q`, quoteID, owner).Scan(&raw, &route, &fare, &policy, &expires, &existing, &enabled, &market, &commissionPolicy)
	if errors.Is(e, pgx.ErrNoRows) {
		return "", fail(404, "quote_not_found")
	}
	if e != nil {
		return "", e
	}
	if existing != nil {
		return *existing, nil
	}
	if !expires.After(time.Now()) || !enabled {
		return "", fail(409, "quote_expired")
	}
	if e = json.Unmarshal(raw, &d); e != nil {
		return "", e
	}
	if commissionPolicy == nil {
		return "", fail(409, "quote_expired")
	}
	if _, e = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "delivery-policy:"+market+":"+d.Service+":"+d.Size); e != nil {
		return "", e
	}
	var local bool
	if e = tx.QueryRow(ctx, `SELECT COALESCE(driver_market_at(ST_SetSRID(ST_MakePoint($1,$2),4326)::geography)=$5 AND driver_market_at(ST_SetSRID(ST_MakePoint($3,$4),4326)::geography)=$5,false)`, d.Pickup.Longitude, d.Pickup.Latitude, d.Dropoff.Longitude, d.Dropoff.Latitude, market).Scan(&local); e != nil {
		return "", e
	}
	if !local {
		return "", fail(409, "delivery_outside_local_market")
	}
	// A newly disabled or replaced policy invalidates unbooked quotes.
	var current int64
	if e = tx.QueryRow(ctx, `SELECT version FROM delivery_rate_policies WHERE market_code=$1 AND service=$2 AND size=$3 ORDER BY version DESC LIMIT 1`, market, d.Service, d.Size).Scan(&current); e != nil {
		return "", e
	}
	if d.Service == "scheduled" && !d.PickupAt.Add(-12*time.Hour).After(time.Now()) {
		return "", fail(409, "quote_expired")
	}
	if current != policy {
		return "", fail(409, "quote_expired")
	}
	id := uuid.NewString()
	secrets := make([][]byte, 4)
	for i, phase := range []string{"pickup", "delivery", "return", "tracking"} {
		var value string
		if i == 3 {
			value, e = randomToken()
		} else {
			value, e = randomCode()
		}
		if e != nil {
			return "", e
		}
		secrets[i], e = seal(s.Key, id, phase, value)
		if e != nil {
			return "", e
		}
	}
	token, e := open(s.Key, id, "tracking", secrets[3])
	if e != nil {
		return "", e
	}
	_, e = tx.Exec(ctx, `INSERT INTO ride_fares(id,rider_id,package_slug,total_fare_minor,route,expires_at,pricing_market_code,pickup_metadata,destination_metadata) VALUES($1::uuid,$2::uuid,'logistics',$3,$4::jsonb,$5,$6,$7::jsonb,$8::jsonb)`, quoteID, owner, fare, route, expires, market, placeJSON(d.Pickup), placeJSON(d.Dropoff))
	if e != nil {
		return "", e
	}
	_, e = tx.Exec(ctx, `INSERT INTO trips(id,rider_id,ride_fare_id,status,market_code,classified_at,matching_deadline) VALUES($1::uuid,$2::uuid,$3::uuid,'delivery_waiting',$4,now(),NULL)`, id, owner, quoteID, market)
	if e != nil {
		return "", e
	}
	if _, e = tx.Exec(ctx, `UPDATE ride_fares SET pickup=ST_SetSRID(ST_MakePoint($2,$3),4326)::geography,destination=ST_SetSRID(ST_MakePoint($4,$5),4326)::geography WHERE id=$1::uuid`, quoteID, d.Pickup.Longitude, d.Pickup.Latitude, d.Dropoff.Longitude, d.Dropoff.Latitude); e != nil {
		return "", e
	}
	stage := "searching"
	if d.Service == "scheduled" {
		stage = "scheduled"
	}
	if d.PaymentMethod == "prepaid" {
		stage = "awaiting_payment"
	}
	claimBy := d.PickupAt.Add(-12 * time.Hour)
	if d.Service == "express" {
		claimBy = d.PickupAt.Add(2 * time.Minute)
	}
	_, e = tx.Exec(ctx, `INSERT INTO delivery_jobs(trip_id,quote_id,stage,payment_method,pickup_at,claim_by,pickup_secret,delivery_secret,return_secret,tracking_hash,tracking_secret,short_tracking_hash,readable_tracking_hash) VALUES($1::uuid,$2::uuid,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`, id, quoteID, stage, d.PaymentMethod, d.PickupAt, claimBy, secrets[0], secrets[1], secrets[2], digest(token), secrets[3], digest(legacyShortTrackingToken(token)), digest(shortTrackingToken(token)))
	if e != nil {
		return "", e
	}
	_, e = tx.Exec(ctx, `INSERT INTO logistics_trip_requirements(trip_id,size,weight_grams)VALUES($1::uuid,$2,$3)`, id, d.Size, d.WeightGrams)
	if e != nil {
		return "", e
	}
	_, e = tx.Exec(ctx, `UPDATE delivery_quotes SET booked_trip_id=$2::uuid WHERE id=$1::uuid;`, quoteID, id)
	if e != nil {
		return "", e
	}
	_, e = tx.Exec(ctx, `UPDATE ride_fares SET consumed_trip_id=$2::uuid,consumed_at=now() WHERE id=$1::uuid`, quoteID, id)
	if e != nil {
		return "", e
	}
	if stage == "searching" {
		if e = Dispatch(ctx, tx, id); e != nil {
			return "", e
		}
	}
	if e = event(ctx, tx, id, "booked"); e != nil {
		return "", e
	}
	if e = tx.Commit(ctx); e != nil {
		return "", e
	}
	return id, nil
}
func placeJSON(p Place) []byte { b, _ := json.Marshal(p); return b }

// Dispatch creates the exact existing TripCreated event atomically with pending
// status. The requirement marker exists before the matcher can observe the job.
func Dispatch(ctx context.Context, tx pgx.Tx, id string) error {
	var owner, quote, market string
	var fare int64
	var raw []byte
	if e := tx.QueryRow(ctx, `SELECT t.rider_id::text,q.id::text,q.fare_kobo,q.route,t.market_code FROM delivery_jobs j JOIN trips t ON t.id=j.trip_id JOIN delivery_quotes q ON q.id=j.quote_id WHERE j.trip_id=$1::uuid`, id).Scan(&owner, &quote, &fare, &raw, &market); e != nil {
		return e
	}
	var route geo.RouteResponse
	if e := json.Unmarshal(raw, &route); e != nil {
		return e
	}
	model := &triptypes.TripModel{ID: id, RiderID: owner, Status: "pending", RideFare: &triptypes.RideFareModel{ID: quote, RiderID: owner, PackageSlug: "logistics", TotalFareInPaise: float64(fare), Route: (*triptypes.OSRMApiResponse)(&route)}}
	data, e := json.Marshal(&messaging.TripEventData{Trip: model.ToProto()})
	if e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `UPDATE trips SET status='pending',matching_deadline=now()+INTERVAL '2 minutes',updated_at=now(),version=version+1 WHERE id=$1::uuid AND status='delivery_waiting'`, id); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `UPDATE delivery_jobs SET stage='searching',version=version+1,updated_at=now() WHERE trip_id=$1::uuid`, id); e != nil {
		return e
	}
	_, e = tx.Exec(ctx, `INSERT INTO trip_event_outbox(trip_id,topic,recipient_id,payload)VALUES($1::uuid,$2,$3::uuid,$4::jsonb)`, id, contracts.TripEventCreated, owner, data)
	return e
}
func event(ctx context.Context, tx pgx.Tx, id, kind string) error {
	var owner string
	var driver *string
	var rev int64
	var stage string
	if e := tx.QueryRow(ctx, `SELECT t.rider_id::text,t.assigned_driver_id::text,t.version+j.version,j.stage FROM trips t JOIN delivery_jobs j ON j.trip_id=t.id WHERE t.id=$1::uuid`, id).Scan(&owner, &driver, &rev, &stage); e != nil {
		return e
	}
	data, _ := json.Marshal(map[string]any{"deliveryId": id, "revision": rev, "stage": stage, "action": kind})
	recipients := []string{owner}
	if driver != nil && *driver != owner {
		recipients = append(recipients, *driver)
	}
	sort.Strings(recipients)
	for _, recipient := range recipients {
		source := fmt.Sprintf("delivery:%s:%d:%s", id, rev, kind)
		if _, e := messaging.AppendEventTx(ctx, tx, recipient, source, "delivery.updated", data); e != nil {
			return e
		}
		// Rider fan-out is handled by AppendEventTx with ownership checks.
		// The Driver inbox belongs only to the assigned counterpart.
		if driver != nil && recipient == *driver && recipient != owner {
			if e := messaging.AppendNotificationTx(ctx, tx, recipient, source, messaging.InboxNotification{Type: "delivery.updated", Title: "Delivery update", Message: "Open your delivery for the latest status.", Data: data}); e != nil {
				return e
			}
		}
	}
	return nil
}

// PaymentOptions discovers current market/service methods before a client
// requests a quote with a method that may have been disabled since its last visit.
func (s *Service) PaymentOptions(ctx context.Context, d Draft) ([]string, error) {
	if e := d.Validate(time.Now().UTC()); e != nil {
		return nil, e
	}
	var methods []string
	e := s.Pool.QueryRow(ctx, `SELECT p.payment_methods FROM delivery_rate_policies p WHERE p.version=(SELECT version FROM delivery_rate_policies WHERE market_code=driver_market_at(ST_SetSRID(ST_MakePoint($1,$2),4326)::geography) AND service=$5 AND size=$6 ORDER BY version DESC LIMIT 1) AND p.enabled AND p.market_code=driver_market_at(ST_SetSRID(ST_MakePoint($3,$4),4326)::geography)`, d.Pickup.Longitude, d.Pickup.Latitude, d.Dropoff.Longitude, d.Dropoff.Latitude, d.Service, d.Size).Scan(&methods)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil, fail(409, "delivery_pricing_unavailable")
	}
	return methods, e
}
