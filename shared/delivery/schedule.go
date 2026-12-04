package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/luxipha/heyGo_backend/shared/commission"
	"time"
)

type PlannedRoute struct {
	Origin      Place     `json:"origin"`
	Destination Place     `json:"destination"`
	DepartureAt time.Time `json:"departureAt"`
	ArrivalAt   time.Time `json:"arrivalAt"`
}

func (s *Service) PlanRoute(ctx context.Context, actor string, b PlannedRoute) (string, error) {
	now := time.Now()
	if !b.Origin.Valid() || !b.Destination.Valid() || b.DepartureAt.Before(now) || b.DepartureAt.After(now.Add(30*24*time.Hour)) || !b.ArrivalAt.After(b.DepartureAt) || b.ArrivalAt.After(b.DepartureAt.Add(12*time.Hour)) {
		return "", fail(400, "invalid_delivery_route")
	}
	if s.Routes == nil {
		return "", ErrUnavailable
	}
	var market string
	e := s.Pool.QueryRow(ctx, `SELECT driver_market_at(ST_SetSRID(ST_MakePoint($1,$2),4326)::geography) WHERE driver_market_at(ST_SetSRID(ST_MakePoint($1,$2),4326)::geography)=driver_market_at(ST_SetSRID(ST_MakePoint($3,$4),4326)::geography)`, b.Origin.Longitude, b.Origin.Latitude, b.Destination.Longitude, b.Destination.Latitude).Scan(&market)
	if e != nil || market == "" {
		return "", fail(409, "delivery_outside_local_market")
	}
	var ready bool
	if e = s.Pool.QueryRow(ctx, `SELECT logistics_partner_ready($1::uuid,$2)`, actor, market).Scan(&ready); e != nil {
		return "", e
	}
	if !ready {
		return "", fail(403, "delivery_approval_required")
	}
	route, e := s.Routes.Route(ctx, b.Origin.Coordinate, b.Destination.Coordinate)
	if e != nil || !validRoute(route) {
		return "", ErrUnavailable
	}
	if route.Routes[0].Duration > b.ArrivalAt.Sub(b.DepartureAt).Seconds() {
		return "", fail(400, "delivery_route_time_too_short")
	}
	path, e := json.Marshal(map[string]any{"type": "LineString", "coordinates": route.Routes[0].Geometry.Coordinates})
	if e != nil {
		return "", e
	}
	id := uuid.NewString()
	_, e = s.Pool.Exec(ctx, `INSERT INTO delivery_driver_routes(id,driver_id,market_code,path,departure_at,arrival_at)VALUES($1::uuid,$2::uuid,$3,ST_SetSRID(ST_GeomFromGeoJSON($4),4326)::geography,$5,$6)`, id, actor, market, string(path), b.DepartureAt, b.ArrivalAt)
	return id, e
}

const compatibleRouteSQL = `EXISTS(SELECT 1 FROM delivery_driver_routes r WHERE r.id=$3::uuid AND r.driver_id=$2::uuid AND r.cancelled_at IS NULL AND r.market_code=t.market_code AND j.pickup_at BETWEEN r.departure_at AND r.arrival_at
 AND ST_DWithin(r.path,ST_SetSRID(ST_MakePoint((q.draft->'pickup'->>'longitude')::float8,(q.draft->'pickup'->>'latitude')::float8),4326)::geography,1500)
 AND ST_DWithin(r.path,ST_SetSRID(ST_MakePoint((q.draft->'dropoff'->>'longitude')::float8,(q.draft->'dropoff'->>'latitude')::float8),4326)::geography,1500)
 AND ST_LineLocatePoint(r.path::geometry,ST_SetSRID(ST_MakePoint((q.draft->'pickup'->>'longitude')::float8,(q.draft->'pickup'->>'latitude')::float8),4326))<ST_LineLocatePoint(r.path::geometry,ST_SetSRID(ST_MakePoint((q.draft->'dropoff'->>'longitude')::float8,(q.draft->'dropoff'->>'latitude')::float8),4326)))`

func (s *Service) AvailableScheduled(ctx context.Context, actor, route string) ([]map[string]any, error) {
	if uuid.Validate(route) != nil {
		return nil, fail(400, "invalid_route_id")
	}
	rows, e := s.Pool.Query(ctx, `SELECT j.trip_id::text,q.fare_kobo,j.payment_method,COALESCE((delivery_metadata(j.trip_id)->>'commissionKobo')::bigint,0),q.draft->>'size',q.draft->>'weightGrams',j.pickup_at,j.version+t.version FROM delivery_jobs j JOIN trips t ON t.id=j.trip_id JOIN delivery_quotes q ON q.id=j.quote_id WHERE $1::text IS NULL AND j.stage='scheduled' AND j.claimed_driver_id IS NULL AND j.claim_by>now() AND t.rider_id<>$2::uuid AND driver_balance_eligible($2::uuid,t.market_code) AND logistics_capacity_candidate($2::uuid,t.id) AND `+compatibleRouteSQL+` ORDER BY j.pickup_at LIMIT 50`, nil, actor, route)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, size, weight, method string
		var fare, revision, fee int64
		var at time.Time
		if e = rows.Scan(&id, &fare, &method, &fee, &size, &weight, &at, &revision); e != nil {
			return nil, e
		}
		out = append(out, map[string]any{"id": id, "fareKobo": fare, "paymentMethod": method, "commissionKobo": fee, "size": size, "weightGrams": weight, "pickupAt": at, "revision": revision})
	}
	return out, rows.Err()
}
func (s *Service) Claim(ctx context.Context, actor, id, route string, revision int64) error {
	if uuid.Validate(id) != nil || uuid.Validate(route) != nil || revision < 1 {
		return fail(400, "invalid_delivery_claim")
	}
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	// Account lock serializes claims across different jobs for the same driver.
	if _, e = tx.Exec(ctx, `SELECT id FROM users WHERE id=$1::uuid FOR UPDATE`, actor); e != nil {
		return e
	}
	var rev int64
	var claimed *string
	var stage string
	e = tx.QueryRow(ctx, `SELECT t.version+j.version,j.claimed_driver_id::text,j.stage FROM trips t JOIN delivery_jobs j ON j.trip_id=t.id WHERE t.id=$1::uuid FOR UPDATE OF t,j`, id).Scan(&rev, &claimed, &stage)
	if errors.Is(e, pgx.ErrNoRows) {
		return fail(404, "delivery_not_found")
	}
	if e != nil {
		return e
	}
	if claimed != nil && *claimed == actor {
		var same bool
		if e = tx.QueryRow(ctx, `SELECT claimed_route_id=$2::uuid FROM delivery_jobs WHERE trip_id=$1::uuid`, id, route).Scan(&same); e != nil {
			return e
		}
		if same {
			return nil
		}
		return fail(409, "delivery_claim_changed")
	}
	if rev != revision || stage != "scheduled" || claimed != nil {
		return fail(409, "delivery_claim_unavailable")
	}
	var ready bool
	e = tx.QueryRow(ctx, `SELECT j.claim_by>now() AND t.rider_id<>$2::uuid AND logistics_capacity_candidate($2::uuid,t.id) AND `+compatibleRouteSQL+` FROM trips t JOIN delivery_jobs j ON j.trip_id=t.id JOIN delivery_quotes q ON q.id=j.quote_id WHERE t.id=$1::uuid`, id, actor, route).Scan(&ready)
	if e != nil {
		return e
	}
	if !ready {
		return fail(409, "delivery_route_or_capacity_unavailable")
	}
	if e = commission.ReserveDelivery(ctx, tx, id, actor); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `UPDATE delivery_jobs SET claimed_driver_id=$2::uuid,claimed_route_id=$3::uuid,version=version+1,updated_at=now() WHERE trip_id=$1::uuid`, id, actor, route); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `UPDATE trips SET preferred_driver_id=$2::uuid,version=version+1 WHERE id=$1::uuid`, id, actor); e != nil {
		return e
	}
	if e = event(ctx, tx, id, "claimed"); e != nil {
		return e
	}
	return tx.Commit(ctx)
}
func Maintain(ctx context.Context, pool *pgxpool.Pool, limit int) error {
	if limit < 1 || limit > 100 {
		limit = 100
	}
	if e := (&Service{Pool: pool}).NotifyScheduled(ctx, limit); e != nil {
		return e
	}
	rows, e := pool.Query(ctx, `SELECT j.trip_id::text FROM delivery_jobs j JOIN trips t ON t.id=j.trip_id WHERE (j.stage='scheduled' AND (j.claim_by<=now() OR j.pickup_at<=now()+INTERVAL '15 minutes')) OR (j.stage='searching' AND t.status='cancelled') OR (j.stage='awaiting_payment' AND j.created_at<now()-INTERVAL '15 minutes') ORDER BY j.updated_at LIMIT $1`, limit)
	if e != nil {
		return e
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			rows.Close()
			return e
		}
		ids = append(ids, id)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return e
	}
	for _, id := range ids {
		if e = maintainOne(ctx, pool, id); e != nil {
			return e
		}
	}
	return nil
}
func maintainOne(ctx context.Context, pool *pgxpool.Pool, id string) error {
	tx, e := pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	var stage, tripstatus string
	var claimed *string
	var pickup, claimby, created time.Time
	e = tx.QueryRow(ctx, `SELECT j.stage,t.status,j.claimed_driver_id::text,j.pickup_at,j.claim_by,j.created_at FROM trips t JOIN delivery_jobs j ON j.trip_id=t.id WHERE t.id=$1::uuid FOR UPDATE OF t,j SKIP LOCKED`, id).Scan(&stage, &tripstatus, &claimed, &pickup, &claimby, &created)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	expire := stage == "searching" && tripstatus == "cancelled" || stage == "awaiting_payment" && created.Before(time.Now().Add(-15*time.Minute)) || stage == "scheduled" && claimed == nil && !claimby.After(time.Now())
	if stage == "scheduled" && claimed != nil && pickup.Before(time.Now().Add(15*time.Minute)) {
		var valid bool
		if e = tx.QueryRow(ctx, `SELECT logistics_trip_candidate($1::uuid,$2::uuid) AND EXISTS(SELECT 1 FROM delivery_driver_routes r JOIN delivery_jobs j ON j.claimed_route_id=r.id WHERE j.trip_id=$2::uuid AND r.cancelled_at IS NULL)`, *claimed, id).Scan(&valid); e != nil {
			return e
		}
		if valid {
			if e = Dispatch(ctx, tx, id); e != nil {
				return e
			}
			if e = event(ctx, tx, id, "dispatching"); e != nil {
				return e
			}
			return tx.Commit(ctx)
		}
		expire = true
	}
	if expire {
		if _, e = tx.Exec(ctx, `UPDATE delivery_jobs SET stage='expired',version=version+1,updated_at=now() WHERE trip_id=$1::uuid`, id); e != nil {
			return e
		}
		if e = finish(ctx, tx, id, "expired", "No compatible partner or unpaid checkout expired"); e != nil {
			return e
		}
		if e = event(ctx, tx, id, "expired"); e != nil {
			return e
		}
	}
	return tx.Commit(ctx)
}

// MarkPaid must only be called after independent provider verification. Late
// payment on a cancelled/expired delivery creates a refund instead of dispatch.
func MarkPaid(ctx context.Context, tx pgx.Tx, id string) error {
	var stage, service string
	if e := tx.QueryRow(ctx, `SELECT j.stage,p.service FROM trips t JOIN delivery_jobs j ON j.trip_id=t.id JOIN delivery_quotes q ON q.id=j.quote_id JOIN delivery_rate_policies p ON p.version=q.policy_version WHERE t.id=$1::uuid FOR UPDATE OF t,j`, id).Scan(&stage, &service); e != nil {
		return e
	}
	if stage == "cancelled" || stage == "expired" {
		return finish(ctx, tx, id, stage, "Late payment after cancellation")
	}
	if stage != "awaiting_payment" {
		return nil
	}
	if service == "express" {
		if e := Dispatch(ctx, tx, id); e != nil {
			return e
		}
	} else {
		if _, e := tx.Exec(ctx, `UPDATE delivery_jobs SET stage='scheduled',version=version+1,updated_at=now() WHERE trip_id=$1::uuid`, id); e != nil {
			return e
		}
	}
	return event(ctx, tx, id, "paid")
}

func (s *Service) RoutesForDriver(ctx context.Context, actor string) ([]map[string]any, error) {
	rows, e := s.Pool.Query(ctx, `SELECT id::text,market_code,departure_at,arrival_at,version FROM delivery_driver_routes WHERE driver_id=$1::uuid AND cancelled_at IS NULL AND arrival_at>now() ORDER BY departure_at LIMIT 50`, actor)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, market string
		var departure, arrival time.Time
		var revision int64
		if e = rows.Scan(&id, &market, &departure, &arrival, &revision); e != nil {
			return nil, e
		}
		out = append(out, map[string]any{"id": id, "marketCode": market, "departureAt": departure, "arrivalAt": arrival, "revision": revision})
	}
	return out, rows.Err()
}
func (s *Service) CancelRoute(ctx context.Context, actor, id string, revision int64) error {
	if uuid.Validate(id) != nil || revision < 1 {
		return fail(400, "invalid_delivery_route")
	}
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if _, e = tx.Exec(ctx, `SELECT id FROM users WHERE id=$1::uuid FOR UPDATE`, actor); e != nil {
		return e
	}
	var current int64
	var cancelled *time.Time
	e = tx.QueryRow(ctx, `SELECT version,cancelled_at FROM delivery_driver_routes WHERE id=$1::uuid AND driver_id=$2::uuid FOR UPDATE`, id, actor).Scan(&current, &cancelled)
	if errors.Is(e, pgx.ErrNoRows) {
		return fail(404, "delivery_route_not_found")
	}
	if e != nil {
		return e
	}
	if cancelled != nil {
		return nil
	}
	if current != revision {
		return fail(409, "delivery_route_changed")
	}
	var active bool
	if e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM delivery_jobs WHERE claimed_route_id=$1::uuid AND stage IN('scheduled','searching','collected','returning'))`, id).Scan(&active); e != nil {
		return e
	}
	if active {
		return fail(409, "delivery_route_has_claimed_jobs")
	}
	if _, e = tx.Exec(ctx, `UPDATE delivery_driver_routes SET cancelled_at=now(),version=version+1 WHERE id=$1::uuid`, id); e != nil {
		return e
	}
	return tx.Commit(ctx)
}
