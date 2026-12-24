package delivery

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/luxipha/heyGo_backend/shared/commission"
	"net/url"
	"strings"
	"time"
)

type Snapshot struct {
	MinimumAdvanceHours    int              `json:"minimumAdvanceHours"`
	TrackingURL            string           `json:"trackingUrl,omitempty"`
	CommissionKobo         int64            `json:"commissionKobo"`
	CollectionKobo         int64            `json:"collectKobo"`
	BookingReference       string           `json:"bookingReference"`
	Route                  json.RawMessage  `json:"route"`
	CreatedAt              time.Time        `json:"createdAt"`
	Proofs                 []map[string]any `json:"proofs"`
	ClaimedDriverID        *string          `json:"claimedDriverId,omitempty"`
	ID                     string           `json:"id"`
	Stage                  string           `json:"stage"`
	Revision               int64            `json:"revision"`
	FareKobo               int64            `json:"fareKobo"`
	Draft                  *Draft           `json:"bookingDraft,omitempty"`
	DriverID               *string          `json:"driverId,omitempty"`
	DriverName             *string          `json:"driverName,omitempty"`
	Plate                  *string          `json:"plate,omitempty"`
	PickupAt               time.Time        `json:"pickupAt"`
	PaymentMethod          string           `json:"paymentMethod"`
	PaymentStatus          string           `json:"paymentStatus"`
	ProviderVerified       bool             `json:"providerVerified"`
	RefundDestinationSaved bool             `json:"refundDestinationSaved"`
	RefundStatus           *string          `json:"refundStatus,omitempty"`
	PickupCode             string           `json:"pickupCode,omitempty"`
	ReturnCode             string           `json:"returnCode,omitempty"`
	TrackingToken          string           `json:"trackingToken,omitempty"`
}

func (s *Service) Get(ctx context.Context, actor, id string) (*Snapshot, error) {
	if uuid.Validate(id) != nil {
		return nil, fail(400, "invalid_delivery_id")
	}
	var owner string
	var raw []byte
	var tripstatus string
	var pickup, ret, tracking []byte
	v := &Snapshot{ID: id}
	e := s.Pool.QueryRow(ctx, `SELECT p_rates.minimum_advance_hours,q.fare_kobo*COALESCE(cp.commission_bps,p_rates.commission_bps)/10000,CASE WHEN j.payment_method='prepaid' THEN 0 WHEN j.stage IN('returning','returned') THEN COALESCE(q.fare_kobo*cp.return_fare_bps/10000,0) ELSE q.fare_kobo END,t.booking_reference,q.route,j.created_at,t.rider_id::text,t.assigned_driver_id::text,j.claimed_driver_id::text,t.status,j.stage,t.version+j.version,q.fare_kobo,q.draft,j.pickup_at,j.payment_method,COALESCE(p.status,CASE WHEN j.payment_method<>'prepaid' THEN 'unverified_direct' ELSE 'not_started' END),p.verified_at IS NOT NULL,r.destination_verified_at IS NOT NULL,r.status,COALESCE(NULLIF(BTRIM(d.name),''),(SELECT NULLIF(BTRIM(CONCAT_WS(' ',ip.first_name,ip.last_name)),'') FROM driver_identity_profiles ip JOIN driver_profiles dp ON dp.driver_id=ip.driver_id WHERE ip.driver_id=d.id AND dp.manual_verification_status='approved'),(SELECT NULLIF(BTRIM(dp.display_name),'') FROM driver_profiles dp WHERE dp.driver_id=d.id)),d.car_plate,j.pickup_secret,j.return_secret,j.tracking_secret FROM trips t JOIN delivery_jobs j ON j.trip_id=t.id JOIN delivery_quotes q ON q.id=j.quote_id JOIN delivery_rate_policies p_rates ON p_rates.version=q.policy_version LEFT JOIN service_commission_policies cp ON cp.id=q.commission_policy_id LEFT JOIN delivery_payments p ON p.trip_id=t.id LEFT JOIN delivery_refunds r ON r.trip_id=t.id LEFT JOIN drivers d ON d.id=t.assigned_driver_id WHERE t.id=$1::uuid AND (t.rider_id=$2::uuid OR t.assigned_driver_id=$2::uuid OR j.claimed_driver_id=$2::uuid)`, id, actor).Scan(&v.MinimumAdvanceHours, &v.CommissionKobo, &v.CollectionKobo, &v.BookingReference, &v.Route, &v.CreatedAt, &owner, &v.DriverID, &v.ClaimedDriverID, &tripstatus, &v.Stage, &v.Revision, &v.FareKobo, &raw, &v.PickupAt, &v.PaymentMethod, &v.PaymentStatus, &v.ProviderVerified, &v.RefundDestinationSaved, &v.RefundStatus, &v.DriverName, &v.Plate, &pickup, &ret, &tracking)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil, fail(404, "delivery_not_found")
	}
	if e != nil {
		return nil, e
	}
	d := new(Draft)
	if e = json.Unmarshal(raw, d); e != nil {
		return nil, e
	}
	// Claimed future jobs and pending offers disclose package context, but
	// exact contacts and requested coordinates are released only on acceptance.
	if actor != owner && (v.DriverID == nil || *v.DriverID != actor || tripstatus == "assigned" || tripstatus == "pending") {
		d.SenderPhone = ""
		d.RecipientPhone = ""
		d.SenderName = ""
		d.RecipientName = ""
		d.Pickup = Place{}
		d.Dropoff = Place{}
	}
	if actor != owner && (tripstatus == "assigned" || tripstatus == "pending" || v.DriverID == nil) {
		v.Route = nil
	}
	v.Draft = d
	if v.Stage == "searching" && (tripstatus == "accepted" || tripstatus == "arrived") {
		v.Stage = "assigned"
	}
	if tripstatus == "cancelled" && v.Stage == "searching" {
		v.Stage = "expired"
	}
	if actor == owner {
		v.TrackingToken, e = open(s.Key, id, "tracking", tracking)
		if e != nil {
			return nil, e
		}
		legacyAlias := legacyShortTrackingToken(v.TrackingToken)
		v.TrackingToken = shortTrackingToken(v.TrackingToken)
		if origin, err := url.Parse(s.TrackingOrigin); err == nil && origin.Scheme == "https" && origin.Host != "" && origin.User == nil && (origin.Path == "" || origin.Path == "/") && origin.RawQuery == "" && origin.Fragment == "" {
			v.TrackingURL = strings.TrimRight(origin.String(), "/") + "/t/" + url.PathEscape(v.TrackingToken)
		}
		// Existing bookings gain an alias when their owner opens them. The
		// original hash remains valid for links already shared.
		if _, e = s.Pool.Exec(ctx, `UPDATE delivery_jobs SET short_tracking_hash=COALESCE(short_tracking_hash,$2),readable_tracking_hash=COALESCE(readable_tracking_hash,$3) WHERE trip_id=$1::uuid AND (short_tracking_hash IS NULL OR readable_tracking_hash IS NULL)`, id, digest(legacyAlias), digest(v.TrackingToken)); e != nil {
			return nil, e
		}
		if v.Stage == "assigned" {
			v.PickupCode, e = open(s.Key, id, "pickup", pickup)
		}
		if v.Stage == "returning" {
			v.ReturnCode, e = open(s.Key, id, "return", ret)
		}
	}
	if e != nil {
		return nil, e
	}
	v.Proofs = []map[string]any{}
	rows, e := s.Pool.Query(ctx, `SELECT id::text,phase,consumed_at FROM delivery_uploads WHERE trip_id=$1::uuid AND consumed_at IS NOT NULL ORDER BY consumed_at`, id)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	for rows.Next() {
		var upload, phase string
		var at time.Time
		if e = rows.Scan(&upload, &phase, &at); e != nil {
			return nil, e
		}
		v.Proofs = append(v.Proofs, map[string]any{"id": upload, "phase": phase, "recordedAt": at})
	}
	if e = rows.Err(); e != nil {
		return nil, e
	}
	return v, nil
}
func (s *Service) List(ctx context.Context, actor string, driver bool) ([]*Snapshot, error) {
	return s.ListBefore(ctx, actor, driver, "")
}
func (s *Service) ListBefore(ctx context.Context, actor string, driver bool, before string) ([]*Snapshot, error) {
	column := "t.rider_id"
	if driver {
		column = "COALESCE(t.assigned_driver_id,j.claimed_driver_id)"
	}
	var cursorAt time.Time
	if before != "" {
		if uuid.Validate(before) != nil {
			return nil, fail(400, "invalid_delivery_cursor")
		}
		if e := s.Pool.QueryRow(ctx, `SELECT j.created_at FROM trips t JOIN delivery_jobs j ON j.trip_id=t.id WHERE t.id=$2::uuid AND `+column+`=$1::uuid`, actor, before).Scan(&cursorAt); e != nil {
			return nil, fail(400, "invalid_delivery_cursor")
		}
	}
	rows, e := s.Pool.Query(ctx, `SELECT t.id::text FROM trips t JOIN delivery_jobs j ON j.trip_id=t.id WHERE `+column+`=$1::uuid AND ($2::text='' OR (j.created_at,j.trip_id)<($3::timestamptz,$4::uuid)) ORDER BY j.created_at DESC,j.trip_id DESC LIMIT 50`, actor, before, cursorAt, map[bool]string{true: before, false: "00000000-0000-0000-0000-000000000000"}[before != ""])
	if e != nil {
		return nil, e
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			rows.Close()
			return nil, e
		}
		ids = append(ids, id)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return nil, e
	}
	result := []*Snapshot{}
	for _, id := range ids {
		v, e := s.Get(ctx, actor, id)
		if e != nil {
			return nil, e
		}
		result = append(result, v)
	}
	return result, nil
}

type Action struct {
	RequestID        string `json:"requestId"`
	ExpectedRevision int64  `json:"expectedRevision"`
	Action           string `json:"action"`
	Code             string `json:"code"`
	UploadID         string `json:"uploadId"`
	Reason           string `json:"reason"`
	CollectedKobo    int64  `json:"collectedKobo"`
}

func (s *Service) Act(ctx context.Context, actor, id string, a Action) error {
	if uuid.Validate(id) != nil || uuid.Validate(a.RequestID) != nil || a.ExpectedRevision < 1 || len(a.Code) > 6 || len(a.Reason) > 1000 {
		return fail(400, "invalid_delivery_action")
	}
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	var owner, tripstatus, stage, method string
	var driver *string
	var rev int64
	var fare int64
	var at time.Time
	e = tx.QueryRow(ctx, `SELECT t.rider_id::text,t.assigned_driver_id::text,t.status,j.stage,t.version+j.version,j.payment_method,q.fare_kobo,j.pickup_at FROM trips t JOIN delivery_jobs j ON j.trip_id=t.id JOIN delivery_quotes q ON q.id=j.quote_id WHERE t.id=$1::uuid AND (t.rider_id=$2::uuid OR t.assigned_driver_id=$2::uuid) FOR UPDATE OF t,j`, id, actor).Scan(&owner, &driver, &tripstatus, &stage, &rev, &method, &fare, &at)
	if errors.Is(e, pgx.ErrNoRows) {
		return fail(404, "delivery_not_found")
	}
	if e != nil {
		return e
	}
	var prevHash []byte
	var prevActor string
	e = tx.QueryRow(ctx, `SELECT request_hash,actor_id::text FROM delivery_actions WHERE trip_id=$1::uuid AND request_id=$2::uuid`, id, a.RequestID).Scan(&prevHash, &prevActor)
	if e == nil {
		if prevActor == actor && subtle.ConstantTimeCompare(prevHash, digest(a)) == 1 {
			return nil
		}
		return fail(409, "delivery_request_reused")
	}
	if !errors.Is(e, pgx.ErrNoRows) {
		return e
	}
	if rev != a.ExpectedRevision {
		return fail(409, "delivery_changed")
	}
	isDriver := driver != nil && *driver == actor
	next := stage
	terminal := false
	phase := ""
	switch a.Action {
	case "arrive":
		if !isDriver || tripstatus != "accepted" || stage != "searching" {
			return fail(409, "delivery_action_unavailable")
		}
		if _, e = tx.Exec(ctx, `UPDATE trips SET status='arrived',arrived_at=now(),version=version+1,updated_at=now() WHERE id=$1::uuid`, id); e != nil {
			return e
		}
	case "collect":
		if !isDriver || stage != "searching" || (tripstatus != "accepted" && tripstatus != "arrived") || time.Now().Before(at.Add(-15*time.Minute)) {
			return fail(409, "delivery_action_unavailable")
		}
		phase = "pickup"
		next = "collected"
	case "deliver":
		if !isDriver || stage != "collected" || tripstatus != "started" {
			return fail(409, "delivery_action_unavailable")
		}
		if method != "prepaid" && a.CollectedKobo != fare {
			return fail(409, "delivery_collection_confirmation_required")
		}
		phase = "delivery"
		next = "delivered"
		terminal = true
	case "return":
		if !isDriver || stage != "returning" || tripstatus != "started" {
			return fail(409, "delivery_action_unavailable")
		}
		if method != "prepaid" {
			var expected int64
			if e = tx.QueryRow(ctx, `SELECT COALESCE(q.fare_kobo*p.return_fare_bps/10000,0) FROM delivery_jobs j JOIN delivery_quotes q ON q.id=j.quote_id LEFT JOIN service_commission_policies p ON p.id=q.commission_policy_id WHERE j.trip_id=$1::uuid`, id).Scan(&expected); e != nil {
				return e
			}
			if a.CollectedKobo != expected {
				return fail(409, "delivery_collection_confirmation_required")
			}
		}
		phase = "return"
		next = "returned"
		terminal = true
	case "start_return":
		if !isDriver || stage != "collected" || len(strings.TrimSpace(a.Reason)) < 3 {
			return fail(409, "delivery_return_reason_required")
		}
		next = "returning"
	case "cancel":
		if actor != owner || (stage != "awaiting_payment" && stage != "scheduled" && stage != "searching") || tripstatus == "started" {
			return fail(409, "delivery_cannot_cancel_after_collection")
		}
		next = "cancelled"
		terminal = true
	case "cancel_pickup":
		// A driver at pickup who has reported a problem with the package or
		// sender ends the job instead of waiting on the sender. The package was
		// never collected, so it is a cancellation, not a return.
		if !isDriver || stage != "searching" || tripstatus != "arrived" {
			return fail(409, "delivery_action_unavailable")
		}
		if len(strings.TrimSpace(a.Reason)) < 3 {
			return fail(400, "delivery_issue_reason_required")
		}
		var reported bool
		if e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM delivery_issues WHERE trip_id=$1::uuid AND actor_id=$2::uuid)`, id, actor).Scan(&reported); e != nil {
			return e
		}
		if !reported {
			return fail(409, "delivery_issue_required")
		}
		next = "cancelled"
		terminal = true
	case "issue":
		if len(strings.TrimSpace(a.Reason)) < 3 {
			return fail(400, "delivery_issue_reason_required")
		}
		_, e = tx.Exec(ctx, `INSERT INTO delivery_issues(id,trip_id,actor_id,reason)VALUES($1::uuid,$2::uuid,$3::uuid,$4)`, uuid.NewString(), id, actor, a.Reason)
		if e != nil {
			return e
		}
	default:
		return fail(400, "unknown_delivery_action")
	}
	if phase != "" {
		if e := s.verifyUpload(ctx, actor, id, a.UploadID); e != nil {
			return e
		}
		var secret []byte
		var attempts int
		// phase is one of three compile-time choices from the switch, never SQL input.
		e = tx.QueryRow(ctx, `SELECT `+phase+`_secret,`+phase+`_attempts FROM delivery_jobs WHERE trip_id=$1::uuid`, id).Scan(&secret, &attempts)
		if e != nil {
			return e
		}
		if attempts >= 5 {
			return fail(429, "delivery_code_locked")
		}
		expected, e := open(s.Key, id, phase, secret)
		if e != nil {
			return e
		}
		if len(a.Code) != 6 || subtle.ConstantTimeCompare([]byte(expected), []byte(a.Code)) != 1 {
			if _, e = tx.Exec(ctx, `UPDATE delivery_jobs SET `+phase+`_attempts=`+phase+`_attempts+1 WHERE trip_id=$1::uuid`, id); e != nil {
				return e
			}
			if e = tx.Commit(ctx); e != nil {
				return e
			}
			return fail(400, "delivery_code_incorrect")
		}
		tag, e := tx.Exec(ctx, `UPDATE delivery_uploads SET consumed_at=now() WHERE id=$1::uuid AND trip_id=$2::uuid AND driver_id=$3::uuid AND phase=$4 AND consumed_at IS NULL AND expires_at>now()`, a.UploadID, id, actor, phase)
		if e != nil {
			return e
		}
		if tag.RowsAffected() != 1 {
			return fail(409, "delivery_proof_unavailable")
		}
	}
	if next == "collected" {
		if method == "prepaid" {
			var paid bool
			if e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM delivery_payments WHERE trip_id=$1::uuid AND status='paid' AND verified_at IS NOT NULL)`, id).Scan(&paid); e != nil {
				return e
			}
			if !paid {
				return fail(409, "delivery_payment_not_verified")
			}
		}
		_, e = tx.Exec(ctx, `UPDATE trips SET status='started',started_at=now(),version=version+1,updated_at=now() WHERE id=$1::uuid`, id)
		if e != nil {
			return e
		}
	}
	if _, e = tx.Exec(ctx, `UPDATE delivery_jobs SET stage=$2,version=version+1,updated_at=now() WHERE trip_id=$1::uuid`, id, next); e != nil {
		return e
	}
	if a.Action == "deliver" || a.Action == "return" && a.CollectedKobo > 0 {
		collectionFare := fare
		if a.Action == "return" {
			collectionFare = a.CollectedKobo
		}
		_, e = tx.Exec(ctx, `INSERT INTO delivery_collections(trip_id,driver_id,method,amount_kobo,provider_verified)VALUES($1::uuid,$2::uuid,$3,$4,$5)`, id, actor, method, collectionFare, method == "prepaid")
		if e != nil {
			return e
		}
	}
	if terminal {
		if e = finish(ctx, tx, id, next, a.Reason); e != nil {
			return e
		}
	}
	if _, e = tx.Exec(ctx, `INSERT INTO delivery_actions(trip_id,request_id,actor_id,action,request_hash,revision)VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6)`, id, a.RequestID, actor, a.Action, digest(a), rev); e != nil {
		return e
	}
	if e = event(ctx, tx, id, a.Action); e != nil {
		return e
	}
	return tx.Commit(ctx)
}
func finish(ctx context.Context, tx pgx.Tx, id, stage, reason string) error {
	status := "completed"
	if stage == "cancelled" || stage == "expired" {
		status = "cancelled"
	}
	_, e := tx.Exec(ctx, `UPDATE trips SET status=$2,completed_at=CASE WHEN $2='completed' THEN now() ELSE completed_at END,cancelled_at=CASE WHEN $2='cancelled' THEN now() ELSE cancelled_at END,cancellation_reason=CASE WHEN $2='cancelled' THEN $3 ELSE cancellation_reason END,version=version+1,updated_at=now() WHERE id=$1::uuid`, id, status, reason)
	if e != nil {
		return e
	}
	if status == "cancelled" {
		if e = commission.Release(ctx, tx, id); e != nil {
			return e
		}
	}
	// Release both accepted reservations and an offer cancelled before acceptance.
	_, e = tx.Exec(ctx, `SELECT driver_release_job(driver_id,$1::uuid) FROM driver_assignments WHERE trip_id=$1::uuid AND status IN('offered','accepted')`, id)
	if e != nil {
		return e
	}
	_, e = tx.Exec(ctx, `UPDATE driver_assignments SET status=$2,responded_at=now() WHERE trip_id=$1::uuid AND status IN('offered','accepted')`, id, map[bool]string{true: "completed", false: "cancelled"}[status == "completed"])
	if e != nil {
		return e
	}
	if status == "completed" {
		_, e = tx.Exec(ctx, `INSERT INTO driver_trip_earnings(trip_id,driver_id,fare_kobo,commission_bps,commission_kobo,earnings_kobo,accrued_at)
 SELECT t.id,t.assigned_driver_id,v.gross,COALESCE(cp.commission_bps,p.commission_bps),v.gross*COALESCE(cp.commission_bps,p.commission_bps)/10000,v.gross-v.gross*COALESCE(cp.commission_bps,p.commission_bps)/10000,now() FROM trips t JOIN delivery_jobs j ON j.trip_id=t.id JOIN delivery_quotes q ON q.id=j.quote_id JOIN delivery_rate_policies p ON p.version=q.policy_version LEFT JOIN service_commission_policies cp ON cp.id=q.commission_policy_id CROSS JOIN LATERAL(SELECT CASE WHEN j.stage='returned' THEN CASE WHEN cp.id IS NOT NULL THEN q.fare_kobo*cp.return_fare_bps/10000 WHEN j.payment_method='prepaid' THEN q.fare_kobo*p.return_earning_bps/10000 ELSE 0 END ELSE q.fare_kobo END gross)v WHERE t.id=$1::uuid ON CONFLICT DO NOTHING`, id)
		if e != nil {
			return e
		}
	}
	if status == "completed" {
		if e = settle(ctx, tx, id); e != nil {
			return e
		}
	}
	// Cancellation is a full refund. Return policy was disclosed by the quote and
	// frozen at booking; no additional return charge is created.
	_, e = tx.Exec(ctx, `INSERT INTO delivery_refunds(trip_id,refund_reference,amount_kobo,reason)
 SELECT j.trip_id,'HGDR-'||replace(j.trip_id::text,'-',''),v.amount,$2 FROM delivery_jobs j JOIN delivery_quotes q ON q.id=j.quote_id JOIN delivery_rate_policies p ON p.version=q.policy_version LEFT JOIN service_commission_policies cp ON cp.id=q.commission_policy_id JOIN delivery_payments pay ON pay.trip_id=j.trip_id AND pay.status='paid' CROSS JOIN LATERAL(SELECT CASE WHEN j.stage='returned' THEN q.fare_kobo-q.fare_kobo*COALESCE(cp.return_fare_bps,p.return_earning_bps)/10000 ELSE q.fare_kobo END amount)v WHERE j.trip_id=$1::uuid AND j.stage IN('cancelled','expired','returned') AND v.amount>0 ON CONFLICT DO NOTHING`, id, fmt.Sprintf("delivery %s", stage))
	return e
}
