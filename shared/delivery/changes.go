package delivery

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/luxipha/heyGo_backend/shared/commission"
	"github.com/luxipha/heyGo_backend/shared/messaging"
	"strings"
	"time"
)

type Change struct {
	RequestID        string    `json:"requestId"`
	ExpectedRevision int64     `json:"expectedRevision"`
	SenderName       string    `json:"senderName"`
	SenderPhone      string    `json:"senderPhone"`
	RecipientName    string    `json:"recipientName"`
	RecipientPhone   string    `json:"recipientPhone"`
	Instructions     string    `json:"instructions"`
	PickupLandmark   string    `json:"pickupLandmark"`
	DropoffLandmark  string    `json:"dropoffLandmark"`
	PickupAt         time.Time `json:"pickupAt"`
}

func (s *Service) Change(ctx context.Context, owner, id string, b Change) error {
	if uuid.Validate(id) != nil || uuid.Validate(b.RequestID) != nil || b.ExpectedRevision < 1 {
		return fail(400, "invalid_delivery_change")
	}
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	var raw []byte
	var rev int64
	var stage, tripstatus string
	var claimed *string
	var advance int
	e = tx.QueryRow(ctx, `SELECT q.draft,t.version+j.version,j.stage,t.status,j.claimed_driver_id::text,p.minimum_advance_hours FROM trips t JOIN delivery_jobs j ON j.trip_id=t.id JOIN delivery_quotes q ON q.id=j.quote_id JOIN delivery_rate_policies p ON p.version=q.policy_version WHERE t.id=$1::uuid AND t.rider_id=$2::uuid FOR UPDATE OF t,j,q`, id, owner).Scan(&raw, &rev, &stage, &tripstatus, &claimed, &advance)
	if errors.Is(e, pgx.ErrNoRows) {
		return fail(404, "delivery_not_found")
	}
	if e != nil {
		return e
	}
	var previous []byte
	e = tx.QueryRow(ctx, `SELECT request_hash FROM delivery_changes WHERE trip_id=$1::uuid AND request_id=$2::uuid AND actor_id=$3::uuid`, id, b.RequestID, owner).Scan(&previous)
	if e == nil {
		if subtle.ConstantTimeCompare(previous, digest(b)) == 1 {
			return nil
		}
		return fail(409, "delivery_request_reused")
	}
	if !errors.Is(e, pgx.ErrNoRows) {
		return e
	}

	if rev != b.ExpectedRevision {
		return fail(409, "delivery_changed")
	}
	if stage == "collected" || stage == "returning" || stage == "returned" || stage == "delivered" {
		return fail(409, "delivery_change_after_pickup")
	}
	if stage != "awaiting_payment" && stage != "scheduled" && stage != "searching" {
		return fail(409, "delivery_change_unavailable")
	}
	if tripstatus == "accepted" || tripstatus == "arrived" {
		return fail(409, "delivery_change_unavailable_after_acceptance")
	}
	var d Draft
	if e = json.Unmarshal(raw, &d); e != nil {
		return e
	}
	originalTime := d.PickupAt
	d.SenderName = b.SenderName
	d.SenderPhone = b.SenderPhone
	d.RecipientName = b.RecipientName
	d.RecipientPhone = b.RecipientPhone
	d.Instructions = b.Instructions
	d.Pickup.Landmark = b.PickupLandmark
	d.Dropoff.Landmark = b.DropoffLandmark
	if !b.PickupAt.IsZero() && !b.PickupAt.Equal(originalTime) {
		if d.Service != "scheduled" || claimed != nil {
			return fail(409, "delivery_reschedule_unavailable")
		}
		if b.PickupAt.Before(time.Now().Add(time.Duration(advance) * time.Hour)) {
			return &Problem{Status: 409, Code: "delivery_advance_required", MinimumAdvanceHours: advance}
		}
		d.PickupAt = b.PickupAt
	}
	if e = d.Validate(time.Now()); e != nil {
		return e
	}
	if d.Service == "express" {
		d.PickupAt = originalTime
	}
	after, _ := json.Marshal(d)
	if _, e = tx.Exec(ctx, `INSERT INTO delivery_changes(trip_id,request_id,actor_id,before_draft,after_draft,request_hash)VALUES($1::uuid,$2::uuid,$3::uuid,$4::jsonb,$5::jsonb,$6)`, id, b.RequestID, owner, raw, after, digest(b)); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `UPDATE delivery_quotes SET draft=$2::jsonb WHERE booked_trip_id=$1::uuid`, id, after); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `UPDATE delivery_jobs SET pickup_at=$2,claim_by=CASE WHEN $3='scheduled' THEN $2::timestamptz-INTERVAL '12 hours' ELSE claim_by END,version=version+1,updated_at=now() WHERE trip_id=$1::uuid`, id, d.PickupAt, d.Service); e != nil {
		return e
	}
	if e = event(ctx, tx, id, "changed"); e != nil {
		return e
	}
	return tx.Commit(ctx)
}
func (s *Service) ReleaseClaim(ctx context.Context, actor, id string, revision int64) error {
	if uuid.Validate(id) != nil {
		return fail(400, "invalid_delivery_id")
	}
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	var current int64
	var driver *string
	var stage string
	var by time.Time
	e = tx.QueryRow(ctx, `SELECT t.version+j.version,j.claimed_driver_id::text,j.stage,j.claim_by FROM trips t JOIN delivery_jobs j ON j.trip_id=t.id WHERE t.id=$1::uuid FOR UPDATE OF t,j`, id).Scan(&current, &driver, &stage, &by)
	if e != nil {
		return e
	}
	if driver == nil || *driver != actor {
		return fail(404, "delivery_claim_not_found")
	}
	if current != revision || stage != "scheduled" || !by.After(time.Now()) {
		return fail(409, "delivery_claim_release_unavailable")
	}
	if e = commission.Release(ctx, tx, id); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `UPDATE delivery_jobs SET claimed_driver_id=NULL,claimed_route_id=NULL,version=version+1,updated_at=now() WHERE trip_id=$1::uuid`, id); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `UPDATE trips SET preferred_driver_id=NULL,version=version+1 WHERE id=$1::uuid`, id); e != nil {
		return e
	}
	if e = event(ctx, tx, id, "claim_released"); e != nil {
		return e
	}
	return tx.Commit(ctx)
}

// Scheduled offers use declared route compatibility, approval and capacity;
// a notification is never a reservation. Claim repeats every gate under locks.
func (s *Service) NotifyScheduled(ctx context.Context, limit int) error {
	// Apply compatibility before LIMIT. Filtering after pagination can starve
	// later offers forever when an earlier route or package is incompatible.
	compatible := strings.NewReplacer("$2::uuid", "planned.driver_id", "$3::uuid", "planned.id").Replace(compatibleRouteSQL)
	rows, e := s.Pool.Query(ctx, `SELECT j.trip_id::text,planned.id::text,planned.driver_id::text,jsonb_build_object('id',j.trip_id,'fareKobo',q.fare_kobo,'size',q.draft->>'size','weightGrams',(q.draft->>'weightGrams')::int,'pickupAt',j.pickup_at,'revision',j.version+t.version) FROM delivery_jobs j JOIN trips t ON t.id=j.trip_id JOIN delivery_quotes q ON q.id=j.quote_id JOIN delivery_driver_routes planned ON planned.cancelled_at IS NULL AND planned.market_code=t.market_code WHERE j.stage='scheduled' AND j.claimed_driver_id IS NULL AND j.claim_by>now() AND t.rider_id<>planned.driver_id AND logistics_capacity_candidate(planned.driver_id,t.id) AND `+compatible+` AND NOT EXISTS(SELECT 1 FROM delivery_offer_notifications n WHERE n.trip_id=j.trip_id AND n.route_id=planned.id) ORDER BY j.pickup_at,j.trip_id,planned.id LIMIT $1`, limit)
	if e != nil {
		return e
	}
	type pair struct {
		trip, route, driver string
		data                json.RawMessage
	}
	pairs := []pair{}
	for rows.Next() {
		var v pair
		if e = rows.Scan(&v.trip, &v.route, &v.driver, &v.data); e != nil {
			rows.Close()
			return e
		}
		pairs = append(pairs, v)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return e
	}
	for _, v := range pairs {
		tx, e := s.Pool.Begin(ctx)
		if e != nil {
			return e
		}
		tag, e := tx.Exec(ctx, `INSERT INTO delivery_offer_notifications(trip_id,route_id)SELECT j.trip_id,r.id FROM delivery_jobs j JOIN delivery_driver_routes r ON r.id=$2::uuid AND r.cancelled_at IS NULL WHERE j.trip_id=$1::uuid AND j.stage='scheduled' AND j.claimed_driver_id IS NULL AND j.claim_by>now() ON CONFLICT DO NOTHING`, v.trip, v.route)
		if e == nil && tag.RowsAffected() == 1 {
			e = messaging.AppendNotificationTx(ctx, tx, v.driver, "delivery-offer:"+v.trip+":"+v.route, messaging.InboxNotification{Type: "delivery.scheduled_offer", Title: "Delivery going your way", Message: "Review this package offer before claiming it.", Data: v.data})
		}
		if e == nil {
			e = tx.Commit(ctx)
		}
		_ = tx.Rollback(ctx)
		if e != nil {
			return e
		}
	}
	return nil
}
