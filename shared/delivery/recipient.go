package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/luxipha/heyGo_backend/shared/geo"
	"math"
	"strings"
	"time"
)

// Recipient access requires the account's current verified phone. Tracking
// tokens alone cannot reveal private destination instructions or issue codes.
func (s *Service) Recipient(ctx context.Context, actor, id string) (map[string]any, error) {
	if uuid.Validate(id) != nil {
		return nil, fail(400, "invalid_delivery_id")
	}
	var raw, secret []byte
	e := s.Pool.QueryRow(ctx, `SELECT jsonb_build_object('id',t.id,'stage',CASE WHEN j.stage='searching' AND t.status IN('accepted','arrived') THEN 'assigned' WHEN j.stage='searching' AND t.status='cancelled' THEN 'expired' ELSE j.stage END,'bookingReference',t.booking_reference,'senderName',q.draft->>'senderName','recipientName',q.draft->>'recipientName','route',q.route,'riderLocation',CASE WHEN j.stage='collected' AND d.last_seen_at>now()-INTERVAL '30 seconds' AND d.location IS NOT NULL THEN jsonb_build_object('latitude',ST_Y(d.location::geometry),'longitude',ST_X(d.location::geometry)) END,'vehicle',t.accepted_vehicle_snapshot,'pickedUpAt',t.started_at,'deliveredAt',t.completed_at,'submittedRating',(SELECT rating FROM delivery_recipient_ratings WHERE trip_id=t.id AND recipient_id=$2::uuid),'revision',t.version+j.version,'pickupAt',j.pickup_at,'dropoff',q.draft->'dropoff','size',q.draft->>'size','instructions',q.draft->>'instructions','partnerName',COALESCE(NULLIF(BTRIM(d.name),''),(SELECT NULLIF(BTRIM(CONCAT_WS(' ',ip.first_name,ip.last_name)),'') FROM driver_identity_profiles ip JOIN driver_profiles dp ON dp.driver_id=ip.driver_id WHERE ip.driver_id=d.id AND dp.manual_verification_status='approved'),(SELECT NULLIF(BTRIM(dp.display_name),'') FROM driver_profiles dp WHERE dp.driver_id=d.id)),'plate',COALESCE(t.accepted_vehicle_snapshot->>'plate',d.car_plate),'paymentMethod',j.payment_method,'collectKobo',CASE WHEN j.payment_method='prepaid' THEN 0 ELSE q.fare_kobo END),CASE WHEN j.stage='collected' THEN j.delivery_secret ELSE NULL END FROM trips t JOIN delivery_jobs j ON j.trip_id=t.id JOIN delivery_quotes q ON q.id=j.quote_id JOIN users u ON u.id=$2::uuid AND u.active AND u.phone_verified_at IS NOT NULL AND u.phone_e164=q.draft->>'recipientPhone' LEFT JOIN drivers d ON d.id=t.assigned_driver_id WHERE t.id=$1::uuid`, id, actor).Scan(&raw, &secret)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil, fail(404, "delivery_not_found")
	}
	if e != nil {
		return nil, e
	}
	var out map[string]any
	e = json.Unmarshal(raw, &out)
	if e != nil {
		return nil, e
	}
	if len(secret) > 0 {
		code, err := open(s.Key, id, "delivery", secret)
		if err != nil {
			return nil, err
		}
		out["deliveryCode"] = code
	}
	// Calculate an arrival estimate only from a fresh rider position. Missing
	// routing/location must not hide custody controls or fabricate a countdown.
	if location, ok := out["riderLocation"].(map[string]any); ok && s.Routes != nil {
		if destination, ok := out["dropoff"].(map[string]any); ok {
			lat, a := location["latitude"].(float64)
			lng, b := location["longitude"].(float64)
			destLat, c := destination["latitude"].(float64)
			destLng, d := destination["longitude"].(float64)
			if a && b && c && d {
				routeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				route, err := s.Routes.Route(routeCtx, geo.Coordinate{Latitude: lat, Longitude: lng}, geo.Coordinate{Latitude: destLat, Longitude: destLng})
				cancel()
				if err == nil && validRoute(route) && !math.IsNaN(route.Routes[0].Duration) && !math.IsInf(route.Routes[0].Duration, 0) && route.Routes[0].Duration >= 0 && route.Routes[0].Duration <= 86400 {
					out["arrivalAt"] = time.Now().Add(time.Duration(route.Routes[0].Duration) * time.Second)
				}
			}
		}
	}
	return out, nil
}

type RecipientRequest struct {
	RequestID string `json:"requestId"`
	Kind      string `json:"kind"`
	Details   string `json:"details"`
}

func (s *Service) RecipientRequest(ctx context.Context, actor, id string, b RecipientRequest) error {
	if uuid.Validate(b.RequestID) != nil || (b.Kind != "instructions" && b.Kind != "alternative_receiver" && b.Kind != "reschedule" && b.Kind != "problem") || len(strings.TrimSpace(b.Details)) < 3 || len(b.Details) > 800 {
		return fail(400, "invalid_recipient_request")
	}
	if _, e := s.Recipient(ctx, actor, id); e != nil {
		return e
	}
	reason := b.Kind + ": " + b.Details
	// A request records a support task; it cannot silently move custody, change
	// the authorized recipient or move a paid booking to another day.
	tag, e := s.Pool.Exec(ctx, `INSERT INTO delivery_issues(id,trip_id,actor_id,reason)SELECT $1::uuid,j.trip_id,$3::uuid,$4 FROM delivery_jobs j JOIN delivery_quotes q ON q.id=j.quote_id JOIN users u ON u.id=$3::uuid AND u.phone_verified_at IS NOT NULL AND u.phone_e164=q.draft->>'recipientPhone' WHERE j.trip_id=$2::uuid AND (j.stage NOT IN('delivered','returned','cancelled','expired') OR $5='problem') ON CONFLICT DO NOTHING`, b.RequestID, id, actor, reason, b.Kind)
	if e != nil {
		return e
	}
	if tag.RowsAffected() == 0 {
		var same bool
		if e = s.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM delivery_issues WHERE id=$1::uuid AND trip_id=$2::uuid AND actor_id=$3::uuid AND reason=$4)`, b.RequestID, id, actor, reason).Scan(&same); e != nil {
			return e
		}
		if !same {
			return fail(409, "recipient_request_unavailable")
		}
	}
	return nil
}
func (s *Service) Proof(ctx context.Context, actor, id, upload string) (map[string]any, error) {
	if uuid.Validate(id) != nil || uuid.Validate(upload) != nil {
		return nil, fail(400, "invalid_delivery_proof")
	}
	var key string
	e := s.Pool.QueryRow(ctx, `SELECT u.object_key FROM delivery_uploads u JOIN trips t ON t.id=u.trip_id WHERE t.id=$1::uuid AND u.id=$2::uuid AND u.consumed_at IS NOT NULL AND (t.rider_id=$3::uuid OR t.assigned_driver_id=$3::uuid)`, id, upload, actor).Scan(&key)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil, fail(404, "delivery_proof_not_found")
	}
	if e != nil {
		return nil, e
	}
	if s.Files == nil {
		return nil, ErrUnavailable
	}
	url, e := s.Files.PresignGet(ctx, key, 2*time.Minute)
	return map[string]any{"url": url, "expiresAt": time.Now().Add(2 * time.Minute)}, e
}

// RecipientList never includes custody codes. Only the verified destination
// phone can discover these deliveries; sender ownership grants no access.
func (s *Service) RecipientList(ctx context.Context, actor string) ([]map[string]any, error) {
	rows, err := s.Pool.Query(ctx, `SELECT t.id::text,t.booking_reference,j.stage,q.draft->>'senderName' FROM trips t JOIN delivery_jobs j ON j.trip_id=t.id JOIN delivery_quotes q ON q.id=j.quote_id JOIN users u ON u.id=$1::uuid AND u.active AND u.phone_verified_at IS NOT NULL AND u.phone_e164=q.draft->>'recipientPhone' ORDER BY j.created_at DESC,t.id DESC LIMIT 50`, actor)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]map[string]any, 0)
	for rows.Next() {
		var id, ref, stage, sender string
		if err = rows.Scan(&id, &ref, &stage, &sender); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"id": id, "bookingReference": ref, "stage": stage, "senderName": sender})
	}
	return out, rows.Err()
}

func (s *Service) RecipientRate(ctx context.Context, actor, id string, rating int) error {
	if uuid.Validate(id) != nil || rating < 1 || rating > 5 {
		return fail(400, "invalid_rating")
	}
	// Authorize and check stage in the write itself, including phone revocation.
	tag, err := s.Pool.Exec(ctx, `INSERT INTO delivery_recipient_ratings(trip_id,recipient_id,rating) SELECT j.trip_id,u.id,$3 FROM delivery_jobs j JOIN delivery_quotes q ON q.id=j.quote_id JOIN users u ON u.id=$2::uuid AND u.active AND u.phone_verified_at IS NOT NULL AND u.phone_e164=q.draft->>'recipientPhone' WHERE j.trip_id=$1::uuid AND j.stage='delivered' ON CONFLICT(trip_id,recipient_id) DO UPDATE SET rating=EXCLUDED.rating`, id, actor, rating)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fail(404, "delivery_not_found")
	}
	return nil
}

// Recipient contact is available only during the delivery handover journey.
func (s *Service) RecipientContact(ctx context.Context, actor, id string) (map[string]any, error) {
	if uuid.Validate(id) != nil {
		return nil, fail(400, "invalid_delivery_id")
	}
	var phone string
	err := s.Pool.QueryRow(ctx, `SELECT d.phone_e164 FROM delivery_jobs j JOIN trips t ON t.id=j.trip_id JOIN delivery_quotes q ON q.id=j.quote_id JOIN users u ON u.id=$2::uuid AND u.active AND u.phone_verified_at IS NOT NULL AND u.phone_e164=q.draft->>'recipientPhone' JOIN users d ON d.id=t.assigned_driver_id AND d.active WHERE j.trip_id=$1::uuid AND j.stage='collected' AND d.phone_e164 IS NOT NULL`, id, actor).Scan(&phone)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fail(404, "delivery_contact_unavailable")
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"phone": phone}, nil
}

// CheckTrackingRecipientPhone never reveals the stored number and binds the
// billable verification request to the recipient of this specific link.
func (s *Service) CheckTrackingRecipientPhone(ctx context.Context, token, phone string) error {
	tracked, err := s.Track(ctx, token)
	if err != nil {
		return err
	}
	var match bool
	err = s.Pool.QueryRow(ctx, `SELECT q.draft->>'recipientPhone'=$2 FROM delivery_jobs j JOIN delivery_quotes q ON q.id=j.quote_id WHERE j.trip_id=$1::uuid`, tracked["id"], phone).Scan(&match)
	if err != nil {
		return err
	}
	if !match {
		return fail(403, "tracking_recipient_mismatch")
	}
	return nil
}
